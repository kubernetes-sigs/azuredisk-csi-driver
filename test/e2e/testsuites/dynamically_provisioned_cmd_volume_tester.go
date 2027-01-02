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
	"strconv"
	"strings"

	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
	"sigs.k8s.io/azuredisk-csi-driver/test/utils/azure"
	"sigs.k8s.io/azuredisk-csi-driver/test/utils/credentials"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/utils/ptr"
)

// DynamicallyProvisionedCmdVolumeTest will provision required StorageClass(es), PVC(s) and Pod(s)
// Waiting for the PV provisioner to create a new PV
// Testing if the Pod(s) Cmd is run with a 0 exit code
type DynamicallyProvisionedCmdVolumeTest struct {
	CSIDriver              driver.DynamicPVTestDriver
	Pods                   []PodDetails
	StorageClassParameters map[string]string
}

func (t *DynamicallyProvisionedCmdVolumeTest) Run(ctx context.Context, client clientset.Interface, namespace *v1.Namespace) {
	for _, pod := range t.Pods {
		tpod, cleanup := pod.SetupWithDynamicVolumes(ctx, client, namespace, t.CSIDriver, t.StorageClassParameters)
		// defer must be called here for resources not get removed before using them
		for i := range cleanup {
			defer cleanup[i](ctx)
		}

		ginkgo.By("deploying the pod")
		tpod.Create(ctx)
		defer tpod.Cleanup(ctx)
		ginkgo.By("checking that the pod's command exits with no error")
		tpod.WaitForSuccess(ctx)
		tpod.verifyAzureDiskProperties(ctx, t.StorageClassParameters)
	}
}

func (t *TestPod) verifyAzureDiskProperties(ctx context.Context, parameters map[string]string) {
	expected := make(map[string]string)
	for key, value := range parameters {
		switch key := strings.ToLower(key); key {
		case "enablebursting", "enableperformanceplus", "diskname":
			expected[key] = value
		case "networkaccesspolicy", "publicnetworkaccess":
			if !isAzureStackCloud {
				expected[key] = value
			}
		}
	}
	if len(expected) == 0 {
		return
	}

	ginkgo.By("verifying the requested properties on the actual Azure disks")
	creds, err := credentials.CreateAzureCredentialFile()
	framework.ExpectNoError(err)
	azureClient, err := azure.GetAzureClient(creds.Cloud, creds.SubscriptionID, creds.AADClientID, creds.TenantID, creds.AADClientSecret, creds.AADFederatedTokenFile)
	framework.ExpectNoError(err)
	disks, err := azureClient.GetAzureDisksClient()
	framework.ExpectNoError(err)

	for _, volume := range t.pod.Spec.Volumes {
		if volume.PersistentVolumeClaim == nil {
			continue
		}
		claim, err := t.client.CoreV1().PersistentVolumeClaims(t.namespace.Name).Get(ctx, volume.PersistentVolumeClaim.ClaimName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		id := boundCSIDiskID(ctx, t.client, claim)
		subscription, group, name, err := azureutils.GetInfoFromURI(id)
		framework.ExpectNoError(err, "parsing disk ID %q", id)
		gomega.Expect(strings.EqualFold(subscription, creds.SubscriptionID)).To(gomega.BeTrue(), "unexpected subscription for disk %s", id)
		disk, err := disks.Get(ctx, group, name)
		framework.ExpectNoError(err, "getting Azure disk %s", id)
		gomega.Expect(disk.Properties).NotTo(gomega.BeNil(), "disk %s has no properties", id)

		for key, want := range expected {
			switch key {
			case "diskname":
				want = strings.NewReplacer("${pvc.metadata.namespace}", claim.Namespace,
					"${pvc.metadata.name}", claim.Name, "${pv.metadata.name}", claim.Spec.VolumeName).Replace(want)
				gomega.Expect(ptr.Deref(disk.Name, "")).To(gomega.Equal(want), "name of disk %s", id)
			case "enablebursting", "enableperformanceplus":
				wantEnabled, err := strconv.ParseBool(want)
				framework.ExpectNoError(err, "parsing %s", key)
				actual := disk.Properties.BurstingEnabled
				if key == "enableperformanceplus" {
					gomega.Expect(disk.Properties.CreationData).NotTo(gomega.BeNil(), "disk %s has no creation data", id)
					actual = disk.Properties.CreationData.PerformancePlus
				}
				gomega.Expect(actual).To(gomega.Equal(ptr.To(wantEnabled)), "%s on disk %s", key, id)
			case "networkaccesspolicy":
				gomega.Expect(string(ptr.Deref(disk.Properties.NetworkAccessPolicy, ""))).To(gomega.Equal(want), "%s on disk %s", key, id)
			case "publicnetworkaccess":
				gomega.Expect(string(ptr.Deref(disk.Properties.PublicNetworkAccess, ""))).To(gomega.Equal(want), "%s on disk %s", key, id)
			}
		}
	}
}
