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
	"strings"
	"time"

	compute "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	scheduling "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/kubernetes/test/e2e/framework"
	e2eevents "k8s.io/kubernetes/test/e2e/framework/events"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
	"sigs.k8s.io/azuredisk-csi-driver/test/utils/azure"
	"sigs.k8s.io/azuredisk-csi-driver/test/utils/credentials"
)

func baselineAzureClient() *azure.Client {
	creds, err := credentials.CreateAzureCredentialFile()
	framework.ExpectNoError(err)
	client, err := azure.GetAzureClient(creds.Cloud, creds.SubscriptionID, creds.AADClientID, creds.TenantID, creds.AADClientSecret, creds.AADFederatedTokenFile)
	framework.ExpectNoError(err)
	return client
}

func VerifyZonalProvisioning(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.DynamicPVTestDriver, volume VolumeDetails, region string) {
	zones := make([]string, 0, len(volume.AllowedTopologyValues))
	for _, zone := range volume.AllowedTopologyValues {
		if azureutils.IsValidAvailabilityZone(zone, region) {
			zones = append(zones, zone)
		}
	}
	if len(zones) < 2 {
		ginkgo.Skip("zonal provisioning needs at least two distinct CSI availability zones")
	}
	volume.AllowedTopologyValues = zones
	claim, cleanup := volume.SetupDynamicPersistentVolumeClaim(ctx, client, ns, csiDriver, map[string]string{"skuName": "StandardSSD_LRS"})
	for _, fn := range cleanup {
		ginkgo.DeferCleanup(fn)
	}
	pod := baselinePod(ctx, client, ns, claim, "echo zonal > /mnt/data && grep -qx zonal /mnt/data", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, pod)
	pod.WaitForSuccess(ctx)
	livePod, err := client.CoreV1().Pods(ns.Name).Get(ctx, pod.pod.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)
	node, err := client.CoreV1().Nodes().Get(ctx, livePod.Spec.NodeName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	zone := node.Labels[driver.TopologyKey]
	gomega.Expect(zones).To(gomega.ContainElement(zone))
	claim.ValidateProvisionedPersistentVolume(ctx)
	pv := claim.persistentVolume
	gomega.Expect(pv.Spec.NodeAffinity).NotTo(gomega.BeNil())
	gomega.Expect(pv.Spec.NodeAffinity.Required).NotTo(gomega.BeNil())
	disks, err := baselineAzureClient().GetAzureDisksClient()
	framework.ExpectNoError(err)
	diskID := boundCSIDiskID(ctx, client, claim.persistentVolumeClaim)
	_, rg, name, err := azureutils.GetInfoFromURI(diskID)
	framework.ExpectNoError(err)
	disk, err := disks.Get(ctx, rg, name)
	framework.ExpectNoError(err)
	gomega.Expect(disk.Zones).To(gomega.ConsistOf(ptr.To(strings.TrimPrefix(zone, region+"-"))))

	for _, candidateZone := range zones {
		candidate := node.DeepCopy()
		candidate.Labels[driver.TopologyKey] = candidateZone
		candidate.Labels[v1.LabelTopologyZone] = candidateZone
		matches, err := scheduling.MatchNodeSelectorTerms(candidate, pv.Spec.NodeAffinity.Required)
		framework.ExpectNoError(err)
		gomega.Expect(matches).To(gomega.Equal(candidateZone == zone), "PV affinity evaluated in zone %s", candidateZone)
	}
}

func VerifyProvisioningParameters(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.DynamicPVTestDriver, region string) {
	arm := baselineAzureClient()
	disks, err := arm.GetAzureDisksClient()
	framework.ExpectNoError(err)
	for _, spec := range []struct {
		name       string
		parameters map[string]string
		sku, cache string
	}{
		{"defaults", map[string]string{}, "StandardSSD_LRS", "ReadOnly"},
		{"explicit options", map[string]string{"skuName": "Premium_LRS", "location": region, "cachingMode": "None"}, "Premium_LRS", "None"},
	} {
		ginkgo.By("checking provisioning with " + spec.name)
		volume := VolumeDetails{ClaimSize: "10Gi", VolumeAccessMode: v1.ReadWriteOnce, VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
		claim, cleanup := volume.SetupDynamicPersistentVolumeClaim(ctx, client, ns, csiDriver, spec.parameters)
		for _, fn := range cleanup {
			defer fn(ctx)
		}
		pod := baselinePod(ctx, client, ns, claim, "sleep 3600", false, "")
		defer removeBaselinePod(ctx, pod)
		pod.WaitForRunning(ctx)
		_, err := e2ekubectl.RunKubectl(ns.Name, "exec", pod.pod.Name, "--", "sh", "-ec",
			`awk '$2 == "/mnt" && $3 == "ext4" {found=1} END {exit !found}' /proc/mounts
			echo baseline > /mnt/data; grep -qx baseline /mnt/data`)
		framework.ExpectNoError(err, "checking default filesystem and workload I/O")
		claim.WaitForBound(ctx)
		diskID := boundCSIDiskID(ctx, client, claim.persistentVolumeClaim)
		_, rg, name, err := azureutils.GetInfoFromURI(diskID)
		framework.ExpectNoError(err)
		disk, err := disks.Get(ctx, rg, name)
		framework.ExpectNoError(err)
		gomega.Expect(disk.SKU).NotTo(gomega.BeNil())
		expectCrossRegionMatch(string(ptr.Deref(disk.SKU.Name, "")), spec.sku, "disk SKU")
		expectCrossRegionMatch(ptr.Deref(disk.Location, ""), region, "disk region")
		livePod, err := client.CoreV1().Pods(ns.Name).Get(ctx, pod.pod.Name, metav1.GetOptions{})
		framework.ExpectNoError(err)
		node, err := client.CoreV1().Nodes().Get(ctx, livePod.Spec.NodeName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		cache, err := arm.AttachedDiskCaching(ctx, node.Spec.ProviderID, diskID)
		framework.ExpectNoError(err)
		expectCrossRegionMatch(string(cache), spec.cache, "attachment caching mode")
	}

	for _, spec := range []struct{ key, value, message string }{
		{"skuName", "not-a-disk-sku", "not supported sku/storageaccounttype"},
		{"cachingMode", "WriteOnly", "not supported cachingmode"},
	} {
		ginkgo.By("rejecting invalid " + spec.key)
		volume := VolumeDetails{ClaimSize: "10Gi", VolumeAccessMode: v1.ReadWriteOnce, VolumeBindingMode: ptr.To(storagev1.VolumeBindingImmediate)}
		class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{spec.key: spec.value})
		defer cleanup(ctx)
		claim := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, volume.VolumeMode, volume.VolumeAccessMode, class.storageClass)
		claim.Create(ctx)
		defer func() {
			framework.ExpectNoError(client.CoreV1().PersistentVolumeClaims(ns.Name).Delete(ctx, claim.persistentVolumeClaim.Name, metav1.DeleteOptions{}))
		}()
		selector := "involvedObject.uid=" + string(claim.persistentVolumeClaim.UID) + ",reason=ProvisioningFailed"
		framework.ExpectNoError(e2eevents.WaitTimeoutForEvent(ctx, client, ns.Name, selector, spec.message, 3*time.Minute))
		live, err := client.CoreV1().PersistentVolumeClaims(ns.Name).Get(ctx, claim.persistentVolumeClaim.Name, metav1.GetOptions{})
		framework.ExpectNoError(err)
		gomega.Expect(live.Spec.VolumeName).To(gomega.BeEmpty())
	}
}

func VerifyStaticDiskImport(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver) {
	arm := baselineAzureClient()
	disks, err := arm.GetAzureDisksClient()
	framework.ExpectNoError(err)
	volume := VolumeDetails{ClaimSize: "10Gi", FSType: "ext4", VolumeAccessMode: v1.ReadWriteOnce}
	source, cleanup := volume.SetupDynamicPersistentVolumeClaim(ctx, client, ns, csiDriver, map[string]string{"skuName": "StandardSSD_ZRS"})
	for _, fn := range cleanup {
		ginkgo.DeferCleanup(fn)
	}
	const marker = "pre-existing-static-import-data"
	writer := baselinePod(ctx, client, ns, source, "echo "+marker+" > /mnt/data; sync; grep -qx "+marker+" /mnt/data", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, writer)
	writer.WaitForSuccess(ctx)
	removeBaselinePod(ctx, writer)

	ginkgo.By("waiting for the seeded disk to detach before copying it through Azure ARM")
	sourceID := boundCSIDiskID(ctx, client, source.persistentVolumeClaim)
	_, rg, sourceName, err := azureutils.GetInfoFromURI(sourceID)
	framework.ExpectNoError(err)
	var disk *compute.Disk
	framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		var err error
		disk, err = disks.Get(ctx, rg, sourceName)
		if err != nil {
			return false, err
		}
		return ptr.Deref(disk.ManagedBy, "") == "" && len(disk.ManagedByExtended) == 0, nil
	}), "waiting for Azure disk %s to detach", sourceID)
	name := ns.Name + "-static-import"
	ginkgo.DeferCleanup(disks.Delete, rg, name)
	imported, err := disks.CreateOrUpdate(ctx, rg, name, compute.Disk{
		Location: disk.Location,
		SKU:      &compute.DiskSKU{Name: ptr.To(compute.DiskStorageAccountTypesStandardSSDZRS)},
		Properties: &compute.DiskProperties{CreationData: &compute.CreationData{
			CreateOption:     ptr.To(compute.DiskCreateOptionCopy),
			SourceResourceID: ptr.To(sourceID),
		}},
	})
	framework.ExpectNoError(err)
	volume.VolumeID = ptr.Deref(imported.ID, "")
	gomega.Expect(volume.VolumeID).NotTo(gomega.BeEmpty())
	gomega.Expect(volume.VolumeID).NotTo(gomega.Equal(sourceID))
	claim, cleanup := volume.SetupPreProvisionedPersistentVolumeClaim(ctx, client, ns, csiDriver, nil)
	for _, fn := range cleanup {
		ginkgo.DeferCleanup(fn)
	}
	gomega.Expect(boundCSIDiskID(ctx, client, claim.persistentVolumeClaim)).To(gomega.Equal(volume.VolumeID))
	reader := baselinePod(ctx, client, ns, claim, "grep -qx "+marker+" /mnt/data", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, reader)
	reader.WaitForSuccess(ctx)
}

func VerifyCollocatedReadOnlyMount(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.DynamicPVTestDriver, volume VolumeDetails) {
	claim, cleanup := volume.SetupDynamicPersistentVolumeClaim(ctx, client, ns, csiDriver, nil)
	for _, fn := range cleanup {
		ginkgo.DeferCleanup(fn)
	}
	writer := baselinePod(ctx, client, ns, claim, "sleep 3600", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, writer)
	writer.WaitForRunning(ctx)
	_, err := e2ekubectl.RunKubectl(ns.Name, "exec", writer.pod.Name, "--", "sh", "-ec", "echo original > /mnt/data; sync")
	framework.ExpectNoError(err, "seeding the volume before starting the reader")
	liveWriter, err := client.CoreV1().Pods(ns.Name).Get(ctx, writer.pod.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(liveWriter.Spec.NodeName).NotTo(gomega.BeEmpty())

	ginkgo.By("reading existing data and rejecting writes on an independent mount on the writer's node")
	reader := baselinePod(ctx, client, ns, claim,
		`set -eu; grep -qx original /mnt/data
		if output=$( (echo changed >> /mnt/data) 2>&1); then exit 1; fi
		printf '%s\n' "$output" | grep -F 'Read-only file system'
		grep -qx original /mnt/data`, true, liveWriter.Spec.NodeName)
	ginkgo.DeferCleanup(removeBaselinePod, reader)
	reader.WaitForSuccess(ctx)
	removeBaselinePod(ctx, reader)

	ginkgo.By("allowing a second read-write RWO mount while the first writer is still running on the same node")
	secondWriter := baselinePod(ctx, client, ns, claim, "set -eu; grep -qx original /mnt/data; echo collocated >/mnt/second-writer; sync", false, liveWriter.Spec.NodeName)
	ginkgo.DeferCleanup(removeBaselinePod, secondWriter)
	secondWriter.WaitForSuccess(ctx)
	_, err = e2ekubectl.RunKubectl(ns.Name, "exec", writer.pod.Name, "--", "grep", "-qx", "collocated", "/mnt/second-writer")
	framework.ExpectNoError(err, "first writer reading the second writer's data")
	removeBaselinePod(ctx, secondWriter)
	removeBaselinePod(ctx, writer)

	ginkgo.By("remounting read-write and verifying both old and new data")
	remount := baselinePod(ctx, client, ns, claim, `set -eu
		test "$(cat /mnt/data)" = original
		echo new >> /mnt/data
		grep -qx new /mnt/data`, false, liveWriter.Spec.NodeName)
	defer removeBaselinePod(ctx, remount)
	remount.WaitForSuccess(ctx)
}

func VerifyMixedVolumePersistence(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.DynamicPVTestDriver, details PodDetails, parameters map[string]string) {
	writer, cleanup := details.SetupWithDynamicVolumes(ctx, client, ns, csiDriver, parameters)
	for _, fn := range cleanup {
		ginkgo.DeferCleanup(fn)
	}
	writer.Create(ctx)
	ginkgo.DeferCleanup(removeBaselinePod, writer)
	writer.WaitForSuccess(ctx)
	liveWriter, err := client.CoreV1().Pods(ns.Name).Get(ctx, writer.pod.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)
	removeBaselinePod(ctx, writer)

	ginkgo.By("checking both volumes from a new pod using the same claims")
	reader := NewTestPod(client, ns, `set -eu
		grep -qx 'hello world' /mnt/test-1/data
		test -b /dev/xvda
		dd if=/dev/xvda of=/tmp/block-marker bs=1 count=18
		printf 'mixed-block-marker' > /tmp/expected
		cmp /tmp/block-marker /tmp/expected`, false, "")
	reader.pod.Spec.Volumes = writer.pod.DeepCopy().Spec.Volumes
	reader.pod.Spec.Containers[0].VolumeDevices = writer.pod.Spec.Containers[0].VolumeDevices
	reader.pod.Spec.Containers[0].VolumeMounts = writer.pod.Spec.Containers[0].VolumeMounts
	reader.SetNodeSelector(map[string]string{"kubernetes.io/hostname": liveWriter.Spec.NodeName})
	reader.Create(ctx)
	ginkgo.DeferCleanup(removeBaselinePod, reader)
	reader.WaitForSuccess(ctx)
}

func baselinePod(ctx context.Context, client clientset.Interface, ns *v1.Namespace, claim *TestPersistentVolumeClaim, command string, readOnly bool, node string) *TestPod {
	pod := NewTestPod(client, ns, command, false, "")
	pod.SetupVolume(claim.persistentVolumeClaim, "disk", "/mnt", readOnly)
	if node != "" {
		pod.SetNodeSelector(map[string]string{"kubernetes.io/hostname": node})
	}
	pod.Create(ctx)
	return pod
}

func removeBaselinePod(ctx context.Context, pod *TestPod) {
	framework.ExpectNoError(e2epod.DeletePodWithWaitByName(ctx, pod.client, pod.pod.Name, pod.namespace.Name))
}
