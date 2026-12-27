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
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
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
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

func VerifyInstantAccessSnapshot(ctx context.Context, client clientset.Interface, restClient restclientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, sku string, minutes int, expectedError string, expiry bool) {
	volume := VolumeDetails{ClaimSize: "32Gi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": sku})
	ginkgo.DeferCleanup(cleanup)
	source := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass)
	source.Create(ctx)
	ginkgo.DeferCleanup(source.Cleanup)

	// Incompressible data keeps the background copy observable; the checksum also checks data beyond the first blocks.
	command := "set -eu; dd if=/dev/urandom of=/mnt/payload bs=1M count=8192; cd /mnt; sha256sum payload > checksum; sync"
	if expectedError != "" || expiry {
		command = "echo instant-access > /mnt/payload && sync"
	}
	writer := baselinePod(ctx, client, ns, source, command, false, "")
	ginkgo.DeferCleanup(removeBaselinePod, writer)
	writer.WaitForSuccess(ctx)
	removeBaselinePod(ctx, writer)
	source.WaitForBound(ctx)
	sourceID := boundCSIDiskID(ctx, client, source.persistentVolumeClaim)
	_, sourceRG, _, err := azureutils.GetInfoFromURI(sourceID)
	framework.ExpectNoError(err)

	api := snapshotclientset.New(restClient).SnapshotV1()
	snapshotClass, _ := CreateVolumeSnapshotClass(restClient, ns, map[string]string{
		"resourceGroup": sourceRG, "incremental": "true", "instantAccessDurationMinutes": strconv.Itoa(minutes),
	}, csiDriver)
	snapshotClass.Create(ctx)
	ginkgo.DeferCleanup(api.VolumeSnapshotClasses().Delete, snapshotClass.volumeSnapshotClass.Name, metav1.DeleteOptions{})
	snapshot := snapshotClass.CreateSnapshot(ctx, source.persistentVolumeClaim)
	ginkgo.DeferCleanup(snapshotClass.DeleteSnapshot, snapshot)
	var message string
	err = wait.PollUntilContextTimeout(ctx, 2*time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
		current, err := api.VolumeSnapshots(ns.Name).Get(ctx, snapshot.Name, metav1.GetOptions{})
		if err != nil || current.Status == nil {
			return false, err
		}
		if current.Status.Error != nil {
			message = ptr.Deref(current.Status.Error.Message, "")
		}
		if ptr.Deref(current.Status.ReadyToUse, false) {
			if expectedError != "" {
				return false, fmt.Errorf("snapshot became ready despite invalid instant-access configuration")
			}
			return true, nil
		}
		return expectedError != "" && strings.Contains(strings.ToLower(message), strings.ToLower(expectedError)), nil
	})
	framework.ExpectNoError(err, "waiting for snapshot %s (expected error %q, last message %q)", snapshot.Name, expectedError, message)
	if expectedError != "" {
		return
	}

	_, snapshotID := boundAzureSnapshot(ctx, api, snapshot)
	_, rg, name, err := azureutils.GetInfoFromURI(snapshotID)
	framework.ExpectNoError(err)
	arm := baselineAzureClient()
	snapshots := arm.GetAzureSnapshotsClient()
	actual, err := snapshots.Get(ctx, rg, name)
	framework.ExpectNoError(err)
	props := actual.Properties
	gomega.Expect(props).NotTo(gomega.BeNil())
	gomega.Expect(props.CreationData).NotTo(gomega.BeNil())
	gomega.Expect(props.CreationData.InstantAccessDurationMinutes).To(gomega.Equal(ptr.To(int64(minutes))))
	gomega.Expect(props.Incremental).To(gomega.Equal(ptr.To(true)))
	gomega.Expect(strings.EqualFold(azureutils.GetSourceVolumeID(actual), sourceID)).To(gomega.BeTrue(), "snapshot must reference the source disk")
	if expiry {
		gomega.Expect(ptr.Deref(props.SnapshotAccessState, "")).To(gomega.Or(
			gomega.Equal(armcompute.SnapshotAccessStateInstantAccess), gomega.Equal(armcompute.SnapshotAccessStateAvailableWithInstantAccess)))
		gomega.Expect(props.TimeCreated).NotTo(gomega.BeNil())
		deadline := props.TimeCreated.Add(time.Duration(minutes) * time.Minute)
		ginkgo.By("waiting for Azure to leave the instant-access state without deleting the snapshot")
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 15*time.Second, time.Until(deadline.Add(5*time.Minute)), true, func(ctx context.Context) (bool, error) {
			current, err := snapshots.Get(ctx, rg, name)
			if err != nil {
				return false, err
			}
			if current.Properties == nil {
				return false, fmt.Errorf("snapshot %s has no Azure properties", snapshotID)
			}
			state := ptr.Deref(current.Properties.SnapshotAccessState, "")
			if state == armcompute.SnapshotAccessStateAvailable || state == armcompute.SnapshotAccessStatePending {
				if time.Now().Before(deadline) {
					return false, fmt.Errorf("snapshot %s left instant access before %s: %s", snapshotID, deadline, state)
				}
				return true, nil
			}
			return false, nil
		}), "waiting for instant access to expire for %s", snapshotID)
		return
	}

	gomega.Expect(props.SnapshotAccessState).To(gomega.Equal(ptr.To(armcompute.SnapshotAccessStateInstantAccess)), "Kubernetes must report ready before the snapshot copy completes")
	gomega.Expect(props.CompletionPercent).NotTo(gomega.BeNil())
	gomega.Expect(*props.CompletionPercent).To(gomega.BeNumerically("<", 100))
	ginkgo.By(fmt.Sprintf("starting a restore while the Azure snapshot copy is %.1f%% complete", *props.CompletionPercent))
	restore := NewTestPersistentVolumeClaimWithDataSource(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass,
		&v1.TypedLocalObjectReference{APIGroup: ptr.To(snapshotv1.GroupName), Kind: VolumeSnapshotKind, Name: snapshot.Name})
	restore.Create(ctx)
	ginkgo.DeferCleanup(restore.Cleanup)
	reader := baselinePod(ctx, client, ns, restore, "cd /mnt && sha256sum -c checksum", true, "")
	ginkgo.DeferCleanup(removeBaselinePod, reader)
	restore.WaitForBound(ctx)
	actual, err = snapshots.Get(ctx, rg, name)
	framework.ExpectNoError(err)
	gomega.Expect(actual.Properties).NotTo(gomega.BeNil())
	gomega.Expect(actual.Properties.SnapshotAccessState).To(gomega.Equal(ptr.To(armcompute.SnapshotAccessStateInstantAccess)), "the restore PVC must bind while the snapshot still needs instant access")
	reader.WaitForSuccess(ctx)
}
