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
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

func VerifySnapshotReadiness(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, asyncEndpoint, waitEndpoint string, waitEnabled bool) {
	waiting := inventoryController(ctx, waitEndpoint, csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT)
	controller := waiting
	if !waitEnabled {
		controller = inventoryController(ctx, asyncEndpoint, csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT)
	}
	volume := VolumeDetails{ClaimSize: "32Gi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": "PremiumV2_LRS", "cachingMode": "None"})
	ginkgo.DeferCleanup(cleanup)
	source := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass)
	source.Create(ctx)
	ginkgo.DeferCleanup(source.Cleanup)
	writer := baselinePod(ctx, client, ns, source, "dd if=/dev/urandom of=/mnt/payload bs=1M count=512 && sync", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, writer)
	writer.WaitForSuccess(ctx)
	removeBaselinePod(ctx, writer)
	bound := source.WaitForBound(ctx)
	sourceID := boundCSIDiskID(ctx, client, &bound)
	sub, rg, diskName, err := azureutils.GetInfoFromURI(sourceID)
	framework.ExpectNoError(err)
	arm := baselineAzureClient()
	snapshots := arm.GetAzureSnapshotsClient()
	name := ns.Name + "-readiness"
	handle := func(name string) string {
		return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Compute/snapshots/%s", sub, rg, name)
	}
	req := &csi.CreateSnapshotRequest{Name: name, SourceVolumeId: sourceID, Parameters: map[string]string{"incremental": "true", "resourceGroup": rg}}
	deleteSnapshot := func(ctx context.Context, name string) {
		_, err := controller.DeleteSnapshot(ctx, &csi.DeleteSnapshotRequest{SnapshotId: handle(name)})
		framework.ExpectNoError(err)
		_, err = snapshots.Get(ctx, rg, name)
		gomega.Expect(snapshotARMNotFound(err)).To(gomega.BeTrue(), "expected Azure snapshot deletion, got %v", err)
	}
	ginkgo.DeferCleanup(deleteSnapshot, name)
	copyPercent := func(ctx context.Context, name string) (float32, error) {
		snapshot, err := snapshots.Get(ctx, rg, name)
		if err != nil {
			return 0, err
		}
		if snapshot.Properties == nil {
			return 0, fmt.Errorf("snapshot %s has no Azure properties", name)
		}
		return ptr.Deref(snapshot.Properties.CompletionPercent, 100), nil
	}
	check := func(response *csi.CreateSnapshotResponse, name string) {
		snapshot := response.GetSnapshot()
		gomega.Expect(strings.EqualFold(snapshot.GetSnapshotId(), handle(name))).To(gomega.BeTrue(), "unexpected snapshot handle %s", snapshot.GetSnapshotId())
		gomega.Expect(strings.EqualFold(snapshot.GetSourceVolumeId(), sourceID)).To(gomega.BeTrue(), "unexpected source disk %s", snapshot.GetSourceVolumeId())
	}

	if waitEnabled {
		ginkgo.By("observing an in-progress Azure copy while the waiting CSI call is still open")
		type result struct {
			response *csi.CreateSnapshotResponse
			err      error
		}
		callCtx, cancel := context.WithTimeout(ctx, 11*time.Minute)
		defer cancel()
		done := make(chan result, 1)
		go func() {
			response, err := controller.CreateSnapshot(callCtx, req)
			done <- result{response, err}
		}()
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 2*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
			percent, err := copyPercent(ctx, name)
			if err != nil && !snapshotARMNotFound(err) {
				return false, err
			}
			select {
			case finished := <-done:
				return false, fmt.Errorf("CreateSnapshot returned before the test observed an in-progress copy: %v (%v)", finished.response, finished.err)
			default:
				return err == nil && percent < 100, nil
			}
		}))
		select {
		case finished := <-done:
			framework.ExpectNoError(finished.err)
			check(finished.response, name)
			gomega.Expect(finished.response.GetSnapshot().GetReadyToUse()).To(gomega.BeTrue())
		case <-callCtx.Done():
			framework.Failf("waiting CreateSnapshot did not finish: %v", callCtx.Err())
		}
		percent, err := copyPercent(ctx, name)
		framework.ExpectNoError(err)
		gomega.Expect(percent).To(gomega.BeNumerically(">=", 100))
		return
	}

	ginkgo.By("verifying that asynchronous creation returns a usable handle before the copy finishes")
	response, err := controller.CreateSnapshot(ctx, req)
	framework.ExpectNoError(err)
	check(response, name)
	gomega.Expect(response.GetSnapshot().GetReadyToUse()).To(gomega.BeFalse())
	percent, err := copyPercent(ctx, name)
	framework.ExpectNoError(err)
	gomega.Expect(percent).To(gomega.BeNumerically("<", 100))

	ginkgo.By("timing out a waiting retry of the same pending snapshot at the client deadline")
	shortCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_, err = waiting.CreateSnapshot(shortCtx, req)
	cancel()
	gomega.Expect(status.Code(err)).To(gomega.Equal(codes.DeadlineExceeded))

	ginkgo.By("retrying without creating a new snapshot until the original handle is ready")
	framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 10*time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
		response, err := controller.CreateSnapshot(ctx, req)
		if err != nil {
			return false, err
		}
		check(response, name)
		return response.GetSnapshot().GetReadyToUse(), nil
	}), "waiting for the original snapshot handle to become ready")

	ginkgo.By("deleting the source PVC during another copy and checking that CSI does not falsely report readiness")
	raceName := name + "-source-delete"
	ginkgo.DeferCleanup(deleteSnapshot, raceName)
	race := &csi.CreateSnapshotRequest{Name: raceName, SourceVolumeId: sourceID, Parameters: req.Parameters}
	response, err = controller.CreateSnapshot(ctx, race)
	framework.ExpectNoError(err)
	check(response, raceName)
	gomega.Expect(response.GetSnapshot().GetReadyToUse()).To(gomega.BeFalse())
	source.Cleanup(ctx)
	disks, err := arm.GetAzureDisksClient()
	framework.ExpectNoError(err)
	framework.ExpectNoError(waitForAzureDiskDeletion(ctx, disks, rg, diskName))
	before, err := copyPercent(ctx, raceName)
	framework.ExpectNoError(err)
	response, err = controller.CreateSnapshot(ctx, race)
	framework.ExpectNoError(err)
	check(response, raceName)
	after, err := copyPercent(ctx, raceName)
	framework.ExpectNoError(err)
	if before >= 100 {
		gomega.Expect(response.GetSnapshot().GetReadyToUse()).To(gomega.BeTrue())
	}
	if after < 100 {
		gomega.Expect(response.GetSnapshot().GetReadyToUse()).To(gomega.BeFalse())
	}
}
