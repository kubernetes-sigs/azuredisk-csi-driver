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

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	e2eevents "k8s.io/kubernetes/test/e2e/framework/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/diskclient"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureconstants"
	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

const cloneSize = "10Gi"

func VerifySameSizeCloneRetry(ctx context.Context, client clientset.Interface, ns, other *v1.Namespace, csiDriver driver.DynamicPVTestDriver) {
	volume := VolumeDetails{ClaimSize: cloneSize, VolumeBindingMode: ptr.To(storagev1.VolumeBindingImmediate)}
	sc, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": "StandardSSD_LRS"})
	ginkgo.DeferCleanup(cleanup)

	foreign := NewTestPersistentVolumeClaim(client, other, cloneSize, FileSystem, v1.ReadWriteOnce, sc.storageClass)
	foreign.Create(ctx)
	ginkgo.DeferCleanup(foreign.Cleanup)
	foreign.WaitForBound(ctx)
	disks, err := baselineAzureClient().GetAzureDisksClient()
	framework.ExpectNoError(err)
	foreignID := boundCSIDiskID(ctx, client, foreign.persistentVolumeClaim)
	_, rg, _, err := azureutils.GetInfoFromURI(foreignID)
	framework.ExpectNoError(err)

	ginkgo.By("rejecting a local clone reference when its source name exists only in another namespace")
	source := NewTestPersistentVolumeClaim(client, ns, cloneSize, FileSystem, v1.ReadWriteOnce, sc.storageClass)
	ginkgo.DeferCleanup(func(ctx context.Context) {
		if source.persistentVolumeClaim != nil {
			source.Cleanup(ctx)
		}
	})
	target := newSameSizeClone(ctx, client, ns, sc.storageClass, foreign.persistentVolumeClaim.Name)
	waitForCloneFailure(ctx, client, ns, target, "not found")
	expectCloneDisks(ctx, disks, rg, target)

	ginkgo.By("letting the same target PVC retry once its source exists in the local namespace")
	source.requestedPersistentVolumeClaim = generatePVC(ns.Name, sc.storageClass.Name, foreign.persistentVolumeClaim.Name, cloneSize, source.volumeMode, source.accessMode, nil)
	source.persistentVolumeClaim, err = client.CoreV1().PersistentVolumeClaims(ns.Name).Create(ctx, source.requestedPersistentVolumeClaim, metav1.CreateOptions{})
	framework.ExpectNoError(err)
	source.WaitForBound(ctx)
	targetUID := target.persistentVolumeClaim.UID
	target.WaitForBound(ctx)
	gomega.Expect(target.persistentVolumeClaim.UID).To(gomega.Equal(targetUID))
	target.ValidateProvisionedPersistentVolume(ctx)

	sourceID := boundCSIDiskID(ctx, client, source.persistentVolumeClaim)
	targetID := boundCSIDiskID(ctx, client, target.persistentVolumeClaim)
	gomega.Expect(targetID).NotTo(gomega.BeElementOf(sourceID, foreignID))
	verifyAzureClone(ctx, disks, targetID, sourceID, "")
	expectCloneDisks(ctx, disks, rg, target, targetID)
	pod := baselinePod(ctx, client, ns, target, "echo retry-ok > /mnt/data && grep -qx retry-ok /mnt/data", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, pod)
	pod.WaitForSuccess(ctx)
}

func VerifySameSizeCloneAuthorization(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.DynamicPVTestDriver, deniedRG string) {
	volume := VolumeDetails{ClaimSize: cloneSize, VolumeBindingMode: ptr.To(storagev1.VolumeBindingImmediate)}
	sourceClass, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": "StandardSSD_LRS"})
	ginkgo.DeferCleanup(cleanup)
	source := NewTestPersistentVolumeClaim(client, ns, cloneSize, FileSystem, v1.ReadWriteOnce, sourceClass.storageClass)
	source.Create(ctx)
	ginkgo.DeferCleanup(source.Cleanup)
	source.WaitForBound(ctx)

	targetClass, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": "StandardSSD_LRS", "resourceGroup": deniedRG})
	ginkgo.DeferCleanup(cleanup)
	disks, err := baselineAzureClient().GetAzureDisksClient()
	framework.ExpectNoError(err)
	sourceID := boundCSIDiskID(ctx, client, source.persistentVolumeClaim)
	_, sourceRG, _, err := azureutils.GetInfoFromURI(sourceID)
	framework.ExpectNoError(err)
	gomega.Expect(strings.EqualFold(sourceRG, deniedRG)).To(gomega.BeFalse(), "the denied resource group must be separate from the source")

	ginkgo.By("verifying Azure denies the clone without creating a target disk or falling back to the source resource group")
	target := newSameSizeClone(ctx, client, ns, targetClass.storageClass, source.persistentVolumeClaim.Name)
	waitForCloneFailure(ctx, client, ns, target, "AuthorizationFailed")
	expectCloneDisks(ctx, disks, deniedRG, target)
	expectCloneDisks(ctx, disks, sourceRG, target)
}

func VerifySameSizeCloneDeletion(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.DynamicPVTestDriver, encryptionSet string) {
	volume := VolumeDetails{ClaimSize: cloneSize, VolumeBindingMode: ptr.To(storagev1.VolumeBindingImmediate)}
	parameters := map[string]string{"skuName": "StandardSSD_LRS"}
	if encryptionSet != "" {
		parameters["diskEncryptionSetID"] = encryptionSet
	}
	sc, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, parameters)
	ginkgo.DeferCleanup(cleanup)
	source := NewTestPersistentVolumeClaim(client, ns, cloneSize, FileSystem, v1.ReadWriteOnce, sc.storageClass)
	source.Create(ctx)
	ginkgo.DeferCleanup(source.Cleanup)
	source.WaitForBound(ctx)
	writer := baselinePod(ctx, client, ns, source, "echo original-clone-data > /mnt/data && sync", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, writer)
	writer.WaitForSuccess(ctx)
	removeBaselinePod(ctx, writer)

	disks, err := baselineAzureClient().GetAzureDisksClient()
	framework.ExpectNoError(err)
	sourceID := boundCSIDiskID(ctx, client, source.persistentVolumeClaim)
	_, rg, name, err := azureutils.GetInfoFromURI(sourceID)
	framework.ExpectNoError(err)
	framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		disk, err := disks.Get(ctx, rg, name)
		if err != nil {
			return false, err
		}
		expectCloneEncryption(disk, encryptionSet)
		return ptr.Deref(disk.ManagedBy, "") == "" && len(disk.ManagedByExtended) == 0, nil
	}), "waiting for source disk %s to detach", sourceID)

	target := newSameSizeClone(ctx, client, ns, sc.storageClass, source.persistentVolumeClaim.Name)
	target.WaitForBound(ctx)
	target.ValidateProvisionedPersistentVolume(ctx)
	targetID := boundCSIDiskID(ctx, client, target.persistentVolumeClaim)
	gomega.Expect(targetID).NotTo(gomega.Equal(sourceID))
	verifyAzureClone(ctx, disks, targetID, sourceID, encryptionSet)

	ginkgo.By("rejecting a clone while its source PVC is terminating")
	holder := baselinePod(ctx, client, ns, source, "sleep 3600", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, holder)
	holder.WaitForRunning(ctx)
	claims := client.CoreV1().PersistentVolumeClaims(ns.Name)
	framework.ExpectNoError(claims.Delete(ctx, source.persistentVolumeClaim.Name, metav1.DeleteOptions{}))
	terminating, err := claims.Get(ctx, source.persistentVolumeClaim.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(terminating.DeletionTimestamp).NotTo(gomega.BeNil())
	rejected := newSameSizeClone(ctx, client, ns, sc.storageClass, source.persistentVolumeClaim.Name)
	waitForCloneFailure(ctx, client, ns, rejected, "currently being deleted")
	expectCloneDisks(ctx, disks, rg, rejected)

	ginkgo.By("verifying the completed clone can still mount and read its data after Azure deletes the source")
	removeBaselinePod(ctx, holder)
	source.Cleanup(ctx)
	framework.ExpectNoError(waitForAzureDiskDeletion(ctx, disks, rg, name))
	reader := baselinePod(ctx, client, ns, target, "grep -qx original-clone-data /mnt/data", true, "")
	ginkgo.DeferCleanup(removeBaselinePod, reader)
	reader.WaitForSuccess(ctx)
}

func newSameSizeClone(ctx context.Context, client clientset.Interface, ns *v1.Namespace, sc *storagev1.StorageClass, source string) *TestPersistentVolumeClaim {
	claim := NewTestPersistentVolumeClaimWithDataSource(client, ns, cloneSize, FileSystem, v1.ReadWriteOnce, sc,
		&v1.TypedLocalObjectReference{Kind: VolumePVCKind, Name: source})
	claim.Create(ctx)
	ginkgo.DeferCleanup(claim.Cleanup)
	return claim
}

func waitForCloneFailure(ctx context.Context, client clientset.Interface, ns *v1.Namespace, claim *TestPersistentVolumeClaim, message string) {
	selector := "involvedObject.uid=" + string(claim.persistentVolumeClaim.UID) + ",reason=ProvisioningFailed"
	framework.ExpectNoError(e2eevents.WaitTimeoutForEvent(ctx, client, ns.Name, selector, message, 3*time.Minute))
	assertUnboundClaim(ctx, client, ns, claim)
}

func verifyAzureClone(ctx context.Context, disks diskclient.Interface, id, sourceID, encryptionSet string) {
	_, rg, name, err := azureutils.GetInfoFromURI(id)
	framework.ExpectNoError(err)
	disk, err := disks.Get(ctx, rg, name)
	framework.ExpectNoError(err)
	gomega.Expect(disk.Properties).NotTo(gomega.BeNil())
	gomega.Expect(ptr.Deref(disk.Properties.DiskSizeGB, 0)).To(gomega.Equal(int32(10)))
	gomega.Expect(disk.Properties.CreationData).NotTo(gomega.BeNil())
	gomega.Expect(ptr.Deref(disk.Properties.CreationData.CreateOption, "")).To(gomega.Equal(armcompute.DiskCreateOptionCopy))
	gomega.Expect(strings.EqualFold(ptr.Deref(disk.Properties.CreationData.SourceResourceID, ""), sourceID)).To(gomega.BeTrue(), "Azure copy must reference the local source disk")
	expectCloneEncryption(disk, encryptionSet)
}

func expectCloneEncryption(disk *armcompute.Disk, encryptionSet string) {
	if encryptionSet == "" {
		return
	}
	gomega.Expect(disk.Properties).NotTo(gomega.BeNil())
	gomega.Expect(disk.Properties.Encryption).NotTo(gomega.BeNil())
	gomega.Expect(ptr.Deref(disk.Properties.Encryption.Type, "")).To(gomega.Equal(armcompute.EncryptionTypeEncryptionAtRestWithCustomerKey))
	gomega.Expect(strings.EqualFold(ptr.Deref(disk.Properties.Encryption.DiskEncryptionSetID, ""), encryptionSet)).To(gomega.BeTrue(), "disk must use the configured Disk Encryption Set")
}

func expectCloneDisks(ctx context.Context, disks diskclient.Interface, rg string, claim *TestPersistentVolumeClaim, want ...string) {
	list, err := disks.List(ctx, rg)
	framework.ExpectNoError(err)
	var matching []string
	for _, disk := range list {
		if ptr.Deref(disk.Tags[azureconstants.PvcNameTag], "") == claim.persistentVolumeClaim.Name &&
			ptr.Deref(disk.Tags[azureconstants.PvcNamespaceTag], "") == claim.persistentVolumeClaim.Namespace {
			matching = append(matching, strings.ToLower(ptr.Deref(disk.ID, "")))
		}
	}
	for i := range want {
		want[i] = strings.ToLower(want[i])
	}
	gomega.Expect(matching).To(gomega.ConsistOf(want), "Azure disks for PVC %s/%s", claim.persistentVolumeClaim.Namespace, claim.persistentVolumeClaim.Name)
}
