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

	"github.com/container-storage-interface/spec/lib/go/csi"
	snapshotclient "github.com/kubernetes-csi/external-snapshotter/client/v4/clientset/versioned"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

func inventoryController(ctx context.Context, endpoint string, required ...csi.ControllerServiceCapability_RPC_Type) csi.ControllerClient {
	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(conn.Close)
	controller := csi.NewControllerClient(conn)
	response, err := controller.ControllerGetCapabilities(ctx, &csi.ControllerGetCapabilitiesRequest{})
	framework.ExpectNoError(err)
	capabilities := sets.New[csi.ControllerServiceCapability_RPC_Type]()
	for _, capability := range response.GetCapabilities() {
		capabilities.Insert(capability.GetRpc().GetType())
	}
	for _, capability := range required {
		gomega.Expect(capabilities.Has(capability)).To(gomega.BeTrue(), "controller must advertise %s", capability)
	}
	return controller
}

func inventoryClaim(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, resourceGroup string) (*TestPersistentVolumeClaim, string) {
	volume := VolumeDetails{ClaimSize: "4Gi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingImmediate)}
	parameters := map[string]string{"skuName": "StandardSSD_LRS"}
	if resourceGroup != "" {
		parameters["resourceGroup"] = resourceGroup
	}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, parameters)
	ginkgo.DeferCleanup(cleanup)
	claim := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass)
	claim.Create(ctx)
	ginkgo.DeferCleanup(claim.Cleanup)
	bound := claim.WaitForBound(ctx)
	return claim, boundCSIDiskID(ctx, client, &bound)
}

func walkInventory(ctx context.Context, page func(context.Context, string) (string, error)) error {
	tokens := sets.New[string]()
	token := ""
	for {
		next, err := page(ctx, token)
		if err != nil || next == "" {
			return err
		}
		gomega.Expect(tokens.Has(next)).To(gomega.BeFalse(), "inventory repeated a continuation token")
		tokens.Insert(next)
		token = next
	}
}

func VerifyVolumeInventory(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, endpoint, alternateRG string) {
	controller := inventoryController(ctx, endpoint, csi.ControllerServiceCapability_RPC_LIST_VOLUMES, csi.ControllerServiceCapability_RPC_LIST_VOLUMES_PUBLISHED_NODES)
	attached, attachedID := inventoryClaim(ctx, client, ns, csiDriver, "")
	disappearing, disappearingID := inventoryClaim(ctx, client, ns, csiDriver, alternateRG)
	attachedID, disappearingID = strings.ToLower(attachedID), strings.ToLower(disappearingID)
	pod := baselinePod(ctx, client, ns, attached, "sleep 3600", false, "")
	ginkgo.DeferCleanup(removeBaselinePod, pod)
	pod.WaitForRunning(ctx)
	running, err := client.CoreV1().Pods(ns.Name).Get(ctx, pod.pod.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)

	list := func(limit int32) map[string][]string {
		volumes := map[string][]string{}
		framework.ExpectNoError(walkInventory(ctx, func(ctx context.Context, token string) (string, error) {
			response, err := controller.ListVolumes(ctx, &csi.ListVolumesRequest{MaxEntries: limit, StartingToken: token})
			if err != nil {
				return "", err
			}
			if limit > 0 {
				gomega.Expect(len(response.GetEntries())).To(gomega.BeNumerically("<=", limit))
			}
			for _, entry := range response.GetEntries() {
				id := strings.ToLower(entry.GetVolume().GetVolumeId())
				gomega.Expect(id).NotTo(gomega.BeEmpty())
				gomega.Expect(volumes).NotTo(gomega.HaveKey(id), "duplicate volume on a stable inventory")
				volumes[id] = entry.GetStatus().GetPublishedNodeIds()
			}
			return response.GetNextToken(), nil
		}))
		return volumes
	}

	ginkgo.By("listing each disk exactly once and checking its published nodes")
	volumes := list(1)
	gomega.Expect(volumes).To(gomega.HaveKeyWithValue(attachedID, gomega.Equal([]string{running.Spec.NodeName})))
	gomega.Expect(volumes).To(gomega.HaveKeyWithValue(disappearingID, gomega.BeEmpty()))
	gomega.Expect(volumes).To(gomega.Equal(list(0)))
	_, err = controller.ListVolumes(ctx, &csi.ListVolumesRequest{StartingToken: "invalid"})
	gomega.Expect(status.Code(err)).To(gomega.Equal(codes.Aborted))

	ginkgo.By("continuing a listing after one of its disks is deleted")
	first, err := controller.ListVolumes(ctx, &csi.ListVolumesRequest{MaxEntries: 1})
	framework.ExpectNoError(err)
	gomega.Expect(first.GetNextToken()).NotTo(gomega.BeEmpty())
	disappearing.Cleanup(ctx)
	_, err = controller.ListVolumes(ctx, &csi.ListVolumesRequest{MaxEntries: 1, StartingToken: first.GetNextToken()})
	gomega.Expect([]codes.Code{codes.OK, codes.Aborted, codes.FailedPrecondition}).To(gomega.ContainElement(status.Code(err)))
	volumes = list(1)
	gomega.Expect(volumes).NotTo(gomega.HaveKey(disappearingID))
	gomega.Expect(volumes).To(gomega.HaveKey(attachedID))

	ginkgo.By("waiting for the surviving disk's published-node status to clear after detach")
	removeBaselinePod(ctx, pod)
	framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		response, err := controller.ListVolumes(ctx, &csi.ListVolumesRequest{})
		if err != nil {
			return false, err
		}
		for _, entry := range response.GetEntries() {
			if strings.EqualFold(entry.GetVolume().GetVolumeId(), attachedID) {
				return len(entry.GetStatus().GetPublishedNodeIds()) == 0, nil
			}
		}
		return false, nil
	}))
}

func VerifySnapshotInventory(ctx context.Context, client clientset.Interface, rest restclient.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, endpoint, alternateRG string) {
	controller := inventoryController(ctx, endpoint, csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS)
	source, sourceID := inventoryClaim(ctx, client, ns, csiDriver, "")
	otherSource, otherID := inventoryClaim(ctx, client, ns, csiDriver, "")
	_, defaultRG, _, err := azureutils.GetInfoFromURI(sourceID)
	framework.ExpectNoError(err)
	api := snapshotclient.New(rest).SnapshotV1()
	take := func(claim *TestPersistentVolumeClaim, rg string) (string, func(context.Context)) {
		class, _ := CreateVolumeSnapshotClass(rest, ns, map[string]string{"incremental": "true", "resourceGroup": rg}, csiDriver)
		class.Create(ctx)
		ginkgo.DeferCleanup(api.VolumeSnapshotClasses().Delete, class.volumeSnapshotClass.Name, metav1.DeleteOptions{})
		snapshot := class.CreateSnapshot(ctx, claim.persistentVolumeClaim)
		var contentName string
		deleteSnapshot := func(ctx context.Context) {
			err := api.VolumeSnapshots(ns.Name).Delete(ctx, snapshot.Name, metav1.DeleteOptions{})
			if !apierrors.IsNotFound(err) {
				framework.ExpectNoError(err)
			}
			if contentName != "" {
				framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 3*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
					_, err := api.VolumeSnapshotContents().Get(ctx, contentName, metav1.GetOptions{})
					if apierrors.IsNotFound(err) {
						return true, nil
					}
					return false, err
				}))
			}
		}
		ginkgo.DeferCleanup(deleteSnapshot)
		class.ReadyToUse(ctx, snapshot)
		content, id := boundAzureSnapshot(ctx, api, snapshot)
		contentName = content.Name
		return strings.ToLower(id), deleteSnapshot
	}
	firstID, _ := take(source, defaultRG)
	secondID, deleteSecond := take(source, defaultRG)
	otherSnapshotID, _ := take(otherSource, defaultRG)

	list := func(sourceFilter string, limit int32) sets.Set[string] {
		ids := sets.New[string]()
		framework.ExpectNoError(walkInventory(ctx, func(ctx context.Context, token string) (string, error) {
			response, err := controller.ListSnapshots(ctx, &csi.ListSnapshotsRequest{SourceVolumeId: sourceFilter, MaxEntries: limit, StartingToken: token})
			if err != nil {
				return "", err
			}
			if limit > 0 {
				gomega.Expect(len(response.GetEntries())).To(gomega.BeNumerically("<=", limit))
			}
			for _, entry := range response.GetEntries() {
				snapshot := entry.GetSnapshot()
				id := strings.ToLower(snapshot.GetSnapshotId())
				gomega.Expect(id).NotTo(gomega.BeEmpty())
				gomega.Expect(ids.Has(id)).To(gomega.BeFalse(), "duplicate snapshot on a stable inventory: %s", id)
				ids.Insert(id)
				if sourceFilter != "" {
					gomega.Expect(strings.ToLower(snapshot.GetSourceVolumeId())).To(gomega.Equal(strings.ToLower(sourceFilter)))
				}
			}
			return response.GetNextToken(), nil
		}))
		return ids
	}
	exact := func(id, diskID string) string {
		response, err := controller.ListSnapshots(ctx, &csi.ListSnapshotsRequest{SnapshotId: id})
		framework.ExpectNoError(err)
		gomega.Expect(response.GetNextToken()).To(gomega.BeEmpty())
		gomega.Expect(response.GetEntries()).To(gomega.HaveLen(1))
		snapshot := response.GetEntries()[0].GetSnapshot()
		gomega.Expect(strings.ToLower(snapshot.GetSnapshotId())).To(gomega.Equal(id))
		gomega.Expect(strings.EqualFold(snapshot.GetSourceVolumeId(), diskID)).To(gomega.BeTrue())
		gomega.Expect(snapshot.GetReadyToUse()).To(gomega.BeTrue())
		return snapshot.GetSourceVolumeId()
	}
	ginkgo.By("verifying paginated listings, source filters, and exact snapshot lookups")
	// Source-only filtering uses the exact spelling Azure reports.
	sourceFilter := exact(firstID, sourceID)
	otherFilter := exact(otherSnapshotID, otherID)
	gomega.Expect(list(sourceFilter, 1)).To(gomega.Equal(sets.New(firstID, secondID)))
	gomega.Expect(list(otherFilter, 1)).To(gomega.Equal(sets.New(otherSnapshotID)))
	all := list("", 1)
	gomega.Expect(all.HasAll(firstID, secondID, otherSnapshotID)).To(gomega.BeTrue())
	gomega.Expect(all).To(gomega.Equal(list("", 0)))
	if alternateRG != "" {
		ginkgo.By("finding an alternate-resource-group snapshot by full ID but not in the default listing")
		alternateID, _ := take(source, alternateRG)
		exact(alternateID, sourceID)
		gomega.Expect(list("", 1).Has(alternateID)).To(gomega.BeFalse())
	}

	ginkgo.By("deleting a snapshot between pages and verifying its eventual omission")
	request := &csi.ListSnapshotsRequest{SourceVolumeId: sourceFilter, MaxEntries: 1}
	page, err := controller.ListSnapshots(ctx, request)
	framework.ExpectNoError(err)
	gomega.Expect(page.GetNextToken()).NotTo(gomega.BeEmpty())
	deleteSecond(ctx)
	request.StartingToken = page.GetNextToken()
	_, err = controller.ListSnapshots(ctx, request)
	gomega.Expect([]codes.Code{codes.OK, codes.Aborted}).To(gomega.ContainElement(status.Code(err)))
	gomega.Expect(list(sourceFilter, 1)).To(gomega.Equal(sets.New(firstID)))
}
