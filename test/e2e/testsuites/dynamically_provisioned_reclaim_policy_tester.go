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
	"errors"
	"net/http"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"sigs.k8s.io/azuredisk-csi-driver/pkg/azuredisk"
	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/diskclient"

	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
)

// DynamicallyProvisionedReclaimPolicyTest will provision required PV(s) and PVC(s)
// Testing the correct behavior for different reclaimPolicies
type DynamicallyProvisionedReclaimPolicyTest struct {
	CSIDriver              driver.DynamicPVTestDriver
	Volumes                []VolumeDetails
	Azuredisk              azuredisk.CSIDriver
	StorageClassParameters map[string]string
	VerifyRetainedData     bool
}

func (t *DynamicallyProvisionedReclaimPolicyTest) Run(ctx context.Context, client clientset.Interface, namespace *v1.Namespace) {
	for _, volume := range t.Volumes {
		// Force volume binding mode to immediate so the PV can be provisioned without a pod
		volumeBindingMode := storagev1.VolumeBindingImmediate
		volume.VolumeBindingMode = &volumeBindingMode
		tpvc, cleanup := volume.SetupDynamicPersistentVolumeClaim(ctx, client, namespace, t.CSIDriver, t.StorageClassParameters)
		if volume.StorageClass == nil {
			defer cleanup[0](ctx)
		}
		if tpvc.persistentVolume.Spec.CSI == nil {
			tpvc.Cleanup(ctx)
			continue
		}
		diskID := boundCSIDiskID(ctx, client, tpvc.persistentVolumeClaim)
		_, rg, name, err := azureutils.GetInfoFromURI(diskID)
		framework.ExpectNoError(err)
		disks, err := baselineAzureClient().GetAzureDisksClient()
		framework.ExpectNoError(err)
		_, err = disks.Get(ctx, rg, name)
		framework.ExpectNoError(err, "confirming the disk exists before reclaim")

		retain := tpvc.ReclaimPolicy() == v1.PersistentVolumeReclaimRetain
		if retain {
			ginkgo.DeferCleanup(tpvc.DeleteBackingVolume, t.Azuredisk)
			ginkgo.DeferCleanup(tpvc.DeleteBoundPersistentVolume)
		}
		ginkgo.DeferCleanup(func(ctx context.Context) {
			if _, err := client.CoreV1().PersistentVolumeClaims(namespace.Name).Get(ctx, tpvc.persistentVolumeClaim.Name, metav1.GetOptions{}); err == nil {
				tpvc.Cleanup(ctx)
			} else if !apierrors.IsNotFound(err) {
				framework.ExpectNoError(err, "checking original claim during cleanup")
			}
		})
		if retain && t.VerifyRetainedData {
			writer := baselinePod(ctx, client, namespace, tpvc, "echo retained-marker > /mnt/data && sync", false, "")
			ginkgo.DeferCleanup(removeBaselinePod, writer)
			writer.WaitForSuccess(ctx)
			removeBaselinePod(ctx, writer)
		}

		// will delete the PVC
		// will also wait for PV to be deleted when reclaimPolicy=Delete
		tpvc.Cleanup(ctx)
		// first check PV stills exists, then manually delete it
		if retain {
			tpvc.WaitForPersistentVolumePhase(ctx, v1.VolumeReleased)
			_, err := disks.Get(ctx, rg, name)
			framework.ExpectNoError(err, "checking the retained disk still exists in Azure")
			if t.VerifyRetainedData {
				staticDriver := driver.InitAzureDiskDriver()
				pv, pvc := destinationRestoreVolumes(staticDriver, volume, diskID, namespace.Name)
				pv.Name = tpvc.persistentVolume.Name + "-reimport"
				pvc.Spec.VolumeName = pv.Name
				_, err := client.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
				framework.ExpectNoError(err)
				ginkgo.DeferCleanup(client.CoreV1().PersistentVolumes().Delete, pv.Name, metav1.DeleteOptions{})
				pvc, err = client.CoreV1().PersistentVolumeClaims(namespace.Name).Create(ctx, pvc, metav1.CreateOptions{})
				framework.ExpectNoError(err)
				ginkgo.DeferCleanup(client.CoreV1().PersistentVolumeClaims(namespace.Name).Delete, pvc.Name, metav1.DeleteOptions{})
				gomega.Expect(pvc.Spec.VolumeName).To(gomega.Equal(pv.Name))
				reader := baselinePod(ctx, client, namespace, &TestPersistentVolumeClaim{persistentVolumeClaim: pvc}, "grep -qx retained-marker /mnt/data", true, "")
				ginkgo.DeferCleanup(removeBaselinePod, reader)
				reader.WaitForSuccess(ctx)
			}
		} else {
			ginkgo.By("confirming Azure no longer reports the deleted disk")
			framework.ExpectNoError(waitForAzureDiskDeletion(ctx, disks, rg, name), "waiting for Azure disk %s to be deleted", diskID)
		}

	}
}

func waitForAzureDiskDeletion(ctx context.Context, disks diskclient.Interface, rg, name string) error {
	return wait.PollUntilContextTimeout(ctx, 5*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		_, err := disks.Get(ctx, rg, name)
		var response *azcore.ResponseError
		if errors.As(err, &response) && response.StatusCode == http.StatusNotFound {
			return true, nil
		}
		return false, err
	})
}
