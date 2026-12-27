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
	"strings"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v4/apis/volumesnapshot/v1"
	snapshotclientset "github.com/kubernetes-csi/external-snapshotter/client/v4/clientset/versioned"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	clientset "k8s.io/client-go/kubernetes"
	restclientset "k8s.io/client-go/rest"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

func VerifyIncrementalSnapshotGenerations(ctx context.Context, client clientset.Interface, restClient restclientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver) {
	volume := VolumeDetails{ClaimSize: "10Gi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": "StandardSSD_LRS"})
	ginkgo.DeferCleanup(cleanup)
	source := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass)
	source.Create(ctx)
	ginkgo.DeferCleanup(source.Cleanup)

	run := func(claim *TestPersistentVolumeClaim, cmd string, readOnly bool) {
		pod := baselinePod(ctx, client, ns, claim, cmd, readOnly, "")
		ginkgo.DeferCleanup(removeBaselinePod, pod)
		pod.WaitForSuccess(ctx)
		removeBaselinePod(ctx, pod)
	}
	run(source, `set -eu
printf 'version-1\n' > /mnt/changing
printf 'keep-me\n' > /mnt/stable
sync`, false)
	source.WaitForBound(ctx)
	sourceID := boundCSIDiskID(ctx, client, source.persistentVolumeClaim)
	sub, srcRG, srcName, err := azureutils.GetInfoFromURI(sourceID)
	framework.ExpectNoError(err)

	api := snapshotclientset.New(restClient).SnapshotV1()
	snapshotClass, _ := CreateVolumeSnapshotClass(restClient, ns, map[string]string{"resourceGroup": srcRG, "incremental": "true"}, csiDriver)
	snapshotClass.Create(ctx)
	ginkgo.DeferCleanup(api.VolumeSnapshotClasses().Delete, snapshotClass.volumeSnapshotClass.Name, metav1.DeleteOptions{})
	takeSnapshot := func() *snapshotv1.VolumeSnapshot {
		snapshot := snapshotClass.CreateSnapshot(ctx, source.persistentVolumeClaim)
		ginkgo.DeferCleanup(snapshotClass.DeleteSnapshot, snapshot)
		return snapshot
	}
	arm := baselineAzureClient()
	armSnapshots := arm.GetAzureSnapshotsClient()
	seen := sets.New[string]()
	checkSnapshot := func(snapshot *snapshotv1.VolumeSnapshot) {
		snapshotClass.ReadyToUse(ctx, snapshot)
		_, id := boundAzureSnapshot(ctx, api, snapshot)
		normalized := strings.ToLower(id)
		gomega.Expect(seen.Has(normalized)).To(gomega.BeFalse(), "each request must get a distinct Azure snapshot: %s", id)
		seen.Insert(normalized)
		rg, name := crossRegionResourceName(id, sub)
		expectCrossRegionMatch(rg, srcRG, "snapshot resource group")
		actual, err := armSnapshots.Get(ctx, rg, name)
		framework.ExpectNoError(err, "reading Azure snapshot %s", id)
		gomega.Expect(actual.Properties).NotTo(gomega.BeNil())
		gomega.Expect(actual.Properties.Incremental).To(gomega.Equal(ptr.To(true)), "Azure must report an incremental snapshot")
		expectCrossRegionMatch(azureutils.GetSourceVolumeID(actual), sourceID, "snapshot source disk")
	}

	ginkgo.By("taking the first recovery point before changing source data")
	first := takeSnapshot()
	checkSnapshot(first)
	run(source, `set -eu
printf 'version-2\n' | dd of=/mnt/changing conv=notrunc
sync
grep -qx version-2 /mnt/changing
grep -qx keep-me /mnt/stable`, false)

	ginkgo.By("submitting two snapshot requests for the updated source without waiting between requests")
	second, peer := takeSnapshot(), takeSnapshot()
	checkSnapshot(second)
	checkSnapshot(peer)

	ginkgo.By("deleting the source PVC and confirming the backing Azure disk is gone")
	disks, err := arm.GetAzureDisksClient()
	framework.ExpectNoError(err)
	source.Cleanup(ctx)
	framework.ExpectNoError(waitForAzureDiskDeletion(ctx, disks, srcRG, srcName), "waiting for deletion of %s", sourceID)

	for _, recovery := range []struct {
		snapshot *snapshotv1.VolumeSnapshot
		version  int
	}{{first, 1}, {second, 2}, {peer, 2}} {
		ginkgo.By(fmt.Sprintf("restoring %s and reading version %d and the unchanged data", recovery.snapshot.Name, recovery.version))
		claim := NewTestPersistentVolumeClaimWithDataSource(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass,
			&v1.TypedLocalObjectReference{APIGroup: ptr.To(snapshotv1.GroupName), Kind: VolumeSnapshotKind, Name: recovery.snapshot.Name})
		claim.Create(ctx)
		ginkgo.DeferCleanup(claim.Cleanup)
		run(claim, fmt.Sprintf(`set -eu
test "$(cat /mnt/changing)" = version-%d
test "$(cat /mnt/stable)" = keep-me`, recovery.version), true)
	}
}
