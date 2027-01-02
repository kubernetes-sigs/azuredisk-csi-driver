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
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	"k8s.io/kubernetes/test/e2e/framework"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

func VerifyVolumeAttributesClassAtProvisioning(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver) {
	const sku, iops, throughput = "PremiumV2_LRS", 5000, 200
	volume := VolumeDetails{ClaimSize: "32Gi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{
		"skuName": "StandardSSD_LRS", "DiskIOPSReadWrite": "3000", "DiskMBpsReadWrite": "125", "cachingMode": "None",
	})
	ginkgo.DeferCleanup(cleanup)

	ginkgo.By("creating a VolumeAttributesClass with different SKU, IOPS and throughput than the StorageClass")
	parameters := map[string]string{
		"skuName": sku, "DiskIOPSReadWrite": strconv.Itoa(iops), "DiskMBpsReadWrite": strconv.Itoa(throughput),
	}
	classes := client.StorageV1().VolumeAttributesClasses()
	vac, err := classes.Create(ctx, &storagev1.VolumeAttributesClass{
		ObjectMeta: metav1.ObjectMeta{GenerateName: ns.Name + "-initial-vac-"},
		DriverName: class.storageClass.Provisioner,
		Parameters: parameters,
	}, metav1.CreateOptions{})
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(classes.Delete, vac.Name, metav1.DeleteOptions{})

	ginkgo.By("creating a PVC that requests the class before any disk is provisioned")
	claim := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass)
	claim.requestedPersistentVolumeClaim = generatePVC(ns.Name, class.storageClass.Name, "", volume.ClaimSize, v1.PersistentVolumeFilesystem, v1.ReadWriteOnce, nil)
	claim.requestedPersistentVolumeClaim.Spec.VolumeAttributesClassName = &vac.Name
	claim.persistentVolumeClaim, err = client.CoreV1().PersistentVolumeClaims(ns.Name).Create(ctx, claim.requestedPersistentVolumeClaim, metav1.CreateOptions{})
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(claim.Cleanup)

	pod := baselinePod(ctx, client, ns, claim, `set -eu; echo vac-provisioned > /mnt/data; sync; test "$(cat /mnt/data)" = vac-provisioned`, false, "")
	ginkgo.DeferCleanup(removeBaselinePod, pod)
	bound := claim.WaitForBound(ctx)
	gomega.Expect(bound.Status.CurrentVolumeAttributesClassName).To(gomega.Equal(&vac.Name))
	gomega.Expect(bound.Status.ModifyVolumeStatus).To(gomega.BeNil())

	ginkgo.By("checking the provisioned PV and its actual Azure disk for the VolumeAttributesClass values")
	pv, err := client.CoreV1().PersistentVolumes().Get(ctx, bound.Spec.VolumeName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(pv.Spec.CSI).NotTo(gomega.BeNil())
	// The CSI volume context records what CreateVolume returned, independent of later disk changes.
	attributes := make(map[string]string, len(pv.Spec.CSI.VolumeAttributes))
	for key, value := range pv.Spec.CSI.VolumeAttributes {
		attributes[strings.ToLower(key)] = value
	}
	for key, value := range parameters {
		gomega.Expect(attributes).To(gomega.HaveKeyWithValue(strings.ToLower(key), value))
	}
	_, rg, name, err := azureutils.GetInfoFromURI(pv.Spec.CSI.VolumeHandle)
	framework.ExpectNoError(err)
	disks, err := baselineAzureClient().GetAzureDisksClient()
	framework.ExpectNoError(err)
	disk, err := disks.Get(ctx, rg, name)
	framework.ExpectNoError(err, "reading Azure disk %s", pv.Spec.CSI.VolumeHandle)
	gomega.Expect(disk.SKU).NotTo(gomega.BeNil())
	gomega.Expect(string(ptr.Deref(disk.SKU.Name, ""))).To(gomega.Equal(sku))
	gomega.Expect(disk.Properties).NotTo(gomega.BeNil())
	gomega.Expect(disk.Properties.DiskIOPSReadWrite).To(gomega.Equal(ptr.To(int64(iops))))
	gomega.Expect(disk.Properties.DiskMBpsReadWrite).To(gomega.Equal(ptr.To(int64(throughput))))
	pod.WaitForSuccess(ctx)
}

func VerifyVolumeAttributesClassUpdate(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, rejectedParameters map[string]string, rejection *regexp.Regexp, restartResizer bool) {
	const sku = "PremiumV2_LRS"
	volume := VolumeDetails{ClaimSize: "32Gi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
	parameters := map[string]string{
		"skuName": sku, "DiskIOPSReadWrite": "3000", "DiskMBpsReadWrite": "125", "cachingMode": "None",
	}
	const testTag = "e2e-vac-restart"
	if restartResizer {
		parameters["tags"] = testTag + "=" + string(ns.UID)
	}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, parameters)
	ginkgo.DeferCleanup(cleanup)
	classes := client.StorageV1().VolumeAttributesClasses()
	var rejected *storagev1.VolumeAttributesClass
	if rejectedParameters != nil {
		var err error
		rejected, err = classes.Create(ctx, &storagev1.VolumeAttributesClass{
			ObjectMeta: metav1.ObjectMeta{GenerateName: ns.Name + "-rejected-vac-"},
			DriverName: class.storageClass.Provisioner,
			Parameters: rejectedParameters,
		}, metav1.CreateOptions{})
		framework.ExpectNoError(err)
		ginkgo.DeferCleanup(classes.Delete, rejected.Name, metav1.DeleteOptions{})
	}
	vac, err := classes.Create(ctx, &storagev1.VolumeAttributesClass{
		ObjectMeta: metav1.ObjectMeta{GenerateName: ns.Name + "-update-vac-"},
		DriverName: class.storageClass.Provisioner,
		Parameters: map[string]string{"DiskIOPSReadWrite": "5000", "DiskMBpsReadWrite": "200"},
	}, metav1.CreateOptions{})
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(classes.Delete, vac.Name, metav1.DeleteOptions{})

	claim := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass)
	claim.Create(ctx)
	ginkgo.DeferCleanup(claim.Cleanup)
	pod := baselinePod(ctx, client, ns, claim, "while true; do sleep 3600; done", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, pod)
	bound := claim.WaitForBound(ctx)
	pod.WaitForRunning(ctx)
	gomega.Expect(bound.Spec.VolumeAttributesClassName).To(gomega.BeNil())
	gomega.Expect(bound.Status.CurrentVolumeAttributesClassName).To(gomega.BeNil())
	pvs := client.CoreV1().PersistentVolumes()
	pv, err := pvs.Get(ctx, bound.Spec.VolumeName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(pv.Spec.CSI).NotTo(gomega.BeNil())
	diskID := pv.Spec.CSI.VolumeHandle
	_, rg, name, err := azureutils.GetInfoFromURI(diskID)
	framework.ExpectNoError(err)
	disks, err := baselineAzureClient().GetAzureDisksClient()
	framework.ExpectNoError(err)
	checkDisk := func(iops, throughput int64) {
		disk, err := disks.Get(ctx, rg, name)
		framework.ExpectNoError(err, "reading Azure disk %s", diskID)
		gomega.Expect(strings.EqualFold(ptr.Deref(disk.ID, ""), diskID)).To(gomega.BeTrue(), "expected Azure disk %s", diskID)
		gomega.Expect(disk.SKU).NotTo(gomega.BeNil())
		gomega.Expect(string(ptr.Deref(disk.SKU.Name, ""))).To(gomega.Equal(sku))
		gomega.Expect(disk.Properties).NotTo(gomega.BeNil())
		gomega.Expect(disk.Properties.DiskIOPSReadWrite).To(gomega.Equal(ptr.To(iops)), "Azure disk %s IOPS", diskID)
		gomega.Expect(disk.Properties.DiskMBpsReadWrite).To(gomega.Equal(ptr.To(throughput)), "Azure disk %s throughput", diskID)
	}
	checkDisk(3000, 125)
	_, err = e2ekubectl.RunKubectl(ns.Name, "exec", pod.pod.Name, "--", "sh", "-ec", "echo before-vac-update > /mnt/original; sync")
	framework.ExpectNoError(err, "writing data before the update")

	claims := client.CoreV1().PersistentVolumeClaims(ns.Name)
	patchClass := func(name string) {
		patch, err := json.Marshal(map[string]any{"spec": map[string]string{"volumeAttributesClassName": name}})
		framework.ExpectNoError(err)
		_, err = claims.Patch(ctx, bound.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		framework.ExpectNoError(err)
	}
	getBoundClaim := func(ctx context.Context) (*v1.PersistentVolumeClaim, error) {
		current, err := claims.Get(ctx, bound.Name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		if current.UID != bound.UID || current.Spec.VolumeName != pv.Name || current.Status.Phase != v1.ClaimBound {
			return nil, fmt.Errorf("PVC %s did not stay bound to PV %s", bound.Name, pv.Name)
		}
		return current, nil
	}
	checkVolume := func() {
		updatedPV, err := pvs.Get(ctx, pv.Name, metav1.GetOptions{})
		framework.ExpectNoError(err)
		gomega.Expect(updatedPV.UID).To(gomega.Equal(pv.UID))
		gomega.Expect(updatedPV.Spec.CSI).NotTo(gomega.BeNil())
		gomega.Expect(updatedPV.Spec.CSI.VolumeHandle).To(gomega.Equal(diskID))
	}
	checkData := func(command string) {
		running, err := client.CoreV1().Pods(ns.Name).Get(ctx, pod.pod.Name, metav1.GetOptions{})
		framework.ExpectNoError(err)
		gomega.Expect(running.UID).To(gomega.Equal(pod.pod.UID))
		gomega.Expect(running.Status.ContainerStatuses).To(gomega.HaveLen(1))
		gomega.Expect(running.Status.ContainerStatuses[0].RestartCount).To(gomega.BeZero())
		_, err = e2ekubectl.RunKubectl(ns.Name, "exec", running.Name, "--", "sh", "-ec", command)
		framework.ExpectNoError(err, "verifying data on the original workload")
	}

	if rejected != nil {
		ginkgo.By("waiting for a rejection event for the invalid VolumeAttributesClass")
		patchClass(rejected.Name)
		selector := fields.OneTermEqualSelector("involvedObject.uid", string(bound.UID)).String()
		var warnings []string
		err := wait.PollUntilContextTimeout(ctx, 3*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			current, err := getBoundClaim(ctx)
			if err != nil {
				return false, err
			}
			if current.Status.CurrentVolumeAttributesClassName != nil {
				return false, fmt.Errorf("unexpected applied class after invalid modification: %q", *current.Status.CurrentVolumeAttributesClassName)
			}
			events, err := client.CoreV1().Events(ns.Name).List(ctx, metav1.ListOptions{FieldSelector: selector})
			if err != nil {
				return false, err
			}
			warnings = nil
			for _, event := range events.Items {
				if event.Type == v1.EventTypeWarning {
					warnings = append(warnings, event.Message)
					if event.Reason == "VolumeModifyFailed" && rejection.MatchString(event.Message) {
						return true, nil
					}
				}
			}
			return false, nil
		})
		framework.ExpectNoError(err, "waiting for rejection matching %q; PVC warnings: %q", rejection, warnings)
		checkVolume()
		checkDisk(3000, 125)
		checkData("grep -qx before-vac-update /mnt/original")
	}

	ginkgo.By("patching the bound PVC and waiting for the valid VolumeAttributesClass to be applied")
	patchClass(vac.Name)
	if restartResizer {
		pending := func(ctx context.Context) (bool, error) {
			current, err := getBoundClaim(ctx)
			if err != nil {
				return false, err
			}
			if ptr.Deref(current.Status.CurrentVolumeAttributesClassName, "") == vac.Name {
				return false, fmt.Errorf("PVC %s applied %s before the restart could interrupt it", bound.Name, vac.Name)
			}
			status := current.Status.ModifyVolumeStatus
			return status != nil && status.TargetVolumeAttributesClassName == vac.Name && status.Status == v1.PersistentVolumeClaimModifyVolumeInProgress, nil
		}
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 2*time.Minute, true, pending), "waiting for the requested VAC update to be in progress")
		restartVACResizerLeader(ctx, client, pending)
	}
	err = wait.PollUntilContextTimeout(ctx, 3*time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
		current, err := getBoundClaim(ctx)
		if err != nil {
			return false, err
		}
		if status := current.Status.ModifyVolumeStatus; status != nil && status.TargetVolumeAttributesClassName == vac.Name && status.Status == v1.PersistentVolumeClaimModifyVolumeInfeasible {
			return false, fmt.Errorf("applying VolumeAttributesClass %s to PVC %s is infeasible", vac.Name, bound.Name)
		}
		return ptr.Deref(current.Status.CurrentVolumeAttributesClassName, "") == vac.Name && current.Status.ModifyVolumeStatus == nil, nil
	})
	framework.ExpectNoError(err, "waiting for VolumeAttributesClass %s to apply to PVC %s", vac.Name, bound.Name)

	ginkgo.By("checking that the existing Azure disk changed performance settings and retained its data")
	checkVolume()
	checkDisk(5000, 200)
	checkData(`grep -qx before-vac-update /mnt/original; echo after-vac-update > /mnt/new; sync; grep -qx after-vac-update /mnt/new`)
	if restartResizer {
		volumes, err := pvs.List(ctx, metav1.ListOptions{})
		framework.ExpectNoError(err)
		for _, candidate := range volumes.Items {
			if ref := candidate.Spec.ClaimRef; ref != nil && ref.Namespace == ns.Name && ref.Name == bound.Name {
				gomega.Expect(candidate.UID).To(gomega.Equal(pv.UID), "unexpected PV for PVC %s", bound.Name)
			}
		}
		disksInGroup, err := disks.List(ctx, rg)
		framework.ExpectNoError(err)
		var taggedDisks []string
		for _, candidate := range disksInGroup {
			if ptr.Deref(candidate.Tags[testTag], "") == string(ns.UID) {
				taggedDisks = append(taggedDisks, strings.ToLower(ptr.Deref(candidate.ID, "")))
			}
		}
		gomega.Expect(taggedDisks).To(gomega.ConsistOf(strings.ToLower(diskID)), "expected exactly one Azure disk tagged for this test")
	}
}

func restartVACResizerLeader(ctx context.Context, client clientset.Interface, pending func(context.Context) (bool, error)) {
	const namespace, deploymentName = "kube-system", "csi-azuredisk-controller"
	deployment, err := client.AppsV1().Deployments(namespace).Get(ctx, deploymentName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	framework.ExpectNoError(err)
	gomega.Expect(selector.Empty()).To(gomega.BeFalse(), "controller Deployment must have a nonempty pod selector")
	pods := client.CoreV1().Pods(namespace)
	options := metav1.ListOptions{LabelSelector: selector.String()}
	originals, err := pods.List(ctx, options)
	framework.ExpectNoError(err)
	gomega.Expect(originals.Items).To(gomega.HaveLen(int(ptr.Deref(deployment.Spec.Replicas, 1))))
	lease, err := client.CoordinationV1().Leases(namespace).Get(ctx, "external-resizer-disk-csi-azure-com", metav1.GetOptions{})
	framework.ExpectNoError(err)
	holder := ptr.Deref(lease.Spec.HolderIdentity, "")
	gomega.Expect(holder).NotTo(gomega.BeEmpty())
	originalUIDs := make(map[types.UID]bool)
	var leaders []*v1.Pod
	for i := range originals.Items {
		pod := &originals.Items[i]
		gomega.Expect(podutil.IsPodReady(pod) && pod.DeletionTimestamp == nil).To(gomega.BeTrue(), "controller pod %s must be healthy before the test", pod.Name)
		originalUIDs[pod.UID] = true
		// The resizer's lease identity is its hostname, which can be the node name on host-networked pods.
		if holder == pod.Name || holder == pod.Spec.Hostname || (pod.Spec.HostNetwork && holder == pod.Spec.NodeName) {
			leaders = append(leaders, pod)
		}
	}
	gomega.Expect(leaders).To(gomega.HaveLen(1), "resizer lease holder %q must resolve to one controller pod", holder)
	leader := leaders[0]
	replicaSet := metav1.GetControllerOf(leader)
	gomega.Expect(replicaSet).NotTo(gomega.BeNil())
	gomega.Expect(replicaSet.Kind).To(gomega.Equal("ReplicaSet"))
	owner, err := client.AppsV1().ReplicaSets(namespace).Get(ctx, replicaSet.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(metav1.IsControlledBy(owner, deployment)).To(gomega.BeTrue())
	gomega.Expect(owner.UID).To(gomega.Equal(replicaSet.UID))

	ginkgo.By("replacing the active CSI resizer pod during the in-progress update: " + leader.Name)
	inProgress, err := pending(ctx)
	framework.ExpectNoError(err)
	gomega.Expect(inProgress).To(gomega.BeTrue())
	framework.ExpectNoError(pods.Delete(ctx, leader.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &leader.UID}}))
	inProgress, err = pending(ctx)
	framework.ExpectNoError(err)
	gomega.Expect(inProgress).To(gomega.BeTrue(), "the VAC update must still be in progress after requesting pod deletion")

	framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		if _, err := pods.Get(ctx, leader.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			return false, err
		}
		replacements, err := pods.List(ctx, options)
		if err != nil {
			return false, err
		}
		for _, pod := range replacements.Items {
			if !originalUIDs[pod.UID] && metav1.IsControlledBy(&pod, owner) && pod.DeletionTimestamp == nil && podutil.IsPodReady(&pod) {
				framework.Logf("CSI controller replacement %s is ready", pod.Name)
				return true, nil
			}
		}
		return false, nil
	}), "waiting for the old resizer pod to exit and its replacement to become ready")
}
