/*
Copyright 2019 The Kubernetes Authors.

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

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

// DynamicallyProvisionedVolumeCloningTest will provision required StorageClass(es), PVC(s) and Pod(s)
// ClonedVolumeSize optional for when testing for cloned volume with different size to the original volume
type DynamicallyProvisionedVolumeCloningTest struct {
	CSIDriver              driver.DynamicPVTestDriver
	Pod                    PodDetails
	PodWithClonedVolume    PodDetails
	ClonedVolumeSize       string
	StorageClassParameters map[string]string
}

func (t *DynamicallyProvisionedVolumeCloningTest) Run(ctx context.Context, client clientset.Interface, namespace *v1.Namespace) {
	// create the storageClass
	tsc, tscCleanup := t.Pod.Volumes[0].CreateStorageClass(ctx, client, namespace, t.CSIDriver, t.StorageClassParameters)
	defer tscCleanup(ctx)

	// create the pod
	t.Pod.Volumes[0].StorageClass = tsc.storageClass
	tpod, cleanups := t.Pod.SetupWithDynamicVolumes(ctx, client, namespace, t.CSIDriver, t.StorageClassParameters)
	for i := range cleanups {
		defer cleanups[i](ctx)
	}

	ginkgo.By("deploying the pod")
	tpod.Create(ctx)
	defer tpod.Cleanup(ctx)
	ginkgo.By("checking that the pod's command exits with no error")
	tpod.WaitForSuccess(ctx)
	tpod.verifyAzureDiskProperties(ctx, t.StorageClassParameters)
	sourceClaimName := tpod.pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName
	ginkgo.By("sleep 60s and then clone volume")
	time.Sleep(60 * time.Second)

	ginkgo.By("cloning existing volume")
	clonedVolume := t.Pod.Volumes[0]
	clonedVolume.DataSource = &DataSource{
		Name: sourceClaimName,
		Kind: VolumePVCKind,
	}
	clonedVolume.StorageClass = tsc.storageClass

	if t.ClonedVolumeSize != "" {
		clonedVolume.ClaimSize = t.ClonedVolumeSize
	}

	t.PodWithClonedVolume.Volumes = []VolumeDetails{clonedVolume}
	tpod, cleanups = t.PodWithClonedVolume.SetupWithDynamicVolumes(ctx, client, namespace, t.CSIDriver, t.StorageClassParameters)
	for i := range cleanups {
		defer cleanups[i](ctx)
	}

	ginkgo.By("deploying a second pod with cloned volume")
	tpod.Create(ctx)
	defer tpod.Cleanup(ctx)
	ginkgo.By("checking that the pod's command exits with no error")
	tpod.WaitForSuccess(ctx)
	tpod.verifyAzureDiskProperties(ctx, t.StorageClassParameters)

	if t.ClonedVolumeSize != "" && !t.Pod.IsWindows {
		ginkgo.By("checking that Azure provisioned distinct disks with the requested source and clone sizes")
		disks, err := baselineAzureClient().GetAzureDisksClient()
		framework.ExpectNoError(err)
		claims := client.CoreV1().PersistentVolumeClaims(namespace.Name)
		checkDisk := func(claimName, size string) string {
			claim, err := claims.Get(ctx, claimName, metav1.GetOptions{})
			framework.ExpectNoError(err)
			id := boundCSIDiskID(ctx, client, claim)
			_, rg, name, err := azureutils.GetInfoFromURI(id)
			framework.ExpectNoError(err)
			disk, err := disks.Get(ctx, rg, name)
			framework.ExpectNoError(err)
			gomega.Expect(disk.Properties).NotTo(gomega.BeNil())
			expected := resource.MustParse(size)
			gomega.Expect(int64(ptr.Deref(disk.Properties.DiskSizeGB, 0))<<30).To(gomega.Equal(expected.Value()), "Azure disk capacity for PVC %s", claimName)
			return id
		}
		sourceID := checkDisk(sourceClaimName, t.Pod.Volumes[0].ClaimSize)
		cloneID := checkDisk(tpod.pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName, t.ClonedVolumeSize)
		gomega.Expect(strings.EqualFold(sourceID, cloneID)).To(gomega.BeFalse(), "clone must use a distinct disk")
	}
}
