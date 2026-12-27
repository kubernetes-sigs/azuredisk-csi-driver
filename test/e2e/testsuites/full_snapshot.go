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
	"errors"
	"net/http"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	snapshotclientset "github.com/kubernetes-csi/external-snapshotter/client/v4/clientset/versioned"
	typedsnapshot "github.com/kubernetes-csi/external-snapshotter/client/v4/clientset/versioned/typed/volumesnapshot/v1"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	restclientset "k8s.io/client-go/rest"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

func boundAzureSnapshot(ctx context.Context, api typedsnapshot.SnapshotV1Interface, snapshot *snapshotv1.VolumeSnapshot) (*snapshotv1.VolumeSnapshotContent, string) {
	ready, err := api.VolumeSnapshots(snapshot.Namespace).Get(ctx, snapshot.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(ready.Status).NotTo(gomega.BeNil())
	contentName := ptr.Deref(ready.Status.BoundVolumeSnapshotContentName, "")
	gomega.Expect(contentName).NotTo(gomega.BeEmpty())
	content, err := api.VolumeSnapshotContents().Get(ctx, contentName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(content.Status).NotTo(gomega.BeNil())
	id := ptr.Deref(content.Status.SnapshotHandle, "")
	gomega.Expect(id).NotTo(gomega.BeEmpty())
	return content, id
}

func VerifyFullSnapshot(ctx context.Context, client clientset.Interface, restClient restclientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, encryptionSet string) {
	volume := VolumeDetails{ClaimSize: "10Gi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
	params := map[string]string{"skuName": "StandardSSD_LRS"}
	if encryptionSet != "" {
		params["diskEncryptionSetID"] = encryptionSet
	}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, params)
	ginkgo.DeferCleanup(cleanup)
	source := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass)
	source.Create(ctx)
	ginkgo.DeferCleanup(source.Cleanup)
	writer := baselinePod(ctx, client, ns, source, "echo full-snapshot-original > /mnt/data && sync", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, writer)
	writer.WaitForSuccess(ctx)
	removeBaselinePod(ctx, writer)
	source.WaitForBound(ctx)
	sourceID := boundCSIDiskID(ctx, client, source.persistentVolumeClaim)
	sub, srcRG, _, err := azureutils.GetInfoFromURI(sourceID)
	framework.ExpectNoError(err)

	api := snapshotclientset.New(restClient).SnapshotV1()
	armSnapshots := baselineAzureClient().GetAzureSnapshotsClient()
	waitForContentDeletion := func(ctx context.Context, name string) {
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			_, err := api.VolumeSnapshotContents().Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}), "waiting for deletion of snapshot content %s", name)
	}
	restoreFrom := func(name string) {
		restore := NewTestPersistentVolumeClaimWithDataSource(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass,
			&v1.TypedLocalObjectReference{APIGroup: ptr.To(snapshotv1.GroupName), Kind: VolumeSnapshotKind, Name: name})
		restore.Create(ctx)
		ginkgo.DeferCleanup(restore.Cleanup)
		reader := baselinePod(ctx, client, ns, restore, "grep -qx full-snapshot-original /mnt/data", true, "")
		ginkgo.DeferCleanup(removeBaselinePod, reader)
		reader.WaitForSuccess(ctx)
		restore.WaitForBound(ctx)
	}
	for _, policy := range []snapshotv1.DeletionPolicy{snapshotv1.VolumeSnapshotContentDelete, snapshotv1.VolumeSnapshotContentRetain} {
		ginkgo.By("creating a full snapshot with deletion policy " + string(policy))
		snapshotClass, _ := CreateVolumeSnapshotClass(restClient, ns, map[string]string{
			"resourceGroup": srcRG, "incremental": "false", "networkAccessPolicy": "DenyAll",
			"publicNetworkAccess": "Disabled", "dataAccessAuthMode": "AzureActiveDirectory",
		}, csiDriver)
		snapshotClass.volumeSnapshotClass.DeletionPolicy = policy
		snapshotClass.Create(ctx)
		ginkgo.DeferCleanup(api.VolumeSnapshotClasses().Delete, snapshotClass.volumeSnapshotClass.Name, metav1.DeleteOptions{})
		snapshot := snapshotClass.CreateSnapshot(ctx, source.persistentVolumeClaim)
		ginkgo.DeferCleanup(func(ctx context.Context) {
			err := api.VolumeSnapshots(ns.Name).Delete(ctx, snapshot.Name, metav1.DeleteOptions{})
			if !apierrors.IsNotFound(err) {
				framework.ExpectNoError(err)
			}
		})
		snapshotClass.ReadyToUse(ctx, snapshot)
		content, snapshotID := boundAzureSnapshot(ctx, api, snapshot)
		contentName := content.Name
		rg, name := crossRegionResourceName(snapshotID, sub)
		expectCrossRegionMatch(rg, srcRG, "snapshot resource group")
		if policy == snapshotv1.VolumeSnapshotContentRetain {
			ginkgo.DeferCleanup(func(ctx context.Context) {
				err := api.VolumeSnapshots(ns.Name).Delete(ctx, snapshot.Name, metav1.DeleteOptions{})
				if !apierrors.IsNotFound(err) {
					framework.ExpectNoError(err)
				}

				err = armSnapshots.Delete(ctx, rg, name)
				if !snapshotARMNotFound(err) {
					framework.ExpectNoError(err)
				}
				err = api.VolumeSnapshotContents().Delete(ctx, contentName, metav1.DeleteOptions{})
				if !apierrors.IsNotFound(err) {
					framework.ExpectNoError(err)
				}
			})
		}
		gomega.Expect(content.Spec.DeletionPolicy).To(gomega.Equal(policy))
		actual, err := armSnapshots.Get(ctx, rg, name)
		framework.ExpectNoError(err, "reading Azure snapshot %s", snapshotID)
		expectCrossRegionMatch(azureutils.GetSourceVolumeID(actual), sourceID, "snapshot source disk")
		gomega.Expect(actual.Properties).NotTo(gomega.BeNil())
		properties := actual.Properties
		gomega.Expect(properties.Incremental).To(gomega.Equal(ptr.To(false)), "Azure must report a full snapshot")
		gomega.Expect(properties.NetworkAccessPolicy).To(gomega.Equal(ptr.To(armcompute.NetworkAccessPolicyDenyAll)))
		gomega.Expect(properties.PublicNetworkAccess).To(gomega.Equal(ptr.To(armcompute.PublicNetworkAccessDisabled)))
		gomega.Expect(properties.DataAccessAuthMode).To(gomega.Equal(ptr.To(armcompute.DataAccessAuthModeAzureActiveDirectory)))
		gomega.Expect(properties.Encryption).NotTo(gomega.BeNil())
		if encryptionSet == "" {
			gomega.Expect(properties.Encryption.Type).To(gomega.Equal(ptr.To(armcompute.EncryptionTypeEncryptionAtRestWithPlatformKey)))
			gomega.Expect(ptr.Deref(properties.Encryption.DiskEncryptionSetID, "")).To(gomega.BeEmpty())
		} else {
			gomega.Expect(properties.Encryption.Type).To(gomega.Equal(ptr.To(armcompute.EncryptionTypeEncryptionAtRestWithCustomerKey)))
			expectCrossRegionMatch(ptr.Deref(properties.Encryption.DiskEncryptionSetID, ""), encryptionSet, "snapshot Disk Encryption Set")
		}

		if policy == snapshotv1.VolumeSnapshotContentDelete {
			restoreFrom(snapshot.Name)
		}

		ginkgo.By("verifying that deleting the VolumeSnapshot honors the " + string(policy) + " policy in Kubernetes and Azure")
		snapshotClass.DeleteSnapshot(ctx, snapshot)
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			_, err := api.VolumeSnapshots(ns.Name).Get(ctx, snapshot.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}))
		if policy == snapshotv1.VolumeSnapshotContentRetain {
			_, err = api.VolumeSnapshotContents().Get(ctx, contentName, metav1.GetOptions{})
			framework.ExpectNoError(err, "Retain must preserve the snapshot content")
			_, err = armSnapshots.Get(ctx, rg, name)
			framework.ExpectNoError(err, "Retain must preserve the Azure snapshot")

			ginkgo.By("re-importing the retained Azure snapshot and restoring the original data")
			framework.ExpectNoError(api.VolumeSnapshotContents().Delete(ctx, contentName, metav1.DeleteOptions{}))
			waitForContentDeletion(ctx, contentName)
			importName := snapshot.Name + "-import"
			imported, err := api.VolumeSnapshotContents().Create(ctx, &snapshotv1.VolumeSnapshotContent{
				TypeMeta:   metav1.TypeMeta{Kind: "VolumeSnapshotContent", APIVersion: SnapshotAPIVersion},
				ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-" + importName},
				Spec: snapshotv1.VolumeSnapshotContentSpec{
					VolumeSnapshotRef: v1.ObjectReference{Name: importName, Namespace: ns.Name},
					Driver:            content.Spec.Driver, DeletionPolicy: snapshotv1.VolumeSnapshotContentDelete,
					Source: snapshotv1.VolumeSnapshotContentSource{SnapshotHandle: ptr.To(snapshotID)},
				},
			}, metav1.CreateOptions{})
			framework.ExpectNoError(err)
			ginkgo.DeferCleanup(func(ctx context.Context) {
				err := api.VolumeSnapshotContents().Delete(ctx, imported.Name, metav1.DeleteOptions{})
				if !apierrors.IsNotFound(err) {
					framework.ExpectNoError(err)
				}
			})
			importedSnapshot, err := api.VolumeSnapshots(ns.Name).Create(ctx, &snapshotv1.VolumeSnapshot{
				TypeMeta:   metav1.TypeMeta{Kind: VolumeSnapshotKind, APIVersion: SnapshotAPIVersion},
				ObjectMeta: metav1.ObjectMeta{Name: importName},
				Spec: snapshotv1.VolumeSnapshotSpec{
					Source: snapshotv1.VolumeSnapshotSource{VolumeSnapshotContentName: ptr.To(imported.Name)},
				},
			}, metav1.CreateOptions{})
			framework.ExpectNoError(err)
			deleteImport := func(ctx context.Context) {
				err := api.VolumeSnapshots(ns.Name).Delete(ctx, importName, metav1.DeleteOptions{})
				if !apierrors.IsNotFound(err) {
					framework.ExpectNoError(err)
				}
			}
			ginkgo.DeferCleanup(deleteImport)
			snapshotClass.ReadyToUse(ctx, importedSnapshot)
			imported, importedID := boundAzureSnapshot(ctx, api, importedSnapshot)
			expectCrossRegionMatch(importedID, snapshotID, "re-imported snapshot handle")
			restoreFrom(importName)
			deleteImport(ctx)
			waitForContentDeletion(ctx, imported.Name)
			deleteImport(ctx)
		} else {
			waitForContentDeletion(ctx, contentName)
		}
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			_, err := armSnapshots.Get(ctx, rg, name)
			if snapshotARMNotFound(err) {
				return true, nil
			}
			return false, err
		}), "Delete must remove Azure snapshot %s", snapshotID)
	}
}

func snapshotARMNotFound(err error) bool {
	var response *azcore.ResponseError
	return errors.As(err, &response) && response.StatusCode == http.StatusNotFound
}
