/*
Copyright 2020 The Kubernetes Authors.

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
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"strings"
	"time"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
	"sigs.k8s.io/azuredisk-csi-driver/test/utils/azure"
	"sigs.k8s.io/azuredisk-csi-driver/test/utils/credentials"

	snapshotclientset "github.com/kubernetes-csi/external-snapshotter/client/v4/clientset/versioned"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"

	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	clientset "k8s.io/client-go/kubernetes"
	restclientset "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	"k8s.io/utils/ptr"
)

// DynamicallyProvisionedVolumeSnapshotCrossRegionTest will provision required StorageClass(es),VolumeSnapshotClass(es), PVC(s) and Pod(s)
// Waiting for the PV provisioner to create a new PV
// Testing if the Pod(s) can write and read to mounted volumes
// Create a snapshot, validate the data is still on the disk, and then write and read to it again
// And finally delete the snapshot
// This test only supports a single volume
type DynamicallyProvisionedVolumeSnapshotCrossRegionTest struct {
	CSIDriver                      driver.PVTestDriver
	Pod                            PodDetails
	PodWithSnapshot                PodDetails
	StorageClassParameters         map[string]string
	SnapshotStorageClassParameters map[string]string
}

func (t *DynamicallyProvisionedVolumeSnapshotCrossRegionTest) Run(ctx context.Context, client clientset.Interface, restclient restclientset.Interface, namespace *v1.Namespace, verifyDestination bool) {
	target := strings.ToLower(strings.TrimSpace(os.Getenv("AZURE_DISK_E2E_DESTINATION_REGION")))
	if target == "" {
		target = t.SnapshotStorageClassParameters["location"]
	}
	gomega.Expect(target).NotTo(gomega.BeEmpty(), "destination region")
	var destination clientset.Interface
	if verifyDestination {
		path := os.Getenv("AZURE_DISK_E2E_DESTINATION_KUBECONFIG")
		if path == "" {
			ginkgo.Skip("set AZURE_DISK_E2E_DESTINATION_KUBECONFIG to run the checksum check on a cluster in the destination region")
		}
		config, err := clientcmd.BuildConfigFromFlags("", path)
		framework.ExpectNoError(err, "loading destination kubeconfig")
		destination, err = clientset.NewForConfig(config)
		framework.ExpectNoError(err, "creating destination Kubernetes client")
		nodes, err := destination.CoreV1().Nodes().List(ctx, metav1.ListOptions{
			LabelSelector: "kubernetes.io/os=linux,topology.kubernetes.io/region=" + target,
		})
		framework.ExpectNoError(err, "finding destination Linux nodes in %s", target)
		gomega.Expect(nodes.Items).NotTo(gomega.BeEmpty(), "destination kubeconfig must point to a cluster with Linux nodes in %s", target)
	}

	volume := t.Pod.Volumes[0]
	mountPath := volume.VolumeMount.MountPathGenerate + "1"
	marker := string(uuid.NewUUID())
	markerPath := mountPath + "/cross-region-marker"
	sourceCmd := fmt.Sprintf("%s && printf '%%s' '%s' > %q && sync", t.Pod.Cmd, marker, markerPath)
	tpod := NewTestPod(client, namespace, sourceCmd, t.Pod.IsWindows, t.Pod.WinServerVer)
	tpvc, pvcCleanup := volume.SetupDynamicPersistentVolumeClaim(ctx, client, namespace, t.CSIDriver, t.StorageClassParameters)
	for i := range pvcCleanup {
		defer pvcCleanup[i](ctx)
	}
	tpod.SetupVolume(tpvc.persistentVolumeClaim, volume.VolumeMount.NameGenerate+"1", mountPath, volume.VolumeMount.ReadOnly)
	ginkgo.By("deploying the pod")
	tpod.Create(ctx)
	defer tpod.Cleanup(ctx)
	ginkgo.By("checking that the pod's command exits with no error")
	tpod.WaitForSuccess(ctx)

	ginkgo.By("Checking Prow test resource group")
	creds, err := credentials.CreateAzureCredentialFile()
	framework.ExpectNoError(err, fmt.Sprintf("Error getting creds for AzurePublicCloud %v", err))
	defer func() {
		err := credentials.DeleteAzureCredentialFile()
		framework.ExpectNoError(err)
	}()

	ginkgo.By("Prow test resource group: " + creds.ResourceGroup)

	azureClient, err := azure.GetAzureClient(creds.Cloud, creds.SubscriptionID, creds.AADClientID, creds.TenantID, creds.AADClientSecret, creds.AADFederatedTokenFile)
	framework.ExpectNoError(err)
	disks, err := azureClient.GetAzureDisksClient()
	framework.ExpectNoError(err)
	sourceClaim := tpvc.WaitForBound(ctx)
	sourceID := boundCSIDiskID(ctx, client, &sourceClaim)
	sourceRG, sourceName := crossRegionResourceName(sourceID, creds.SubscriptionID)
	sourceDisk, err := disks.Get(ctx, sourceRG, sourceName)
	framework.ExpectNoError(err, "reading source disk %s", sourceID)
	sourceRegion := ptr.Deref(sourceDisk.Location, "")
	gomega.Expect(sourceRegion).NotTo(gomega.BeEmpty())
	gomega.Expect(strings.EqualFold(sourceRegion, target)).To(gomega.BeFalse(), "source disk is already in destination region %s", target)

	fixtureRG := strings.TrimSpace(os.Getenv("AZURE_DISK_E2E_CROSS_REGION_RESOURCE_GROUP"))
	externalRG := fixtureRG
	if externalRG == "" {
		//create external resource group
		externalRG = credentials.ResourceGroupPrefix + string(uuid.NewUUID())
		ginkgo.By("Creating external resource group: " + externalRG)
		_, err = azureClient.EnsureResourceGroup(ctx, externalRG, creds.Location, nil)
		framework.ExpectNoError(err)
		defer func() {
			// Only delete resource group the test created
			framework.Logf("Deleting resource group %s", externalRG)
			framework.ExpectNoError(azureClient.DeleteResourceGroup(ctx, externalRG))
		}()
	}

	ginkgo.By("creating volume snapshot class with external rg " + externalRG)
	snapshotParameters := map[string]string{}
	maps.Copy(snapshotParameters, t.SnapshotStorageClassParameters)
	snapshotParameters["resourceGroup"] = externalRG
	snapshotParameters["location"] = target
	tvsc, cleanup := CreateVolumeSnapshotClass(restclient, namespace, snapshotParameters, t.CSIDriver)
	tvsc.Create(ctx)
	defer cleanup()

	ginkgo.By("taking snapshots")
	snapshot := tvsc.CreateSnapshot(ctx, tpvc.persistentVolumeClaim)

	defer tvsc.DeleteSnapshot(ctx, snapshot)
	tvsc.ReadyToUse(ctx, snapshot)
	ginkgo.By("checking the snapshot copy and its source disk in Azure")
	snapshots := snapshotclientset.New(restclient).SnapshotV1()
	ready, err := snapshots.VolumeSnapshots(namespace.Name).Get(ctx, snapshot.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(ready.Status).NotTo(gomega.BeNil())
	contentName := ptr.Deref(ready.Status.BoundVolumeSnapshotContentName, "")
	gomega.Expect(contentName).NotTo(gomega.BeEmpty())
	content, err := snapshots.VolumeSnapshotContents().Get(ctx, contentName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(content.Status).NotTo(gomega.BeNil())
	snapshotID := ptr.Deref(content.Status.SnapshotHandle, "")
	snapshotRG, snapshotName := crossRegionResourceName(snapshotID, creds.SubscriptionID)
	expectCrossRegionMatch(snapshotRG, externalRG, "copied snapshot resource group")
	armSnapshots := azureClient.GetAzureSnapshotsClient()
	copied, err := armSnapshots.Get(ctx, snapshotRG, snapshotName)
	framework.ExpectNoError(err, "reading copied snapshot %s", snapshotID)
	expectCrossRegionMatch(ptr.Deref(copied.Location, ""), target, "copied snapshot region")
	// The driver deletes the intermediate snapshot once the copy is ready.
	expectCrossRegionMatch(ptr.Deref(copied.Tags["source_volume_id"], ""), sourceID, "copied snapshot's original disk")
	localID := azureutils.GetSourceVolumeID(copied)
	_, err = azureutils.GetSnapshotNameFromURI(localID)
	framework.ExpectNoError(err, "checking that the copied snapshot came from a snapshot")
	gomega.Expect(strings.EqualFold(localID, snapshotID)).To(gomega.BeFalse(), "copied snapshot references itself")

	snapshotVolume := volume
	snapshotVolume.DataSource = &DataSource{
		Kind: VolumeSnapshotKind,
		Name: snapshot.Name,
	}
	ginkgo.By("restoring a disk in the destination region without a source-cluster consumer")
	restoredStorageClassParameters := map[string]string{}
	maps.Copy(restoredStorageClassParameters, t.StorageClassParameters)
	restoredStorageClassParameters["location"] = target
	if fixtureRG != "" {
		restoredStorageClassParameters["resourceGroup"] = fixtureRG
	}
	const destinationReadSKU = "StandardSSD_ZRS"
	if verifyDestination {
		// The reader is scheduled by region, so the restored disk must support cross-zone attach.
		restoredStorageClassParameters["skuName"] = destinationReadSKU
	}
	volumeBindingMode := storagev1.VolumeBindingImmediate
	snapshotVolume.VolumeBindingMode = &volumeBindingMode
	snapshotVolume.AllowedTopologyValues = nil
	trpvc, rpvcCleanup := snapshotVolume.SetupDynamicPersistentVolumeClaim(ctx, client, namespace, t.CSIDriver, restoredStorageClassParameters)
	for i := range rpvcCleanup {
		defer rpvcCleanup[i](ctx)
	}

	restoredID := boundCSIDiskID(ctx, client, trpvc.persistentVolumeClaim)
	restoredRG, restoredName := crossRegionResourceName(restoredID, creds.SubscriptionID)
	restored, err := disks.Get(ctx, restoredRG, restoredName)
	framework.ExpectNoError(err, "reading restored disk %s", restoredID)
	expectCrossRegionMatch(ptr.Deref(restored.Location, ""), target, "restored disk region")
	gomega.Expect(restored.Properties).NotTo(gomega.BeNil())
	gomega.Expect(restored.Properties.CreationData).NotTo(gomega.BeNil())
	expectCrossRegionMatch(ptr.Deref(restored.Properties.CreationData.SourceResourceID, ""), snapshotID, "restored disk source")

	if !verifyDestination {
		return
	}
	gomega.Expect(restored.SKU).NotTo(gomega.BeNil(), "restored disk %s has no SKU", restoredID)
	expectCrossRegionMatch(string(ptr.Deref(restored.SKU.Name, "")), destinationReadSKU, "restored disk SKU for cross-zone attachment")
	t.verifyDestinationRead(ctx, destination, volume, restoredID, target, markerPath, fmt.Sprintf("%x", sha256.Sum256([]byte(marker))))
}

func boundCSIDiskID(ctx context.Context, client clientset.Interface, claim *v1.PersistentVolumeClaim) string {
	pv, err := client.CoreV1().PersistentVolumes().Get(ctx, claim.Spec.VolumeName, metav1.GetOptions{})
	framework.ExpectNoError(err, "getting bound PV for PVC %s", claim.Name)
	gomega.Expect(pv.Spec.CSI).NotTo(gomega.BeNil())
	return pv.Spec.CSI.VolumeHandle
}

func crossRegionResourceName(id, subscription string) (string, string) {
	sub, group, name, err := azureutils.GetInfoFromURI(id)
	framework.ExpectNoError(err, "parsing Azure resource ID %q", id)
	expectCrossRegionMatch(sub, subscription, "subscription for "+id)
	return group, name
}

func expectCrossRegionMatch(actual, expected, field string) {
	gomega.Expect(strings.EqualFold(actual, expected)).To(gomega.BeTrue(), "%s: got %q, want %q", field, actual, expected)
}

func (t *DynamicallyProvisionedVolumeSnapshotCrossRegionTest) verifyDestinationRead(ctx context.Context, client clientset.Interface, volume VolumeDetails, diskID, region, markerPath, checksum string) {
	ginkgo.By("mounting the same restored disk and verifying its checksum in " + region)
	ns, err := client.CoreV1().Namespaces().Create(ctx, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "azuredisk-restore-"}}, metav1.CreateOptions{})
	framework.ExpectNoError(err, "creating destination namespace")
	defer func() {
		framework.ExpectNoError(client.CoreV1().Namespaces().Delete(ctx, ns.Name, metav1.DeleteOptions{}))
	}()

	pv, claim := destinationRestoreVolumes(t.CSIDriver, volume, diskID, ns.Name)
	pv, err = client.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
	framework.ExpectNoError(err, "importing restored disk into destination")
	defer func() {
		framework.ExpectNoError(client.CoreV1().PersistentVolumes().Delete(ctx, pv.Name, metav1.DeleteOptions{}))
	}()
	claim, err = client.CoreV1().PersistentVolumeClaims(ns.Name).Create(ctx, claim, metav1.CreateOptions{})
	framework.ExpectNoError(err, "binding destination claim to imported disk")
	defer func() {
		framework.ExpectNoError(client.CoreV1().PersistentVolumeClaims(ns.Name).Delete(ctx, claim.Name, metav1.DeleteOptions{}))
	}()

	reader := t.PodWithSnapshot
	command := fmt.Sprintf("printf '%%s  %%s\\n' '%s' %q | sha256sum -c - && %s", checksum, markerPath, reader.Cmd)
	pod := NewTestPod(client, ns, command, reader.IsWindows, reader.WinServerVer)
	pod.pod.Spec.NodeSelector[v1.LabelTopologyRegion] = region
	pod.SetupVolume(claim, volume.VolumeMount.NameGenerate+"1", volume.VolumeMount.MountPathGenerate+"1", true)
	pod.Create(ctx)
	defer func() {
		pod.Cleanup(ctx)
		framework.ExpectNoError(e2epod.WaitForPodNotFoundInNamespace(ctx, client, pod.pod.Name, ns.Name, 5*time.Minute))
		// Wait for detach before the source PVC attempts to delete the disk.
		err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			attachments, err := client.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{})
			if err != nil {
				return false, err
			}
			for _, attachment := range attachments.Items {
				if ptr.Deref(attachment.Spec.Source.PersistentVolumeName, "") == pv.Name {
					return false, nil
				}
			}
			return true, nil
		})
		framework.ExpectNoError(err, "waiting for destination attachment for PV %s to be removed", pv.Name)
	}()
	pod.WaitForSuccess(ctx)
}

func destinationRestoreVolumes(csiDriver driver.PreProvisionedVolumeTestDriver, volume VolumeDetails, diskID, namespace string) (*v1.PersistentVolume, *v1.PersistentVolumeClaim) {
	const claimName = "restored-disk"
	retain := v1.PersistentVolumeReclaimRetain
	pv := csiDriver.GetPersistentVolume(diskID, volume.FSType, volume.ClaimSize, v1.PersistentVolumeFilesystem, v1.ReadWriteOnce, &retain, namespace, nil)
	pv.Name = namespace + "-disk"
	pv.Namespace = ""
	// The source PVC owns the Azure disk; the destination may only read it.
	pv.Spec.CSI.ReadOnly = true
	pv.Spec.ClaimRef = &v1.ObjectReference{Namespace: namespace, Name: claimName}
	claim := generatePVC(namespace, "", claimName, volume.ClaimSize, v1.PersistentVolumeFilesystem, v1.ReadWriteOnce, nil)
	claim.Spec.VolumeName = pv.Name
	return pv, claim
}
