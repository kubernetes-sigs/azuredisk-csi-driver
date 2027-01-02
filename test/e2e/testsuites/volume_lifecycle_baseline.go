/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package testsuites

import (
	"context"
	"time"

	snapshotclientset "github.com/kubernetes-csi/external-snapshotter/client/v4/clientset/versioned"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	restclientset "k8s.io/client-go/rest"
	"k8s.io/kubernetes/test/e2e/framework"
	e2eevents "k8s.io/kubernetes/test/e2e/framework/events"
	e2epv "k8s.io/kubernetes/test/e2e/framework/pv"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azuredisk"
	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

func registeredCSIDriver(ctx context.Context, client clientset.Interface, nodeName, provisioner string) *storagev1.CSINodeDriver {
	node, err := client.StorageV1().CSINodes().Get(ctx, nodeName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	for _, entry := range node.Spec.Drivers {
		if entry.Name == provisioner {
			gomega.Expect(entry.NodeID).NotTo(gomega.BeEmpty())
			return &entry
		}
	}
	framework.Failf("CSINode %s has no registration for %s", nodeName, provisioner)
	return nil
}

func VerifyBindingAndRegistration(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.DynamicPVTestDriver, region string, mode storagev1.VolumeBindingMode) {
	volume := VolumeDetails{ClaimSize: "10Gi", VolumeAccessMode: v1.ReadWriteOnce, VolumeBindingMode: &mode}
	params := map[string]string{"skuName": "StandardSSD_LRS"}
	sc, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, params)
	ginkgo.DeferCleanup(cleanup)
	claim := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, volume.VolumeMode, volume.VolumeAccessMode, sc.storageClass)
	claim.Create(ctx)
	ginkgo.DeferCleanup(claim.Cleanup)

	if mode == storagev1.VolumeBindingImmediate {
		ginkgo.By("waiting for binding before creating a consumer")
		claim.WaitForBound(ctx)
	} else {
		ginkgo.By("confirming the unconsumed claim is waiting for its first consumer")
		selector := "involvedObject.uid=" + string(claim.persistentVolumeClaim.UID) + ",reason=WaitForFirstConsumer"
		framework.ExpectNoError(e2eevents.WaitTimeoutForEvent(ctx, client, ns.Name, selector, "waiting for first consumer", time.Minute))
		assertUnboundClaim(ctx, client, ns, claim)
	}
	pod := baselinePod(ctx, client, ns, claim, "set -eu; echo binding > /mnt/data; grep -qx binding /mnt/data", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, pod)
	pod.WaitForSuccess(ctx)
	claim.WaitForBound(ctx)

	ginkgo.By("checking CSI registration on the node that mounted the disk")
	livePod, err := client.CoreV1().Pods(ns.Name).Get(ctx, pod.pod.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)
	node, err := client.CoreV1().Nodes().Get(ctx, livePod.Spec.NodeName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	entry := registeredCSIDriver(ctx, client, node.Name, sc.storageClass.Provisioner)
	gomega.Expect(entry.TopologyKeys).To(gomega.ContainElement(driver.TopologyKey))
	gomega.Expect(node.Labels).To(gomega.HaveKey(driver.TopologyKey))
	zone := node.Labels[v1.LabelTopologyZone]
	if azureutils.IsValidAvailabilityZone(zone, region) {
		gomega.Expect(entry.TopologyKeys).To(gomega.ContainElement(v1.LabelTopologyZone))
		gomega.Expect(node.Labels[driver.TopologyKey]).To(gomega.Equal(zone))
	} else {
		gomega.Expect(node.Labels[driver.TopologyKey]).To(gomega.BeEmpty(), "non-zonal node %s must not advertise a CSI zone", node.Name)
	}
	gomega.Expect(entry.Allocatable).NotTo(gomega.BeNil())
	gomega.Expect(entry.Allocatable.Count).NotTo(gomega.BeNil())
	gomega.Expect(*entry.Allocatable.Count).To(gomega.BeNumerically(">", 0))
	if maxDisks, known := azuredisk.GetMaxDataDiskCount(node.Labels[v1.LabelInstanceTypeStable]); known {
		gomega.Expect(*entry.Allocatable.Count).To(gomega.BeNumerically("<=", maxDisks))
	}
}

func VerifyUnsatisfiableBinding(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.DynamicPVTestDriver) {
	volume := VolumeDetails{
		ClaimSize: "10Gi", VolumeAccessMode: v1.ReadWriteOnce,
		VolumeBindingMode:     ptr.To(storagev1.VolumeBindingWaitForFirstConsumer),
		AllowedTopologyValues: []string{"e2e-nonexistent-zone-" + string(ns.UID)},
	}
	claim, cleanup := volume.SetupDynamicPersistentVolumeClaim(ctx, client, ns, csiDriver, map[string]string{"skuName": "Standard_LRS"})
	for _, fn := range cleanup {
		ginkgo.DeferCleanup(fn)
	}
	pod := baselinePod(ctx, client, ns, claim, "exit 1", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, pod)
	expectSchedulingRejection(ctx, pod, "didn't find available persistent volumes to bind")
	assertUnboundClaim(ctx, client, ns, claim)
}

func assertUnboundClaim(ctx context.Context, client clientset.Interface, ns *v1.Namespace, claim *TestPersistentVolumeClaim) {
	live, err := client.CoreV1().PersistentVolumeClaims(ns.Name).Get(ctx, claim.persistentVolumeClaim.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(live.Status.Phase).To(gomega.Equal(v1.ClaimPending))
	gomega.Expect(live.Spec.VolumeName).To(gomega.BeEmpty())
	gomega.Expect(live.Annotations).NotTo(gomega.HaveKey("volume.kubernetes.io/selected-node"))
}

func VerifyRawBlockCopies(ctx context.Context, client clientset.Interface, snapshots restclientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, parameters map[string]string) {
	volume := VolumeDetails{ClaimSize: "10Gi", VolumeMode: Block, VolumeAccessMode: v1.ReadWriteOnce, VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
	sc, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, parameters)
	ginkgo.DeferCleanup(cleanup)
	volume.StorageClass = sc.storageClass
	createClaim := func() *TestPersistentVolumeClaim {
		claim, cleanup := volume.SetupDynamicPersistentVolumeClaim(ctx, client, ns, csiDriver, parameters)
		for _, fn := range cleanup {
			ginkgo.DeferCleanup(fn)
		}
		return claim
	}
	var hostname string
	run := func(claim *TestPersistentVolumeClaim, command string) string {
		pod := NewTestPod(client, ns, command, false, "")
		if hostname != "" {
			pod.pod.Spec.NodeSelector[v1.LabelHostname] = hostname
		}
		pod.SetupRawBlockVolume(claim.persistentVolumeClaim, "disk", "/dev/test-disk")
		pod.Create(ctx)
		ginkgo.DeferCleanup(removeBaselinePod, pod)
		pod.WaitForSuccess(ctx)
		if hostname == "" {
			live, err := client.CoreV1().Pods(ns.Name).Get(ctx, pod.pod.Name, metav1.GetOptions{})
			framework.ExpectNoError(err)
			node, err := client.CoreV1().Nodes().Get(ctx, live.Spec.NodeName, metav1.GetOptions{})
			framework.ExpectNoError(err)
			hostname = node.Labels[v1.LabelHostname]
			gomega.Expect(hostname).NotTo(gomega.BeEmpty())
		}
		removeBaselinePod(ctx, pod)
		claim.WaitForBound(ctx)
		pv, err := client.CoreV1().PersistentVolumes().Get(ctx, claim.persistentVolumeClaim.Spec.VolumeName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		gomega.Expect(pv.Spec.VolumeMode).To(gomega.Equal(ptr.To(v1.PersistentVolumeBlock)))
		return boundCSIDiskID(ctx, client, claim.persistentVolumeClaim)
	}

	source := createClaim()
	const verify = `set -eu
		test -b /dev/test-disk
		printf 'raw-block-baseline' > /tmp/expected
		dd if=/dev/test-disk of=/tmp/read bs=1 count=18 skip=4096
		cmp /tmp/read /tmp/expected`
	id := run(source, `set -eu
		test -b /dev/test-disk
		printf 'raw-block-baseline' | dd of=/dev/test-disk bs=1 seek=4096 conv=notrunc
		sync
		`+verify)
	disks, err := baselineAzureClient().GetAzureDisksClient()
	framework.ExpectNoError(err)
	_, rg, name, err := azureutils.GetInfoFromURI(id)
	framework.ExpectNoError(err)
	waitDetached := func() {
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			disk, err := disks.Get(ctx, rg, name)
			if err != nil {
				return false, err
			}
			return ptr.Deref(disk.ManagedBy, "") == "" && len(disk.ManagedByExtended) == 0, nil
		}), "waiting for source disk %s to detach", id)
	}
	ginkgo.By("reading the original bytes after Azure detaches the disk and a new pod reattaches it")
	waitDetached()
	gomega.Expect(run(source, verify)).To(gomega.Equal(id))
	waitDetached()

	ginkgo.By("reading the same bytes from an independent raw block clone")
	volume.DataSource = &DataSource{Kind: "PersistentVolumeClaim", Name: source.persistentVolumeClaim.Name}
	cloneID := run(createClaim(), verify)
	gomega.Expect(cloneID).NotTo(gomega.Equal(id))

	ginkgo.By("reading the same bytes from an independent raw block snapshot restore")
	class, _ := CreateVolumeSnapshotClass(snapshots, ns, map[string]string{"incremental": "true"}, csiDriver)
	class.Create(ctx)
	snapshotAPI := snapshotclientset.New(snapshots).SnapshotV1()
	ginkgo.DeferCleanup(snapshotAPI.VolumeSnapshotClasses().Delete, class.volumeSnapshotClass.Name, metav1.DeleteOptions{})
	snapshot := class.CreateSnapshot(ctx, source.persistentVolumeClaim)
	ginkgo.DeferCleanup(class.DeleteSnapshot, snapshot)
	class.ReadyToUse(ctx, snapshot)
	volume.DataSource = &DataSource{Kind: VolumeSnapshotKind, Name: snapshot.Name}
	gomega.Expect(run(createClaim(), verify)).NotTo(gomega.BeElementOf(id, cloneID))
}

func VerifyUnsupportedFilesystemRWX(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.DynamicPVTestDriver) {
	volume := VolumeDetails{ClaimSize: "10Gi", VolumeAccessMode: v1.ReadWriteMany, VolumeBindingMode: ptr.To(storagev1.VolumeBindingImmediate)}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": "Premium_LRS", "maxShares": "2"})
	ginkgo.DeferCleanup(cleanup)
	claim := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, volume.VolumeMode, volume.VolumeAccessMode, class.storageClass)
	claim.Create(ctx)
	ginkgo.DeferCleanup(claim.Cleanup)
	selector := "involvedObject.uid=" + string(claim.persistentVolumeClaim.UID) + ",reason=ProvisioningFailed"
	framework.ExpectNoError(e2eevents.WaitTimeoutForEvent(ctx, client, ns.Name, selector, "mountVolume is not supported for access mode: MULTI_NODE_MULTI_WRITER", 3*time.Minute))
	assertUnboundClaim(ctx, client, ns, claim)
}

func VerifyGenericEphemeralVolume(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.DynamicPVTestDriver) {
	volume := VolumeDetails{ClaimSize: "10Gi", VolumeAccessMode: v1.ReadWriteOnce, VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": "StandardSSD_LRS"})
	ginkgo.DeferCleanup(cleanup)
	disks, err := baselineAzureClient().GetAzureDisksClient()
	framework.ExpectNoError(err)
	template := generatePVC(ns.Name, class.storageClass.Name, "", volume.ClaimSize, v1.PersistentVolumeFilesystem, volume.VolumeAccessMode, nil)
	pod := NewTestPod(client, ns, `set -eu
		if ! test -f /state/started; then
			echo ephemeral-persistence > /mnt/data
			sync
			touch /state/started
			exit 42
		fi
		grep -qx ephemeral-persistence /mnt/data`, false, "")
	pod.pod.Spec.RestartPolicy = v1.RestartPolicyOnFailure
	pod.pod.Spec.Volumes = []v1.Volume{
		{Name: "data", VolumeSource: v1.VolumeSource{Ephemeral: &v1.EphemeralVolumeSource{
			VolumeClaimTemplate: &v1.PersistentVolumeClaimTemplate{Spec: template.Spec},
		}}},
		{Name: "state", VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}}},
	}
	pod.pod.Spec.Containers[0].VolumeMounts = []v1.VolumeMount{{Name: "data", MountPath: "/mnt"}, {Name: "state", MountPath: "/state"}}
	pod.Create(ctx)
	ginkgo.DeferCleanup(removeBaselinePod, pod)
	pod.WaitForSuccess(ctx)
	livePod, err := client.CoreV1().Pods(ns.Name).Get(ctx, pod.pod.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(livePod.Status.ContainerStatuses).To(gomega.HaveLen(1))
	gomega.Expect(livePod.Status.ContainerStatuses[0].RestartCount).To(gomega.Equal(int32(1)))
	pvcName := pod.pod.Name + "-data"
	claim, err := client.CoreV1().PersistentVolumeClaims(ns.Name).Get(ctx, pvcName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(metav1.IsControlledBy(claim, livePod)).To(gomega.BeTrue())
	diskID := boundCSIDiskID(ctx, client, claim)
	_, rg, name, err := azureutils.GetInfoFromURI(diskID)
	framework.ExpectNoError(err)
	_, err = disks.Get(ctx, rg, name)
	framework.ExpectNoError(err)

	ginkgo.By("verifying deletion of the pod garbage-collects its claim, PV and Azure disk")
	removeBaselinePod(ctx, pod)
	framework.ExpectNoError(waitForPersistentVolumeClaimDeleted(ctx, client, ns.Name, pvcName, 2*time.Second, 2*time.Minute))
	framework.ExpectNoError(e2epv.WaitForPersistentVolumeDeleted(ctx, client, claim.Spec.VolumeName, 5*time.Second, 5*time.Minute))
	framework.ExpectNoError(waitForAzureDiskDeletion(ctx, disks, rg, name))
}
