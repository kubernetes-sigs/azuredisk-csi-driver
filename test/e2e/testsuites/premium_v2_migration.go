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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	snapshotclientset "github.com/kubernetes-csi/external-snapshotter/client/v4/clientset/versioned"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	restclientset "k8s.io/client-go/rest"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azuredisk"
	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

func VerifyPremiumV2Migration(ctx context.Context, client clientset.Interface, restClient restclientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, inPlace bool) {
	const premium, premiumV2 = "Premium_LRS", "PremiumV2_LRS"
	volume := VolumeDetails{ClaimSize: "32Gi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
	arm := baselineAzureClient()
	disks, err := arm.GetAzureDisksClient()
	framework.ExpectNoError(err)
	pvs := client.CoreV1().PersistentVolumes()
	claims := client.CoreV1().PersistentVolumeClaims(ns.Name)
	makeClass := func(sku string) *storagev1.StorageClass {
		class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": sku, "cachingMode": "None"})
		ginkgo.DeferCleanup(cleanup)
		return class.storageClass
	}
	premiumClass := makeClass(premium)
	run := func(claim *TestPersistentVolumeClaim, command string) {
		pod := baselinePod(ctx, client, ns, claim, command, false, "")
		ginkgo.DeferCleanup(removeBaselinePod, pod)
		pod.WaitForSuccess(ctx)
		removeBaselinePod(ctx, pod)
	}
	diskFor := func(ctx context.Context, id string) (*armcompute.Disk, error) {
		_, rg, name, err := azureutils.GetInfoFromURI(id)
		if err != nil {
			return nil, err
		}
		return disks.Get(ctx, rg, name)
	}
	createClaim := func(class *storagev1.StorageClass, dataSource *v1.TypedLocalObjectReference) *TestPersistentVolumeClaim {
		claim := NewTestPersistentVolumeClaimWithDataSource(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class, dataSource)
		claim.Create(ctx)
		ginkgo.DeferCleanup(func(ctx context.Context) {
			pvc, err := claims.Get(ctx, claim.persistentVolumeClaim.Name, metav1.GetOptions{})
			framework.ExpectNoError(err)
			var id string
			if pvc.Spec.VolumeName != "" {
				id = boundCSIDiskID(ctx, client, pvc)
			}
			claim.Cleanup(ctx)
			if id != "" {
				_, rg, name, err := azureutils.GetInfoFromURI(id)
				framework.ExpectNoError(err)
				framework.ExpectNoError(waitForAzureDiskDeletion(ctx, disks, rg, name), "waiting for deletion of %s", id)
			}
		})
		return claim
	}

	source := createClaim(premiumClass, nil)
	run(source, `set -eu; cd /mnt; dd if=/dev/urandom of=payload bs=1M count=256; sha256sum payload > checksum; sync`)
	sourcePVC := source.WaitForBound(ctx)
	sourcePV, err := pvs.Get(ctx, sourcePVC.Spec.VolumeName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(sourcePV.Spec.CSI).NotTo(gomega.BeNil())
	sourceID := sourcePV.Spec.CSI.VolumeHandle
	sourceDisk, err := diskFor(ctx, sourceID)
	framework.ExpectNoError(err)
	gomega.Expect(sourceDisk.SKU).NotTo(gomega.BeNil())
	gomega.Expect(string(ptr.Deref(sourceDisk.SKU.Name, ""))).To(gomega.Equal(premium))
	_, sourceRG, _, err := azureutils.GetInfoFromURI(sourceID)
	framework.ExpectNoError(err)

	ginkgo.By("taking an incremental snapshot of the original Premium SSD disk")
	api := snapshotclientset.New(restClient).SnapshotV1()
	snapshotClass, _ := CreateVolumeSnapshotClass(restClient, ns, map[string]string{"incremental": "true", "resourceGroup": sourceRG}, csiDriver)
	snapshotClass.Create(ctx)
	ginkgo.DeferCleanup(api.VolumeSnapshotClasses().Delete, snapshotClass.volumeSnapshotClass.Name, metav1.DeleteOptions{})
	snapshot := snapshotClass.CreateSnapshot(ctx, source.persistentVolumeClaim)
	var snapshotID string
	snapshots := arm.GetAzureSnapshotsClient()
	ginkgo.DeferCleanup(func(ctx context.Context) {
		snapshotClass.DeleteSnapshot(ctx, snapshot)
		if snapshotID == "" {
			return
		}
		_, rg, name, err := azureutils.GetInfoFromURI(snapshotID)
		framework.ExpectNoError(err)
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			_, err := snapshots.Get(ctx, rg, name)
			var response *azcore.ResponseError
			if errors.As(err, &response) && response.StatusCode == http.StatusNotFound {
				return true, nil
			}
			return false, err
		}), "waiting for deletion of %s", snapshotID)
	})
	snapshotClass.ReadyToUse(ctx, snapshot)
	_, snapshotID = boundAzureSnapshot(ctx, api, snapshot)
	_, snapshotRG, snapshotName, err := azureutils.GetInfoFromURI(snapshotID)
	framework.ExpectNoError(err)
	actual, err := snapshots.Get(ctx, snapshotRG, snapshotName)
	framework.ExpectNoError(err)
	gomega.Expect(actual.Properties).NotTo(gomega.BeNil())
	gomega.Expect(actual.Properties.Incremental).To(gomega.Equal(ptr.To(true)))
	gomega.Expect(strings.EqualFold(azureutils.GetSourceVolumeID(actual), sourceID)).To(gomega.BeTrue())
	dataSource := &v1.TypedLocalObjectReference{APIGroup: ptr.To(snapshotv1.GroupName), Kind: VolumeSnapshotKind, Name: snapshot.Name}

	target := source
	targetPVC := sourcePVC
	targetID := sourceID
	if inPlace {
		ginkgo.By("waiting for Azure to detach the source before requesting the SKU change")
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			disk, err := diskFor(ctx, sourceID)
			return err == nil && disk.Properties != nil && ptr.Deref(disk.Properties.DiskState, "") == armcompute.DiskStateUnattached, err
		}))
		classes := client.StorageV1().VolumeAttributesClasses()
		vac, err := classes.Create(ctx, &storagev1.VolumeAttributesClass{
			ObjectMeta: metav1.ObjectMeta{GenerateName: ns.Name + "-migration-"},
			DriverName: premiumClass.Provisioner,
			Parameters: map[string]string{"skuName": premiumV2},
		}, metav1.CreateOptions{})
		framework.ExpectNoError(err)
		ginkgo.DeferCleanup(classes.Delete, vac.Name, metav1.DeleteOptions{})
		patch, err := json.Marshal(map[string]any{"spec": map[string]string{"volumeAttributesClassName": vac.Name}})
		framework.ExpectNoError(err)
		_, err = claims.Patch(ctx, sourcePVC.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		framework.ExpectNoError(err)
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 3*time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
			current, err := claims.Get(ctx, sourcePVC.Name, metav1.GetOptions{})
			if err != nil {
				return false, err
			}
			if current.UID != sourcePVC.UID || current.Spec.VolumeName != sourcePV.Name || current.Status.Phase != v1.ClaimBound {
				return false, fmt.Errorf("PVC %s did not stay bound to PV %s", sourcePVC.Name, sourcePV.Name)
			}
			if status := current.Status.ModifyVolumeStatus; status != nil && status.Status == v1.PersistentVolumeClaimModifyVolumeInfeasible {
				return false, fmt.Errorf("PVC %s reports the Premium SSD v2 migration is infeasible", sourcePVC.Name)
			}
			return ptr.Deref(current.Status.CurrentVolumeAttributesClassName, "") == vac.Name && current.Status.ModifyVolumeStatus == nil, nil
		}), "waiting for VAC %s to apply", vac.Name)
	} else {
		ginkgo.By("binding a new Premium SSD v2 disk from the snapshot")
		target = createClaim(makeClass(premiumV2), dataSource)
		pod := baselinePod(ctx, client, ns, target, "true", true, "")
		ginkgo.DeferCleanup(removeBaselinePod, pod)
		targetPVC = target.WaitForBound(ctx)
		targetID = boundCSIDiskID(ctx, client, target.persistentVolumeClaim)
		gomega.Expect(strings.EqualFold(targetID, sourceID)).To(gomega.BeFalse())
		removeBaselinePod(ctx, pod)
	}

	ginkgo.By("waiting for the target SKU, Azure copy completion and the driver's migration completion event")
	selector := fields.OneTermEqualSelector("involvedObject.uid", string(targetPVC.UID)).String()
	var last string
	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 15*time.Minute, true, func(ctx context.Context) (bool, error) {
		disk, err := diskFor(ctx, targetID)
		if err != nil {
			return false, err
		}
		if disk.SKU == nil || disk.Properties == nil {
			return false, fmt.Errorf("disk %s has no SKU or properties", targetID)
		}
		if !inPlace && (disk.Properties.CreationData == nil || !strings.EqualFold(ptr.Deref(disk.Properties.CreationData.SourceResourceID, ""), snapshotID)) {
			return false, fmt.Errorf("disk %s was not created from snapshot %s", targetID, snapshotID)
		}
		events, err := client.CoreV1().Events(ns.Name).List(ctx, metav1.ListOptions{FieldSelector: selector})
		if err != nil {
			return false, err
		}
		started, completed := false, false
		for _, event := range events.Items {
			switch event.Reason {
			case azuredisk.ReasonSKUMigrationStarted:
				started = true
			case azuredisk.ReasonSKUMigrationCompleted:
				completed = true
			case azuredisk.ReasonSKUMigrationTimeout:
				return false, fmt.Errorf("driver reported a migration timeout: %s", event.Message)
			}
		}
		pv, err := pvs.Get(ctx, targetPVC.Spec.VolumeName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if pv.Spec.CSI == nil || !strings.EqualFold(pv.Spec.CSI.VolumeHandle, targetID) || (inPlace && pv.UID != sourcePV.UID) {
			return false, fmt.Errorf("PV %s no longer references the expected disk %s", pv.Name, targetID)
		}
		// Azure omits CompletionPercent when no background copy is pending.
		percent := ptr.Deref(disk.Properties.CompletionPercent, 100)
		last = fmt.Sprintf("SKU=%s completion=%.1f%% started=%t completed=%t labeled=%t", ptr.Deref(disk.SKU.Name, ""), percent, started, completed, pv.Labels[azuredisk.LabelMigrationInProgress] == "true")
		return string(ptr.Deref(disk.SKU.Name, "")) == premiumV2 && ptr.Deref(disk.Properties.ProvisioningState, "") == "Succeeded" &&
			percent >= 100 && started && completed && pv.Labels[azuredisk.LabelMigrationInProgress] != "true", nil
	})
	framework.ExpectNoError(err, "waiting for migration of %s (last observation: %s)", targetID, last)
	run(target, `set -eu; cd /mnt; sha256sum -c checksum; echo migrated > new; sync; grep -qx migrated new`)

	if inPlace {
		ginkgo.By("recovering the original data onto a Premium SSD from the pre-conversion snapshot")
		rollback := createClaim(premiumClass, dataSource)
		run(rollback, `set -eu; cd /mnt; sha256sum -c checksum; test ! -e new`)
		rollback.WaitForBound(ctx)
		rollbackID := boundCSIDiskID(ctx, client, rollback.persistentVolumeClaim)
		gomega.Expect(strings.EqualFold(rollbackID, sourceID)).To(gomega.BeFalse())
		disk, err := diskFor(ctx, rollbackID)
		framework.ExpectNoError(err)
		gomega.Expect(disk.SKU).NotTo(gomega.BeNil())
		gomega.Expect(string(ptr.Deref(disk.SKU.Name, ""))).To(gomega.Equal(premium))
	} else {
		ginkgo.By("remounting the retained original disk as a fallback")
		run(source, `set -eu; cd /mnt; sha256sum -c checksum; test ! -e new`)
	}
}
