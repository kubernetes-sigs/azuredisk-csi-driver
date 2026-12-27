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
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/google/uuid"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	snapshotclientset "github.com/kubernetes-csi/external-snapshotter/client/v4/clientset/versioned"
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
	"sigs.k8s.io/azuredisk-csi-driver/test/utils/azure"
	"sigs.k8s.io/azuredisk-csi-driver/test/utils/credentials"
)

func VerifyCrossSubscriptionSnapshot(ctx context.Context, client clientset.Interface, restClient restclientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, denyWrite bool) {
	const subscriptionEnv = "AZURE_DISK_E2E_SNAPSHOT_TARGET_SUBSCRIPTION"
	resourceGroupEnv := "AZURE_DISK_E2E_SNAPSHOT_TARGET_RESOURCE_GROUP"
	if denyWrite {
		resourceGroupEnv = "AZURE_DISK_E2E_SNAPSHOT_DENIED_RESOURCE_GROUP"
	}
	subscription := strings.TrimSpace(os.Getenv(subscriptionEnv))
	targetRG := strings.TrimSpace(os.Getenv(resourceGroupEnv))
	if subscription == "" || targetRG == "" {
		ginkgo.Skip("set " + subscriptionEnv + " and " + resourceGroupEnv + " to approved Azure test fixtures")
	}
	// Reject the documented placeholder before creating any Azure clients.
	targetSub, err := uuid.Parse(subscription)
	framework.ExpectNoError(err, "%s must be a subscription UUID", subscriptionEnv)
	gomega.Expect(targetSub).NotTo(gomega.Equal(uuid.Nil), "%s must identify an approved test subscription", subscriptionEnv)
	creds, err := credentials.CreateAzureCredentialFile()
	framework.ExpectNoError(err)
	gomega.Expect(strings.EqualFold(creds.SubscriptionID, targetSub.String())).To(gomega.BeFalse(), "target subscription must differ from the source")
	sourceAzure, err := azure.GetAzureClient(creds.Cloud, creds.SubscriptionID, creds.AADClientID, creds.TenantID, creds.AADClientSecret, creds.AADFederatedTokenFile)
	framework.ExpectNoError(err)
	targetAzure, err := azure.GetAzureClient(creds.Cloud, targetSub.String(), creds.AADClientID, creds.TenantID, creds.AADClientSecret, creds.AADFederatedTokenFile)
	framework.ExpectNoError(err)
	targetSnapshots := targetAzure.GetAzureSnapshotsClient()
	// Verify the runner can read the target before checking the controller's permissions.
	_, err = targetSnapshots.List(ctx, targetRG)
	framework.ExpectNoError(err, "listing snapshots in destination resource group %s", targetRG)

	volume := VolumeDetails{ClaimSize: "10Gi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingImmediate)}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": "StandardSSD_LRS"})
	ginkgo.DeferCleanup(cleanup)
	source := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass)
	source.Create(ctx)
	ginkgo.DeferCleanup(source.Cleanup)
	source.WaitForBound(ctx)
	sourceID := boundCSIDiskID(ctx, client, source.persistentVolumeClaim)
	sourceSub, sourceRG, diskName, err := azureutils.GetInfoFromURI(sourceID)
	framework.ExpectNoError(err)
	gomega.Expect(strings.EqualFold(sourceSub, creds.SubscriptionID)).To(gomega.BeTrue(), "source disk %s must be in the source subscription", sourceID)
	sourceDisks, err := sourceAzure.GetAzureDisksClient()
	framework.ExpectNoError(err)
	sourceDisk, err := sourceDisks.Get(ctx, sourceRG, diskName)
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(func(ctx context.Context) {
		source.Cleanup(ctx)
		framework.ExpectNoError(waitForAzureDiskDeletion(ctx, sourceDisks, sourceRG, diskName), "source disk %s must be deleted", sourceID)
	})

	params := map[string]string{"subscriptionID": targetSub.String(), "resourceGroup": targetRG, "incremental": "false"}

	api := snapshotclientset.New(restClient).SnapshotV1()
	snapshotClass, _ := CreateVolumeSnapshotClass(restClient, ns, params, csiDriver)
	snapshotClass.volumeSnapshotClass.DeletionPolicy = snapshotv1.VolumeSnapshotContentDelete
	snapshotClass.Create(ctx)
	ginkgo.DeferCleanup(api.VolumeSnapshotClasses().Delete, snapshotClass.volumeSnapshotClass.Name, metav1.DeleteOptions{})
	snapshot := snapshotClass.CreateSnapshot(ctx, source.persistentVolumeClaim)
	snapshots := api.VolumeSnapshots(ns.Name)
	deleteSnapshot := func(ctx context.Context) {
		err := snapshots.Delete(ctx, snapshot.Name, metav1.DeleteOptions{})
		if !apierrors.IsNotFound(err) {
			framework.ExpectNoError(err)
		}
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			_, err := snapshots.Get(ctx, snapshot.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}), "waiting for VolumeSnapshot %s to be deleted", snapshot.Name)
	}
	ginkgo.DeferCleanup(deleteSnapshot)

	if denyWrite {
		var message string
		err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			current, err := snapshots.Get(ctx, snapshot.Name, metav1.GetOptions{})
			if err != nil || current.Status == nil {
				return false, err
			}
			if ptr.Deref(current.Status.ReadyToUse, false) {
				return false, fmt.Errorf("snapshot %s unexpectedly became ready", snapshot.Name)
			}
			if current.Status.Error != nil {
				message = ptr.Deref(current.Status.Error.Message, "")
			}
			return strings.Contains(message, "AuthorizationFailed") && strings.Contains(message, "Microsoft.Compute/snapshots/write"), nil
		})
		framework.ExpectNoError(err, "expected Azure to deny snapshot writes, last message: %q", message)
		// Check before cleanup so deletion cannot hide an unexpected Azure snapshot.
		actual, err := targetSnapshots.List(ctx, targetRG)
		framework.ExpectNoError(err)
		for _, candidate := range actual {
			gomega.Expect(strings.EqualFold(azureutils.GetSourceVolumeID(candidate), sourceID)).To(gomega.BeFalse(), "rejected request left an Azure snapshot")
		}
		deleteSnapshot(ctx)
	} else {
		snapshotClass.ReadyToUse(ctx, snapshot)
		content, snapshotID := boundAzureSnapshot(ctx, api, snapshot)
		sub, rg, name, err := azureutils.GetInfoFromURI(snapshotID)
		framework.ExpectNoError(err)
		gomega.Expect(strings.EqualFold(sub, targetSub.String()) && strings.EqualFold(rg, targetRG)).To(gomega.BeTrue(), "unexpected destination for snapshot %s", snapshotID)
		actual, err := targetSnapshots.Get(ctx, rg, name)
		framework.ExpectNoError(err)
		gomega.Expect(strings.EqualFold(ptr.Deref(actual.ID, ""), snapshotID)).To(gomega.BeTrue(), "ARM snapshot ID must match the CSI handle")
		gomega.Expect(ptr.Deref(sourceDisk.Location, "")).NotTo(gomega.BeEmpty())
		gomega.Expect(strings.EqualFold(ptr.Deref(actual.Location, ""), ptr.Deref(sourceDisk.Location, ""))).To(gomega.BeTrue(), "snapshot must stay in the source region")
		gomega.Expect(strings.EqualFold(azureutils.GetSourceVolumeID(actual), sourceID)).To(gomega.BeTrue(), "snapshot must reference the source disk")
		gomega.Expect(actual.Properties).NotTo(gomega.BeNil())
		gomega.Expect(actual.Properties.Incremental).To(gomega.Equal(ptr.To(false)), "Azure must report a full snapshot")

		deleteSnapshot(ctx)
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			_, err := targetSnapshots.Get(ctx, rg, name)
			var response *azcore.ResponseError
			if errors.As(err, &response) && response.StatusCode == http.StatusNotFound {
				return true, nil
			}
			return false, err
		}), "Delete must remove Azure snapshot %s", snapshotID)
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			_, err := api.VolumeSnapshotContents().Get(ctx, content.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}), "Delete must remove VolumeSnapshotContent %s", content.Name)
	}
	_, err = sourceDisks.Get(ctx, sourceRG, diskName)
	framework.ExpectNoError(err, "source disk %s must survive target snapshot operations", sourceID)
}
