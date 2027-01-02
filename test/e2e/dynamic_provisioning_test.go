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

package e2e

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/testsuites"

	"github.com/onsi/ginkgo/v2"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	clientset "k8s.io/client-go/kubernetes"
	restclientset "k8s.io/client-go/rest"
	"k8s.io/kubernetes/test/e2e/framework"
	admissionapi "k8s.io/pod-security-admission/api"
	consts "sigs.k8s.io/azuredisk-csi-driver/pkg/azureconstants"
)

var _ = ginkgo.Describe("Dynamic Provisioning", func() {
	t := dynamicProvisioningTestSuite{}

	ginkgo.Context("[single-az]", func() {
		t.defineTests(false)
	})

	ginkgo.Context("[multi-az]", func() {
		t.defineTests(true)
	})
})

type dynamicProvisioningTestSuite struct {
	allowedTopologyValues []string
}

func (t *dynamicProvisioningTestSuite) defineTests(isMultiZone bool) {
	f := framework.NewDefaultFramework("azuredisk")
	f.NamespacePodSecurityEnforceLevel = admissionapi.LevelPrivileged

	var (
		cs          clientset.Interface
		ns          *v1.Namespace
		snapshotrcs restclientset.Interface
		testDriver  driver.PVTestDriver
	)

	ginkgo.BeforeEach(func(ctx ginkgo.SpecContext) {
		checkPodsRestart := testCmd{
			command:  "bash",
			args:     []string{"test/utils/check_driver_pods_restart.sh"},
			startLog: "Check driver pods if restarts ...",
			endLog:   "Check successfully",
		}
		execTestCmd([]testCmd{checkPodsRestart})

		cs = f.ClientSet
		ns = f.Namespace

		var err error
		snapshotrcs, err = restClient(testsuites.SnapshotAPIGroup, testsuites.APIVersionv1)
		if err != nil {
			ginkgo.Fail(fmt.Sprintf("could not get rest clientset: %v", err))
		}

		// Populate allowedTopologyValues from node labels fior the first time
		if isMultiZone && len(t.allowedTopologyValues) == 0 {
			nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
			framework.ExpectNoError(err)
			allowedTopologyValuesMap := make(map[string]bool)
			for _, node := range nodes.Items {
				if zone, ok := node.Labels[driver.TopologyKey]; ok {
					allowedTopologyValuesMap[zone] = true
				}
			}
			for k := range allowedTopologyValuesMap {
				t.allowedTopologyValues = append(t.allowedTopologyValues, k)
			}
		}
	})

	testDriver = driver.InitAzureDiskDriver()
	for _, mode := range []storagev1.VolumeBindingMode{storagev1.VolumeBindingImmediate, storagev1.VolumeBindingWaitForFirstConsumer} {
		ginkgo.It(fmt.Sprintf("should verify %s binding and CSI node registration [disk.csi.azure.com]", mode), func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			testsuites.VerifyBindingAndRegistration(ctx, cs, ns, testDriver, location, mode)
		})
	}
	if !isMultiZone {
		ginkgo.It("should report CSI node volume stats after a Windows filesystem write [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			if !isWindowsCluster || os.Getenv("AZURE_DISK_E2E_NODE_VOLUME_STATS") != "true" {
				ginkgo.Skip("requires TEST_WINDOWS and AZURE_DISK_E2E_NODE_VOLUME_STATS=true")
			}
			testsuites.VerifyWindowsNodeVolumeStats(ctx, cs, ns, testDriver, winServerVer)
		}, ginkgo.SpecTimeout(25*time.Minute))
		for _, test := range []struct {
			name string
			mode testsuites.VolumeMode
		}{
			{"filesystem usage and inodes", testsuites.FileSystem},
			{"raw block device capacity", testsuites.Block},
		} {
			ginkgo.It("should report CSI node volume stats for "+test.name+" [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
				skipIfUsingInTreeVolumePlugin()
				skipIfTestingInWindowsCluster()
				if os.Getenv("AZURE_DISK_E2E_NODE_VOLUME_STATS") != "true" {
					ginkgo.Skip("set AZURE_DISK_E2E_NODE_VOLUME_STATS=true to test the node CSI socket")
				}
				testsuites.VerifyNodeVolumeStats(ctx, cs, ns, testDriver, test.mode)
			}, ginkgo.SpecTimeout(15*time.Minute))
		}
		ginkgo.It("should list CSI volumes and their published nodes [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			endpoint := os.Getenv("AZURE_DISK_E2E_INVENTORY_ENDPOINT")
			if endpoint == "" {
				ginkgo.Skip("set AZURE_DISK_E2E_INVENTORY_ENDPOINT to a private controller endpoint with volume listing enabled")
			}
			testsuites.VerifyVolumeInventory(ctx, cs, ns, testDriver, endpoint, os.Getenv("AZURE_DISK_E2E_INVENTORY_RESOURCE_GROUP"))
		}, ginkgo.SpecTimeout(25*time.Minute))
		ginkgo.It("should list CSI snapshots by source and snapshot ID [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfOnAzureStackCloud()
			endpoint := os.Getenv("AZURE_DISK_E2E_INVENTORY_ENDPOINT")
			if endpoint == "" {
				ginkgo.Skip("set AZURE_DISK_E2E_INVENTORY_ENDPOINT to a private controller endpoint with snapshot listing enabled")
			}
			testsuites.VerifySnapshotInventory(ctx, cs, snapshotrcs, ns, testDriver, endpoint, os.Getenv("AZURE_DISK_E2E_INVENTORY_RESOURCE_GROUP"))
		}, ginkgo.SpecTimeout(25*time.Minute))
		for _, method := range []struct {
			name    string
			inPlace bool
		}{
			{"incremental snapshot restore", false},
			{"an in-place VolumeAttributesClass update", true},
		} {
			ginkgo.It("should migrate a Premium SSD to Premium SSD v2 using "+method.name+" [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
				skipIfUsingInTreeVolumePlugin()
				skipIfTestingInWindowsCluster()
				skipIfOnAzureStackCloud()
				if os.Getenv("AZURE_DISK_E2E_PREMIUM_V2_MIGRATION") != "true" {
					ginkgo.Skip("set AZURE_DISK_E2E_PREMIUM_V2_MIGRATION=true on a cluster that supports Premium SSD v2 conversion")
				}
				testsuites.VerifyPremiumV2Migration(ctx, cs, snapshotrcs, ns, testDriver, method.inPlace)
			}, ginkgo.SpecTimeout(65*time.Minute))
		}
		ginkgo.It("should apply a VolumeAttributesClass during initial provisioning [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			skipIfOnAzureStackCloud()
			if os.Getenv("AZURE_DISK_E2E_INITIAL_VAC") != "true" {
				ginkgo.Skip("set AZURE_DISK_E2E_INITIAL_VAC=true on a cluster with VolumeAttributesClass and Premium SSD v2 support")
			}
			testsuites.VerifyVolumeAttributesClassAtProvisioning(ctx, cs, ns, testDriver)
		})
		ginkgo.It("should apply a VolumeAttributesClass update to a bound PVC [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			skipIfOnAzureStackCloud()
			if os.Getenv("AZURE_DISK_E2E_VAC_UPDATE") != "true" {
				ginkgo.Skip("set AZURE_DISK_E2E_VAC_UPDATE=true on a cluster with VolumeAttributesClass and Premium SSD v2 support")
			}
			testsuites.VerifyVolumeAttributesClassUpdate(ctx, cs, ns, testDriver, nil, nil, false)
		})
		ginkgo.It("should recover an in-progress VolumeAttributesClass update after a CSI resizer restart [disk.csi.azure.com]", ginkgo.Serial, func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			skipIfOnAzureStackCloud()
			if os.Getenv("AZURE_DISK_E2E_VAC_RESTART") != "true" {
				ginkgo.Skip("set AZURE_DISK_E2E_VAC_RESTART=true only on an approved test cluster")
			}
			testsuites.VerifyVolumeAttributesClassUpdate(ctx, cs, ns, testDriver, nil, nil, true)
		})
		for _, tc := range []struct {
			name, rejection string
			parameters      map[string]string
		}{
			{"non-numeric IOPS", `(?i)parse diskiopsreadwrite:not-a-number`, map[string]string{"DiskIOPSReadWrite": "not-a-number", "DiskMBpsReadWrite": "200"}},
			{"a SKU change on an attached disk", `(?i)cannot change account type.*while it is attached`, map[string]string{"skuName": "StandardSSD_LRS"}},
		} {
			ginkgo.It("should reject "+tc.name+" in a VolumeAttributesClass update and recover [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
				skipIfUsingInTreeVolumePlugin()
				skipIfTestingInWindowsCluster()
				skipIfOnAzureStackCloud()
				if os.Getenv("AZURE_DISK_E2E_VAC_UPDATE") != "true" {
					ginkgo.Skip("set AZURE_DISK_E2E_VAC_UPDATE=true on a cluster with VolumeAttributesClass and Premium SSD v2 support")
				}
				testsuites.VerifyVolumeAttributesClassUpdate(ctx, cs, ns, testDriver, tc.parameters, regexp.MustCompile(tc.rejection), false)
			})
		}
		for _, tc := range []struct {
			name, sku, expectedError string
			minutes                  int
			expiry                   bool
		}{
			{name: "should restore from a Premium SSD v2 instant-access snapshot before its copy completes", sku: "PremiumV2_LRS", minutes: 60},
			{name: "should restore from an Ultra Disk instant-access snapshot before its copy completes", sku: "UltraSSD_LRS", minutes: 300},
			{name: "should reject an instant-access snapshot duration below the minimum", sku: "StandardSSD_LRS", minutes: 59, expectedError: "must be between 60 and 300 minutes"},
			{name: "should reject an instant-access snapshot duration above the maximum", sku: "StandardSSD_LRS", minutes: 301, expectedError: "must be between 60 and 300 minutes"},
			{name: "should reject enabling instant access on a Standard SSD snapshot", sku: "StandardSSD_LRS", minutes: 60, expectedError: "InstantAccessDuration"},
			{name: "should expire instant access without deleting the snapshot", sku: "PremiumV2_LRS", minutes: 60, expiry: true},
		} {
			ginkgo.It(tc.name+" [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
				skipIfUsingInTreeVolumePlugin()
				skipIfTestingInWindowsCluster()
				skipIfOnAzureStackCloud()
				if tc.sku != "StandardSSD_LRS" && os.Getenv("AZURE_DISK_E2E_INSTANT_ACCESS_SKU") != tc.sku {
					ginkgo.Skip("set AZURE_DISK_E2E_INSTANT_ACCESS_SKU to " + tc.sku + " on a cluster that can attach that disk tier")
				}
				if tc.expiry && os.Getenv("AZURE_DISK_E2E_INSTANT_ACCESS_EXPIRY") != "true" {
					ginkgo.Skip("set AZURE_DISK_E2E_INSTANT_ACCESS_EXPIRY=true to wait for the 60-minute window")
				}
				testsuites.VerifyInstantAccessSnapshot(ctx, cs, snapshotrcs, ns, testDriver, tc.sku, tc.minutes, tc.expectedError, tc.expiry)
			}, ginkgo.SpecTimeout(85*time.Minute))
		}
		ginkgo.It("should restore incremental snapshot generations after source deletion [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			skipIfOnAzureStackCloud()
			testsuites.VerifyIncrementalSnapshotGenerations(ctx, cs, snapshotrcs, ns, testDriver)
		})
		for _, waitEnabled := range []bool{false, true} {
			name := "should return a pending CSI snapshot and report readiness on retry"
			if waitEnabled {
				name = "should wait inside the CSI call for the snapshot copy to finish"
			}
			ginkgo.It(name+" [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
				skipIfUsingInTreeVolumePlugin()
				skipIfTestingInWindowsCluster()
				skipIfOnAzureStackCloud()
				asyncEndpoint := os.Getenv("AZURE_DISK_E2E_SNAPSHOT_ASYNC_ENDPOINT")
				waitEndpoint := os.Getenv("AZURE_DISK_E2E_SNAPSHOT_WAIT_ENDPOINT")
				if asyncEndpoint == "" || waitEndpoint == "" {
					ginkgo.Skip("requires private CSI endpoints with snapshot waiting disabled and enabled")
				}
				testsuites.VerifySnapshotReadiness(ctx, cs, ns, testDriver, asyncEndpoint, waitEndpoint, waitEnabled)
			}, ginkgo.SpecTimeout(20*time.Minute))
		}
		for _, encrypted := range []bool{false, true} {
			name := "should verify full snapshot properties and deletion policies in Azure"
			if encrypted {
				name = "should verify full snapshot properties and deletion policies with customer-managed encryption in Azure"
			}
			ginkgo.It(name+" [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
				skipIfUsingInTreeVolumePlugin()
				skipIfTestingInWindowsCluster()
				skipIfOnAzureStackCloud()
				var encryptionSet string
				if encrypted {
					encryptionSet = os.Getenv("AZURE_DISK_E2E_DISK_ENCRYPTION_SET_ID")
					if encryptionSet == "" {
						ginkgo.Skip("set AZURE_DISK_E2E_DISK_ENCRYPTION_SET_ID to a customer-managed Disk Encryption Set")
					}
				}
				testsuites.VerifyFullSnapshot(ctx, cs, snapshotrcs, ns, testDriver, encryptionSet)
			})
		}
		for _, tc := range []struct {
			name      string
			denyWrite bool
		}{
			{name: "should create and delete a full cross-subscription snapshot"},
			{name: "should reject a cross-subscription snapshot without Azure permission to write it", denyWrite: true},
		} {
			ginkgo.It(tc.name+" [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
				skipIfUsingInTreeVolumePlugin()
				skipIfTestingInWindowsCluster()
				skipIfOnAzureStackCloud()
				testsuites.VerifyCrossSubscriptionSnapshot(ctx, cs, snapshotrcs, ns, testDriver, tc.denyWrite)
			})
		}
		ginkgo.It("should retry a same-size clone without using a source in another namespace [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			skipIfOnAzureStackCloud()
			if driver.QADEnabled() {
				ginkgo.Skip("requires controller-created disks")
			}
			other, err := f.CreateNamespace(ctx, "azuredisk-clone-source", nil)
			framework.ExpectNoError(err)
			testsuites.VerifySameSizeCloneRetry(ctx, cs, ns, other, testDriver)
		})
		ginkgo.It("should reject a same-size clone without Azure permission to create the target disk [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			skipIfOnAzureStackCloud()
			if driver.QADEnabled() {
				ginkgo.Skip("requires controller-created disks")
			}
			deniedRG := os.Getenv("AZURE_DISK_E2E_CLONE_DENIED_RESOURCE_GROUP")
			if deniedRG == "" {
				ginkgo.Skip("set AZURE_DISK_E2E_CLONE_DENIED_RESOURCE_GROUP to a resource group where the CSI controller cannot create disks")
			}
			testsuites.VerifySameSizeCloneAuthorization(ctx, cs, ns, testDriver, deniedRG)
		})
		for _, encrypted := range []bool{false, true} {
			name := "should preserve a same-size clone after source deletion and reject cloning a terminating source"
			if encrypted {
				name = "should preserve a customer-managed encrypted same-size clone after source deletion"
			}
			ginkgo.It(name+" [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
				skipIfUsingInTreeVolumePlugin()
				skipIfTestingInWindowsCluster()
				skipIfOnAzureStackCloud()
				if driver.QADEnabled() {
					ginkgo.Skip("requires controller-created disks")
				}
				var encryptionSet string
				if encrypted {
					encryptionSet = os.Getenv("AZURE_DISK_E2E_DISK_ENCRYPTION_SET_ID")
					if encryptionSet == "" {
						ginkgo.Skip("set AZURE_DISK_E2E_DISK_ENCRYPTION_SET_ID to a customer-managed Disk Encryption Set")
					}
				}
				testsuites.VerifySameSizeCloneDeletion(ctx, cs, ns, testDriver, encryptionSet)
			})
		}
		ginkgo.It("should reject unsatisfiable WaitForFirstConsumer topology [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			testsuites.VerifyUnsatisfiableBinding(ctx, cs, ns, testDriver)
		})
		ginkgo.It("should reject filesystem ReadWriteMany for a shared disk [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfOnAzureStackCloud()
			testsuites.VerifyUnsupportedFilesystemRWX(ctx, cs, ns, testDriver)
		})
		ginkgo.It("should preserve data across a container restart and garbage-collect a generic ephemeral PVC [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			testsuites.VerifyGenericEphemeralVolume(ctx, cs, ns, testDriver)
		})
		ginkgo.It("should preserve raw block data after reattach, clone and snapshot restore [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			skipIfOnAzureStackCloud()
			parameters := map[string]string{"skuName": "StandardSSD_LRS"}
			if supportsZRS {
				parameters["skuName"] = "StandardSSD_ZRS"
			}
			testsuites.VerifyRawBlockCopies(ctx, cs, snapshotrcs, ns, testDriver, parameters)
		})
	}
	ginkgo.It("should allow only one pod at a time to use a ReadWriteOncePod claim [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()
		skipIfTestingInWindowsCluster()

		volume := t.normalizeVolume(testsuites.VolumeDetails{
			ClaimSize:        "10Gi",
			VolumeAccessMode: v1.ReadWriteOncePod,
		}, isMultiZone)
		testsuites.VerifyReadWriteOncePod(ctx, cs, ns, testDriver, volume)
	})

	if !isMultiZone {
		ginkgo.It("should verify effective provisioning settings and reject invalid parameters [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			skipIfOnAzureStackCloud()
			if driver.QADEnabled() {
				ginkgo.Skip("requires controller-driven attachment and unmodified StorageClass defaults")
			}
			if location == "" {
				ginkgo.Fail("cluster region is not configured")
			}
			testsuites.VerifyProvisioningParameters(ctx, cs, ns, testDriver, location)
		})

		ginkgo.It("should read and remount a volume shared read-only with a pod on the same node [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			if driver.QADEnabled() {
				ginkgo.Skip("requires controller-driven attachment")
			}
			testsuites.VerifyCollocatedReadOnlyMount(ctx, cs, ns, testDriver, testsuites.VolumeDetails{
				ClaimSize: "10Gi", VolumeAccessMode: v1.ReadWriteOnce,
			})
		})
	} else {
		ginkgo.It("should provision a zonal disk in the first consumer's zone [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
			skipIfUsingInTreeVolumePlugin()
			skipIfTestingInWindowsCluster()
			skipIfOnAzureStackCloud()
			if driver.QADEnabled() {
				ginkgo.Skip("requires controller-driven attachment")
			}
			testsuites.VerifyZonalProvisioning(ctx, cs, ns, testDriver, t.normalizeVolume(testsuites.VolumeDetails{
				ClaimSize: "10Gi", VolumeAccessMode: v1.ReadWriteOnce,
			}, true), location)
		})
	}

	ginkgo.It("should create a volume on demand with mount options [kubernetes.io/azure-disk] [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		pvcSize := "10Gi"
		if isMultiZone {
			pvcSize = "512Gi"
		}
		pods := []testsuites.PodDetails{
			{
				Cmd: convertToPowershellorCmdCommandIfNecessary("echo 'hello world' > /mnt/test-1/data && grep 'hello world' /mnt/test-1/data"),
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						ClaimSize: pvcSize,
						MountOptions: []string{
							"barrier=1",
							"acl",
						},
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
		}
		test := testsuites.DynamicallyProvisionedCmdVolumeTest{
			CSIDriver: testDriver,
			Pods:      pods,
			StorageClassParameters: map[string]string{
				"skuName": "Standard_LRS",
			},
		}

		if isMultiZone && !isUsingInTreeVolumePlugin && !isCapzTest {
			test.StorageClassParameters = map[string]string{
				"skuName":     "StandardSSD_LRS",
				"cachingmode": "None",
			}
		}
		if isUsingInTreeVolumePlugin {
			// cover case: https://github.com/kubernetes/kubernetes/issues/103433
			test.StorageClassParameters["Kind"] = "managed"
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create a pod with volume mount subpath [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()

		pods := []testsuites.PodDetails{
			{
				Cmd: convertToPowershellorCmdCommandIfNecessary("echo 'hello world' > /mnt/test-1/data && grep 'hello world' /mnt/test-1/data"),
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						ClaimSize: "10Gi",
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
		}

		scParameters := map[string]string{
			"skuName":                "Standard_LRS",
			"networkAccessPolicy":    "DenyAll",
			"PublicNetworkAccess":    "Enabled",
			"userAgent":              "azuredisk-e2e-test",
			"enableAsyncAttach":      "false",
			"attachDiskInitialDelay": "500",
		}
		test := testsuites.DynamicallyProvisionedVolumeSubpathTester{
			CSIDriver:              testDriver,
			Pods:                   pods,
			StorageClassParameters: scParameters,
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("Should create and attach a volume with basic perfProfile [enableBursting][disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		skipIfOnAzureStackCloud()
		skipIfUsingInTreeVolumePlugin()
		pods := []testsuites.PodDetails{
			{
				Cmd: convertToPowershellorCmdCommandIfNecessary("echo 'hello world' > /mnt/test-1/data && grep 'hello world' /mnt/test-1/data"),
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						FSType:    "ext4",
						ClaimSize: "1Ti",
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
		}
		test := testsuites.DynamicallyProvisionedCmdVolumeTest{
			CSIDriver: testDriver,
			Pods:      pods,
			StorageClassParameters: map[string]string{
				"skuName":     "Premium_LRS",
				"perfProfile": "Basic",
				// enableBursting can only be applied to Premium disk, disk size > 512GB, Ultra & shared disk is not supported.
				"enableBursting":        "true",
				"userAgent":             "azuredisk-e2e-test",
				"enableAsyncAttach":     "false",
				"enablePerformancePlus": "true",
				"diskName":              "${pvc.metadata.namespace}-${pvc.metadata.name}-${pv.metadata.name}",
			},
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should receive FailedMount event with invalid mount options [kubernetes.io/azure-disk] [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		ginkgo.Skip("skip this test")
		skipIfTestingInWindowsCluster()

		pods := []testsuites.PodDetails{
			{
				Cmd: "echo 'hello world' > /mnt/test-1/data && grep 'hello world' /mnt/test-1/data",
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						ClaimSize: "10Gi",
						MountOptions: []string{
							"invalid",
							"mount",
							"options",
						},
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
			},
		}
		test := testsuites.DynamicallyProvisionedInvalidMountOptions{
			CSIDriver:              testDriver,
			Pods:                   pods,
			StorageClassParameters: map[string]string{"skuName": "StandardSSD_LRS"},
		}
		if !isUsingInTreeVolumePlugin && (location == "westus2" || location == "westeurope") {
			test.StorageClassParameters = map[string]string{"skuName": "StandardSSD_ZRS"}
		}
		if isAzureStackCloud {
			test.StorageClassParameters = map[string]string{"skuName": "Standard_LRS"}
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create a raw block volume on demand [kubernetes.io/azure-disk] [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		skipIfTestingInWindowsCluster()

		pods := []testsuites.PodDetails{
			{
				Cmd: "ls /dev | grep e2e-test",
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						ClaimSize:  "10Gi",
						VolumeMode: testsuites.Block,
						VolumeDevice: testsuites.VolumeDeviceDetails{
							NameGenerate: "test-volume-",
							DevicePath:   "/dev/e2e-test",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
			},
		}
		test := testsuites.DynamicallyProvisionedCmdVolumeTest{
			CSIDriver:              testDriver,
			Pods:                   pods,
			StorageClassParameters: map[string]string{"skuName": "Premium_LRS"},
		}
		if !isUsingInTreeVolumePlugin && supportsZRS {
			test.StorageClassParameters = map[string]string{"skuName": "StandardSSD_ZRS"}
		}

		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create a volume in separate resource group and bind it to a pod [kubernetes.io/azure-disk] [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		skipIfTestingInWindowsCluster()
		skipIfUsingInTreeVolumePlugin()

		pod := testsuites.PodDetails{
			Cmd: convertToPowershellorCmdCommandIfNecessary("echo 'hello world' > /mnt/test-1/data && grep 'hello world' /mnt/test-1/data"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					FSType:    "ext4",
					ClaimSize: "10Gi",
					VolumeMount: testsuites.VolumeMountDetails{
						NameGenerate:      "test-volume-",
						MountPathGenerate: "/mnt/test-",
					},
					VolumeAccessMode: v1.ReadWriteOnce,
				},
			}, isMultiZone),
		}

		test := testsuites.DynamicallyProvisionedExternalRgVolumeTest{
			CSIDriver:              testDriver,
			Pod:                    pod,
			StorageClassParameters: map[string]string{"skuName": "Premium_LRS"},
			SeparateResourceGroups: false,
		}
		if !isUsingInTreeVolumePlugin && supportsZRS {
			test.StorageClassParameters = map[string]string{"skuName": "StandardSSD_ZRS"}
		}

		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create multiple volumes, each in separate resource groups and attach them to a single pod [kubernetes.io/azure-disk] [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		skipIfTestingInWindowsCluster()
		skipIfUsingInTreeVolumePlugin()

		pod := testsuites.PodDetails{
			Cmd: convertToPowershellorCmdCommandIfNecessary("echo 'hello world' > /mnt/test-1/data && echo 'hello world' > /mnt/test-2/data && grep 'hello world' /mnt/test-1/data && grep 'hello world' /mnt/test-2/data"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					FSType:    "ext4",
					ClaimSize: "10Gi",
					VolumeMount: testsuites.VolumeMountDetails{
						NameGenerate:      "test-volume-",
						MountPathGenerate: "/mnt/test-",
					},
					VolumeAccessMode: v1.ReadWriteOnce,
				},
				{
					FSType:    "ext4",
					ClaimSize: "10Gi",
					VolumeMount: testsuites.VolumeMountDetails{
						NameGenerate:      "test-volume-",
						MountPathGenerate: "/mnt/test-",
					},
					VolumeAccessMode: v1.ReadWriteOnce,
				},
			}, isMultiZone),
		}

		test := testsuites.DynamicallyProvisionedExternalRgVolumeTest{
			CSIDriver:              testDriver,
			Pod:                    pod,
			StorageClassParameters: map[string]string{"skuName": "Premium_LRS"},
			SeparateResourceGroups: true,
		}
		if !isUsingInTreeVolumePlugin && supportsZRS {
			test.StorageClassParameters = map[string]string{"skuName": "StandardSSD_ZRS"}
		}

		test.Run(ctx, cs, ns)
	})

	// Track issue https://github.com/kubernetes/kubernetes/issues/70505
	ginkgo.It("should create a volume on demand and mount it as readOnly in a pod [kubernetes.io/azure-disk] [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		pods := []testsuites.PodDetails{
			{
				Cmd: convertToPowershellorCmdCommandIfNecessary("touch /mnt/test-1/data"),
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						FSType:    "ext4",
						ClaimSize: "10Gi",
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
							ReadOnly:          true,
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
		}
		test := testsuites.DynamicallyProvisionedReadOnlyVolumeTest{
			CSIDriver:              testDriver,
			Pods:                   pods,
			StorageClassParameters: map[string]string{"skuName": "StandardSSD_LRS"},
		}
		if !isUsingInTreeVolumePlugin && (location == "westus2" || location == "westeurope") {
			test.StorageClassParameters = map[string]string{"skuName": "Premium_ZRS"}
		}
		if isAzureStackCloud {
			test.StorageClassParameters = map[string]string{"skuName": "Standard_LRS"}
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create multiple PV objects, bind to PVCs and attach all to different pods on the same node [kubernetes.io/azure-disk] [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		pods := []testsuites.PodDetails{
			{
				Cmd: convertToPowershellorCmdCommandIfNecessary("while true; do echo $(date -u) >> /mnt/test-1/data; sleep 3600; done"),
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						FSType:    "ext3",
						ClaimSize: "10Gi",
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
			{
				Cmd: convertToPowershellorCmdCommandIfNecessary("while true; do echo $(date -u) >> /mnt/test-1/data; sleep 3600; done"),
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						FSType:    "ext4",
						ClaimSize: "10Gi",
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
			{
				Cmd: convertToPowershellorCmdCommandIfNecessary("while true; do echo $(date -u) >> /mnt/test-1/data; sleep 3600; done"),
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						FSType:    "xfs",
						ClaimSize: "10Gi",
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
		}
		test := testsuites.DynamicallyProvisionedCollocatedPodTest{
			CSIDriver:              testDriver,
			Pods:                   pods,
			ColocatePods:           true,
			StorageClassParameters: map[string]string{"skuName": "Premium_LRS"},
		}
		if !isUsingInTreeVolumePlugin && supportsZRS {
			test.StorageClassParameters = map[string]string{"skuName": "StandardSSD_ZRS"}
		}

		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create a deployment object, write and read to it, delete the pod and write and read to it again [kubernetes.io/azure-disk] [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		pod := testsuites.PodDetails{
			Cmd: convertToPowershellorCmdCommandIfNecessary("echo 'hello world' >> /mnt/test-1/data && while true; do sleep 3600; done"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					FSType:    "ext3",
					ClaimSize: "10Gi",
					VolumeMount: testsuites.VolumeMountDetails{
						NameGenerate:      "test-volume-",
						MountPathGenerate: "/mnt/test-",
					},
					VolumeAccessMode: v1.ReadWriteOnce,
				},
			}, isMultiZone),
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
			UseCMD:       false,
		}

		podCheckCmd := []string{"cat", "/mnt/test-1/data"}
		expectedString := "hello world\n"
		if isWindowsCluster {
			podCheckCmd = []string{"cmd", "/c", "type C:\\mnt\\test-1\\data.txt"}
			expectedString = "hello world\r\n"
		}
		test := testsuites.DynamicallyProvisionedDeletePodTest{
			CSIDriver: testDriver,
			Pod:       pod,
			PodCheck: &testsuites.PodExecCheck{
				Cmd:            podCheckCmd,
				ExpectedString: expectedString, // pod will be restarted so expect to see 2 instances of string
			},
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It(fmt.Sprintf("should delete PV with reclaimPolicy %q [kubernetes.io/azure-disk] [disk.csi.azure.com] [Windows]", v1.PersistentVolumeReclaimDelete), func(ctx ginkgo.SpecContext) {
		reclaimPolicy := v1.PersistentVolumeReclaimDelete
		volumes := t.normalizeVolumes([]testsuites.VolumeDetails{
			{
				FSType:           "ext4",
				ClaimSize:        "10Gi",
				ReclaimPolicy:    &reclaimPolicy,
				VolumeAccessMode: v1.ReadWriteOnce,
			},
		}, isMultiZone)
		test := testsuites.DynamicallyProvisionedReclaimPolicyTest{
			CSIDriver: testDriver,
			Volumes:   volumes,
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It(fmt.Sprintf("should retain PV with reclaimPolicy %q [disk.csi.azure.com]", v1.PersistentVolumeReclaimRetain), func(ctx ginkgo.SpecContext) {
		// This tests uses the CSI driver to delete the PV.
		// TODO: Go via the k8s interfaces and also make it more reliable for in-tree and then
		//       test can be enabled.
		skipIfUsingInTreeVolumePlugin()

		reclaimPolicy := v1.PersistentVolumeReclaimRetain
		volumes := t.normalizeVolumes([]testsuites.VolumeDetails{
			{
				FSType:           "ext4",
				ClaimSize:        "10Gi",
				ReclaimPolicy:    &reclaimPolicy,
				VolumeAccessMode: v1.ReadWriteOnce,
			},
		}, isMultiZone)
		test := testsuites.DynamicallyProvisionedReclaimPolicyTest{
			CSIDriver:          testDriver,
			Volumes:            volumes,
			Azuredisk:          azurediskDriver,
			VerifyRetainedData: !isWindowsCluster,
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should clone a volume from an existing volume and read from it [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()
		if isWindowsCluster && !isWindowsHPCDeployment {
			ginkgo.Skip("test case not supported by Windows clusters with non host process deployment drivers")
		}
		pod := testsuites.PodDetails{
			Cmd: convertToPowershellorCmdCommandIfNecessary("echo 'hello world' > /mnt/test-1/data"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					FSType:    "xfs",
					ClaimSize: "10Gi",
					VolumeMount: testsuites.VolumeMountDetails{
						NameGenerate:      "test-volume-",
						MountPathGenerate: "/mnt/test-",
					},
					VolumeAccessMode: v1.ReadWriteOnce,
				},
			}, isMultiZone),
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
		}
		podWithClonedVolume := testsuites.PodDetails{
			Cmd:          convertToPowershellorCmdCommandIfNecessary("grep 'hello world' /mnt/test-1/data"),
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
		}
		test := testsuites.DynamicallyProvisionedVolumeCloningTest{
			CSIDriver:           testDriver,
			Pod:                 pod,
			PodWithClonedVolume: podWithClonedVolume,
			StorageClassParameters: map[string]string{
				"skuName": "Standard_LRS",
			},
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should clone a volume of larger size than the source volume and make sure the filesystem is appropriately adjusted [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()
		if isWindowsCluster && !isWindowsHPCDeployment {
			ginkgo.Skip("test case not supported by Windows clusters with non host process deployment drivers")
		}

		const sourceGiB, cloneGiB = 10, 20
		pod := testsuites.PodDetails{
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					FSType:    "xfs",
					ClaimSize: fmt.Sprintf("%dGi", sourceGiB),
					VolumeMount: testsuites.VolumeMountDetails{
						NameGenerate:      "test-volume-",
						MountPathGenerate: "/mnt/test-",
					},
					VolumeAccessMode: v1.ReadWriteOnce,
				},
			}, isMultiZone),
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
		}
		podWithClonedVolume := testsuites.PodDetails{
			Cmd:          convertToPowershellorCmdCommandIfNecessary("df -h | grep /mnt/test- | awk '{print $2}' | grep -E '19|20'"),
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
		}
		if !isWindowsCluster {
			const marker = "original larger-clone data"
			const extraMiB = (sourceGiB << 10) + 1
			pod.Cmd = fmt.Sprintf(`set -eu
cd /mnt/test-1
printf '%%s\n' %q > original
sync`, marker)
			podWithClonedVolume.Cmd = fmt.Sprintf(`set -eu
set -o pipefail
cd /mnt/test-1
marker_hash=$(printf '%%s\n' %q | sha256sum)
verify_original() {
	printf '%%s  original\n' "${marker_hash%%%% *}" | sha256sum -c -
}
verify_original

device=$(awk '$5 == "/mnt/test-1" { print $3; exit }' /proc/self/mountinfo)
test -n "$device"
device_bytes=$(( $(cat "/sys/dev/block/$device/size") * 512 ))
filesystem_bytes=$(( $(df -kP . | awk 'NR == 2 {print $2}') * 1024 ))
echo "guest device bytes=$device_bytes, filesystem bytes=$filesystem_bytes"
test "$device_bytes" -eq %d
test "$filesystem_bytes" -ge %d
test "$filesystem_bytes" -le "$device_bytes"

extra_mib=%d
extra_bytes=$((extra_mib * 1048576))
dd if=/dev/zero of=extra bs=1048576 count="$extra_mib" conv=fsync
test "$(wc -c < extra)" -eq "$extra_bytes"
expected=$(head -c "$extra_bytes" /dev/zero | sha256sum)
printf '%%s  extra\n' "${expected%%%% *}" | sha256sum -c -
verify_original`, marker, cloneGiB<<30, (cloneGiB-1)<<30, extraMiB)
		}

		test := testsuites.DynamicallyProvisionedVolumeCloningTest{
			CSIDriver:           testDriver,
			Pod:                 pod,
			PodWithClonedVolume: podWithClonedVolume,
			ClonedVolumeSize:    fmt.Sprintf("%dGi", cloneGiB),
			StorageClassParameters: map[string]string{
				"skuName": "Standard_LRS",
			},
		}
		if !isUsingInTreeVolumePlugin && supportsZRS {
			test.StorageClassParameters = map[string]string{
				"skuName":             "StandardSSD_ZRS",
				"networkAccessPolicy": "DenyAll",
				"PublicNetworkAccess": "Disabled",
			}
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create multiple PV objects, bind to PVCs and attach all to a single pod [kubernetes.io/azure-disk] [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		pods := []testsuites.PodDetails{
			{
				Cmd: convertToPowershellorCmdCommandIfNecessary("echo 'hello world' > /mnt/test-1/data && echo 'hello world' > /mnt/test-2/data && echo 'hello world' > /mnt/test-3/data && grep 'hello world' /mnt/test-1/data && grep 'hello world' /mnt/test-2/data && grep 'hello world' /mnt/test-3/data"),
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						FSType:    "ext3",
						ClaimSize: "10Gi",
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
					{
						FSType:    "ext4",
						ClaimSize: "10Gi",
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
					{
						FSType:    "xfs",
						ClaimSize: "10Gi",
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
		}
		test := testsuites.DynamicallyProvisionedCmdVolumeTest{
			CSIDriver:              testDriver,
			Pods:                   pods,
			StorageClassParameters: map[string]string{"skuName": "StandardSSD_LRS"},
		}
		if isAzureStackCloud {
			test.StorageClassParameters = map[string]string{"skuName": "Standard_LRS"}
		}
		if !isUsingInTreeVolumePlugin && supportsZRS {
			test.StorageClassParameters = map[string]string{"skuName": "StandardSSD_ZRS"}
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create a raw block volume and a filesystem volume on demand and bind to the same pod [kubernetes.io/azure-disk] [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		skipIfTestingInWindowsCluster()

		pods := []testsuites.PodDetails{
			{
				Cmd: `set -eu
					test -b /dev/xvda
					printf 'mixed-block-marker' | dd of=/dev/xvda bs=4096 conv=fsync
					echo 'hello world' > /mnt/test-1/data
					sync`,
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						FSType:    "ext4",
						ClaimSize: "10Gi",
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
					{
						FSType:       "ext4",
						MountOptions: []string{"rw"},
						ClaimSize:    "10Gi",
						VolumeMode:   testsuites.Block,
						VolumeDevice: testsuites.VolumeDeviceDetails{
							NameGenerate: "test-block-volume-",
							DevicePath:   "/dev/xvda",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
			},
		}
		parameters := map[string]string{"skuName": "Premium_LRS"}
		if !isUsingInTreeVolumePlugin && supportsZRS {
			parameters["skuName"] = "StandardSSD_ZRS"
		}
		testsuites.VerifyMixedVolumePersistence(ctx, cs, ns, testDriver, pods[0], parameters)
	})

	ginkgo.It("should create a pod, write and read to it, take a volume snapshot, and create another pod from the snapshot [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()
		skipIfTestingInWindowsCluster()

		pod := testsuites.PodDetails{
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
			Cmd:          convertToPowershellorCmdCommandIfNecessary("echo 'hello world' > /mnt/test-1/data"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					FSType:    getFSType(isWindowsCluster),
					ClaimSize: "10Gi",
					VolumeMount: testsuites.VolumeMountDetails{
						NameGenerate:      "test-volume-",
						MountPathGenerate: "/mnt/test-",
					},
					VolumeAccessMode: v1.ReadWriteOnce,
				},
			}, isMultiZone),
		}
		podWithSnapshot := testsuites.PodDetails{
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
			Cmd:          convertToPowershellorCmdCommandIfNecessary("grep 'hello world' /mnt/test-1/data"),
		}
		test := testsuites.DynamicallyProvisionedVolumeSnapshotTest{
			CSIDriver:              testDriver,
			Pod:                    pod,
			ShouldOverwrite:        false,
			IsWindowsHPCDeployment: isWindowsHPCDeployment,
			PodWithSnapshot:        podWithSnapshot,
			StorageClassParameters: map[string]string{"skuName": "StandardSSD_LRS"},
			SnapshotStorageClassParameters: map[string]string{
				"incremental": "false", "dataAccessAuthMode": "AzureActiveDirectory",
			},
		}
		if isAzureStackCloud {
			test.StorageClassParameters = map[string]string{"skuName": "Standard_LRS"}
		}
		if !isUsingInTreeVolumePlugin && supportsZRS {
			test.StorageClassParameters = map[string]string{"skuName": "StandardSSD_ZRS"}
		}
		test.Run(ctx, cs, snapshotrcs, ns)
	})

	ginkgo.It("should create a pod, write to its pv, take a volume snapshot with xfs fs, overwrite data in original pv, create another pod from the snapshot, and read unaltered original data from original pv[disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()
		skipIfTestingInWindowsCluster()

		fsType := "xfs"
		if isWindowsCluster {
			fsType = "ntfs"
		}

		pod := testsuites.PodDetails{
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
			Cmd:          convertToPowershellorCmdCommandIfNecessary("echo 'hello world' > /mnt/test-1/data"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					FSType:    fsType,
					ClaimSize: "10Gi",
					VolumeMount: testsuites.VolumeMountDetails{
						NameGenerate:      "test-volume-",
						MountPathGenerate: "/mnt/test-",
					},
					VolumeAccessMode: v1.ReadWriteOnce,
				},
			}, isMultiZone),
		}

		podOverwrite := testsuites.PodDetails{
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
			Cmd:          convertToPowershellorCmdCommandIfNecessary("echo 'overwrite' > /mnt/test-1/data; sleep 3600"),
		}

		podWithSnapshot := testsuites.PodDetails{
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
			Cmd:          convertToPowershellorCmdCommandIfNecessary("grep 'hello world' /mnt/test-1/data"),
		}

		test := testsuites.DynamicallyProvisionedVolumeSnapshotTest{
			CSIDriver:              testDriver,
			Pod:                    pod,
			ShouldOverwrite:        true,
			PodOverwrite:           podOverwrite,
			PodWithSnapshot:        podWithSnapshot,
			StorageClassParameters: map[string]string{"skuName": "StandardSSD_LRS"},
			SnapshotStorageClassParameters: map[string]string{
				"incremental": "true", "dataAccessAuthMode": "None",
			},
		}
		if isAzureStackCloud {
			test.StorageClassParameters = map[string]string{"skuName": "Standard_LRS"}
		}
		test.Run(ctx, cs, snapshotrcs, ns)
	})

	//nolint:dupl
	ginkgo.It("should verify cross-region snapshot and restore provisioning for a 10Gi disk [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		t.runCrossRegionRestore(ctx, cs, snapshotrcs, ns, testDriver, isMultiZone, "10Gi", false)
	})

	//nolint:dupl
	ginkgo.It("should verify cross-region snapshot and restore provisioning for a 100Gi disk [disk.csi.azure.com]", func(ctx ginkgo.SpecContext) {
		t.runCrossRegionRestore(ctx, cs, snapshotrcs, ns, testDriver, isMultiZone, "100Gi", false)
	})
	for _, size := range []string{"10Gi", "100Gi"} {
		ginkgo.It(fmt.Sprintf("should verify the restored data checksum in the destination region for a %s disk [disk.csi.azure.com]", size), func(ctx ginkgo.SpecContext) {
			t.runCrossRegionRestore(ctx, cs, snapshotrcs, ns, testDriver, isMultiZone, size, true)
		})
	}
	ginkgo.It("should create a pod with multiple volumes [kubernetes.io/azure-disk] [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		volumes := []testsuites.VolumeDetails{}
		var writes, reads []string
		for i := 1; i <= 3; i++ {
			volume := testsuites.VolumeDetails{
				ClaimSize: "10Gi",
				VolumeMount: testsuites.VolumeMountDetails{
					NameGenerate:      "test-volume-",
					MountPathGenerate: "/mnt/test-",
				},
				VolumeAccessMode: v1.ReadWriteOnce,
			}
			volumes = append(volumes, volume)
			if isWindowsCluster {
				writes = append(writes, fmt.Sprintf("Set-Content -Path C:\\mnt\\test-%d\\data.txt -Value 'volume-%d' -ErrorAction Stop", i, i))
				reads = append(reads, fmt.Sprintf("if ((Get-Content -Path C:\\mnt\\test-%d\\data.txt -Raw -ErrorAction Stop).Trim() -ne 'volume-%d') { throw 'Data mismatch on volume %d' }", i, i, i))
			} else {
				writes = append(writes, fmt.Sprintf("echo 'volume-%d' > /mnt/test-%d/data", i, i))
				reads = append(reads, fmt.Sprintf("test \"$(cat /mnt/test-%d/data)\" = 'volume-%d'", i, i))
			}
		}
		command := strings.Join(append(writes, reads...), " && ")
		if isWindowsCluster {
			command = strings.Join(append(writes, reads...), "; ")
		}

		pods := []testsuites.PodDetails{
			{
				Cmd:          command,
				Volumes:      t.normalizeVolumes(volumes, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
		}
		test := testsuites.DynamicallyProvisionedPodWithMultiplePVsTest{
			CSIDriver: testDriver,
			Pods:      pods,
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create a volume on demand and resize it [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()
		volume := testsuites.VolumeDetails{
			ClaimSize: "10Gi",
			VolumeMount: testsuites.VolumeMountDetails{
				NameGenerate:      "test-volume-",
				MountPathGenerate: "/mnt/test-",
			},
			VolumeAccessMode: v1.ReadWriteOnce,
		}
		pod := testsuites.PodDetails{
			Cmd: convertToPowershellorCmdCommandIfNecessary("while true; do echo $(date -u) >> /mnt/test-1/data; sleep 3600; done"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					ClaimSize: volume.ClaimSize,
					MountOptions: []string{
						"barrier=1",
						"acl",
					},
					VolumeMount:      volume.VolumeMount,
					VolumeAccessMode: v1.ReadWriteOnce,
				},
			}, isMultiZone),
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
			UseCMD:       false,
		}

		test := testsuites.DynamicallyProvisionedResizeVolumeTest{
			CSIDriver:              testDriver,
			Pod:                    pod,
			ResizeOffline:          true,
			StorageClassParameters: map[string]string{"skuName": "Standard_LRS"},
		}
		if supportsZRS && !isAzureStackCloud {
			test.StorageClassParameters["skuName"] = "StandardSSD_ZRS"
			if !isWindowsCluster {
				test.StorageClassParameters["fsType"] = "btrfs"
				test.Pod.Volumes[0].MountOptions = nil
			}
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create a volume on demand and dynamically resize it without detaching [disk.csi.azure.com] ", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()

		//Subscription must be registered for LiveResize
		volume := testsuites.VolumeDetails{
			ClaimSize: "10Gi",
			VolumeMount: testsuites.VolumeMountDetails{
				NameGenerate:      "test-volume-",
				MountPathGenerate: "/mnt/test-",
			},
			VolumeAccessMode: v1.ReadWriteOnce,
		}
		pod := testsuites.PodDetails{
			Cmd: convertToPowershellorCmdCommandIfNecessary("while true; do echo $(date -u) >> /mnt/test-1/data; sleep 3600; done"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					ClaimSize: volume.ClaimSize,
					MountOptions: []string{
						"barrier=1",
						"acl",
					},
					VolumeMount:      volume.VolumeMount,
					VolumeAccessMode: v1.ReadWriteOnce,
				},
			}, isMultiZone),
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
			UseCMD:       false,
		}

		test := testsuites.DynamicallyProvisionedResizeVolumeTest{
			CSIDriver:              testDriver,
			Pod:                    pod,
			ResizeOffline:          false,
			StorageClassParameters: map[string]string{"skuName": "Standard_LRS"},
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create a block volume on demand and dynamically resize it without detaching [disk.csi.azure.com] ", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()
		skipIfTestingInWindowsCluster()

		// Subscription must be registered for LiveResize.
		volume := testsuites.VolumeDetails{
			ClaimSize: "10Gi",
			VolumeMount: testsuites.VolumeMountDetails{
				NameGenerate:      "test-volume-",
				MountPathGenerate: "/dev/test-disk-",
			},
			VolumeAccessMode: v1.ReadWriteOnce,
			VolumeMode:       testsuites.Block,
		}
		pod := testsuites.PodDetails{
			Cmd:     "while true; do sleep 3600; done",
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{volume}, isMultiZone),
		}

		test := testsuites.DynamicallyProvisionedResizeVolumeTest{
			CSIDriver:              testDriver,
			Pod:                    pod,
			ResizeOffline:          false,
			StorageClassParameters: map[string]string{"skuName": "Standard_LRS"},
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create a volume azuredisk with tag [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()
		skipIfTestingInWindowsCluster()

		pods := []testsuites.PodDetails{
			{
				Cmd: convertToPowershellorCmdCommandIfNecessary("while true; do echo $(date -u) >> /mnt/test-1/data; sleep 3600; done"),
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						ClaimSize: "10Gi",
						MountOptions: []string{
							"barrier=1",
							"acl",
						},
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
		}
		tags := "disk=test"
		test := testsuites.DynamicallyProvisionedAzureDiskWithTag{
			CSIDriver:              testDriver,
			Pods:                   pods,
			StorageClassParameters: map[string]string{"skuName": "Standard_LRS", "tags": tags},
			Tags:                   tags,
		}
		if !isUsingInTreeVolumePlugin && supportsZRS {
			test.StorageClassParameters = map[string]string{"skuName": "StandardSSD_ZRS", "tags": tags}
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should detach disk after pod deleted [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		pods := []testsuites.PodDetails{
			{
				Cmd: convertToPowershellorCmdCommandIfNecessary("while true; do echo $(date -u) >> /mnt/test-1/data; sleep 3600; done"),
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						ClaimSize: "10Gi",
						MountOptions: []string{
							"barrier=1",
							"acl",
						},
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
		}
		test := testsuites.DynamicallyProvisionedAzureDiskDetach{
			CSIDriver:              testDriver,
			Pods:                   pods,
			StorageClassParameters: map[string]string{"skuName": "Standard_LRS"},
		}
		if !isUsingInTreeVolumePlugin && supportsZRS {
			test.StorageClassParameters = map[string]string{"skuName": "StandardSSD_ZRS"}
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should create a statefulset object, write and read to it, delete the pod and write and read to it again [kubernetes.io/azure-disk] [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		pod := testsuites.PodDetails{
			Cmd: convertToPowershellorCmdCommandIfNecessary("echo 'hello world' >> /mnt/test-1/data && while true; do sleep 3600; done"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					FSType:    "ext3",
					ClaimSize: "10Gi",
					VolumeMount: testsuites.VolumeMountDetails{
						NameGenerate:      "pvc",
						MountPathGenerate: "/mnt/test-",
					},
					VolumeAccessMode: v1.ReadWriteOnce,
				},
			}, isMultiZone),
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
			UseCMD:       false,
		}

		podCheckCmd := []string{"cat", "/mnt/test-1/data"}
		expectedString := "hello world\n"
		if isWindowsCluster {
			podCheckCmd = []string{"cmd", "/c", "type C:\\mnt\\test-1\\data.txt"}
			expectedString = "hello world\r\n"
		}
		test := testsuites.DynamicallyProvisionedStatefulSetTest{
			CSIDriver: testDriver,
			Pod:       pod,
			PodCheck: &testsuites.PodExecCheck{
				Cmd:            podCheckCmd,
				ExpectedString: expectedString, // pod will be restarted so expect to see 2 instances of string
			},
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("Should test pod failover with cordoning a node", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()
		skipIfTestingInWindowsCluster()
		if isMultiZone {
			ginkgo.Skip("test case does not apply to multi az case")
		}

		volume := testsuites.VolumeDetails{
			ClaimSize: "10Gi",
			VolumeMount: testsuites.VolumeMountDetails{
				NameGenerate:      "test-volume-",
				MountPathGenerate: "/mnt/test-",
			},
			VolumeAccessMode: v1.ReadWriteOnce,
		}
		pod := testsuites.PodDetails{
			Cmd: convertToPowershellorCmdCommandIfNecessary("echo 'hello world' >> /mnt/test-1/data && while true; do sleep 3600; done"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					ClaimSize: volume.ClaimSize,
					MountOptions: []string{
						"barrier=1",
						"acl",
					},
					VolumeMount:      volume.VolumeMount,
					VolumeAccessMode: volume.VolumeAccessMode,
				},
			}, false),
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
			UseCMD:       false,
		}
		podCheckCmd := []string{"cat", "/mnt/test-1/data"}
		expectedString := "hello world\n"
		if isWindowsCluster {
			podCheckCmd = []string{"cmd", "/c", "type C:\\mnt\\test-1\\data.txt"}
			expectedString = "hello world\r\n"
		}

		storageClassParameters := map[string]string{"skuName": "StandardSSD_LRS"}

		test := testsuites.PodFailover{
			CSIDriver: testDriver,
			Pod:       pod,
			Volume:    volume,
			PodCheck: &testsuites.PodExecCheck{
				Cmd:            podCheckCmd,
				ExpectedString: expectedString, // pod will be restarted so expect to see 2 instances of string
			},
			StorageClassParameters: storageClassParameters,
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should move a ZRS workload to a different availability zone", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()
		skipIfNotZRSSupported()
		skipIfTestingInWindowsCluster()

		volume := testsuites.VolumeDetails{
			ClaimSize: "10Gi",
			VolumeMount: testsuites.VolumeMountDetails{
				NameGenerate:      "test-volume-",
				MountPathGenerate: "/mnt/test-",
			},
			VolumeAccessMode: v1.ReadWriteOnce,
		}
		pod := testsuites.PodDetails{
			Cmd: convertToPowershellorCmdCommandIfNecessary("echo 'hello world' >> /mnt/test-1/data && while true; do sleep 3600; done"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					ClaimSize: volume.ClaimSize,
					MountOptions: []string{
						"barrier=1",
						"acl",
					},
					VolumeMount:      volume.VolumeMount,
					VolumeAccessMode: volume.VolumeAccessMode,
				},
			}, false),
			IsWindows:    isWindowsCluster,
			WinServerVer: winServerVer,
			UseCMD:       false,
		}
		podCheckCmd := []string{"cat", "/mnt/test-1/data"}
		expectedString := "hello world\n"
		if isWindowsCluster {
			podCheckCmd = []string{"cmd", "/c", "type C:\\mnt\\test-1\\data.txt"}
			expectedString = "hello world\r\n"
		}

		storageClassParameters := map[string]string{"skuName": "StandardSSD_ZRS"}

		test := testsuites.PodFailover{
			CrossZone: true,
			CSIDriver: testDriver,
			Pod:       pod,
			Volume:    volume,
			PodCheck: &testsuites.PodExecCheck{
				Cmd:            podCheckCmd,
				ExpectedString: expectedString, // pod will be restarted so expect to see 2 instances of string
			},
			StorageClassParameters: storageClassParameters,
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should succeed when attaching a shared block volume to multiple pods [disk.csi.azure.com][shared disk]", func(ctx ginkgo.SpecContext) {
		ginkgo.Skip("skip this test")
		skipIfUsingInTreeVolumePlugin()
		skipIfOnAzureStackCloud()
		skipIfTestingInWindowsCluster()
		if isMultiZone {
			skipIfNotZRSSupported()
			if isCapzTest {
				ginkgo.Skip("skip shared disk multi zone test on capz cluster")
			}
		}

		pod := testsuites.PodDetails{
			Cmd: convertToPowershellorCmdCommandIfNecessary("while true; do sleep 5; done"),
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
				{
					ClaimSize: "10Gi",
					VolumeMount: testsuites.VolumeMountDetails{
						NameGenerate:      "test-shared-volume-",
						MountPathGenerate: "/dev/shared-",
					},
					VolumeMode:       testsuites.Block,
					VolumeAccessMode: v1.ReadWriteMany,
				},
			}, isMultiZone),
			UseCMD:          false,
			IsWindows:       isWindowsCluster,
			WinServerVer:    winServerVer,
			UseAntiAffinity: isMultiZone,
			ReplicaCount:    2,
		}

		storageClassParameters := map[string]string{
			"skuname":     "StandardSSD_LRS",
			"maxshares":   "2",
			"cachingmode": "None",
		}
		if supportsZRS {
			storageClassParameters["skuname"] = "StandardSSD_ZRS"
		}

		podCheck := &testsuites.PodExecCheck{
			ExpectedString: "VOLUME ATTACHED",
		}
		if !isWindowsCluster {
			podCheck.Cmd = []string{
				"sh",
				"-c",
				"(stat /dev/shared-1 > /dev/null) && echo \"VOLUME ATTACHED\"",
			}
		} else {
			podCheck.Cmd = []string{
				"powershell",
				"-NoLogo",
				"-Command",
				"if (Test-Path c:\\dev\\shared-1) { \"VOLUME ATTACHED\" | Out-Host }",
			}
		}

		test := testsuites.DynamicallyProvisionedSharedDiskTester{
			CSIDriver:              testDriver,
			Pod:                    pod,
			PodCheck:               podCheck,
			StorageClassParameters: storageClassParameters,
		}
		test.Run(ctx, cs, ns)
	})

	ginkgo.It("should succeed with advanced perfProfile [disk.csi.azure.com] [Windows]", func(ctx ginkgo.SpecContext) {
		skipIfUsingInTreeVolumePlugin()
		skipIfOnAzureStackCloud()
		skipIfTestingInWindowsCluster()
		const readAheadKiB = "768"
		pods := []testsuites.PodDetails{
			{
				Cmd: `set -e
echo 'hello world' > /mnt/test-1/data
grep 'hello world' /mnt/test-1/data
device=$(awk '$5 == "/mnt/test-1" { print $3; exit }' /proc/self/mountinfo)
[ -n "$device" ] || { echo "No block device found for /mnt/test-1"; exit 1; }
devicePath=$(readlink -f "/sys/dev/block/$device")
if [ -f "$devicePath/partition" ]; then devicePath=${devicePath%/*}; fi
actual=$(cat "$devicePath/queue/read_ahead_kb")
echo "read_ahead_kb=$actual; expected ` + readAheadKiB + `"
[ "$actual" = "` + readAheadKiB + `" ]`,
				Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{
					{
						ClaimSize: "10Gi",
						MountOptions: []string{
							"barrier=1",
							"acl",
						},
						VolumeMount: testsuites.VolumeMountDetails{
							NameGenerate:      "test-volume-",
							MountPathGenerate: "/mnt/test-",
						},
						VolumeAccessMode: v1.ReadWriteOnce,
					},
				}, isMultiZone),
				IsWindows:    isWindowsCluster,
				WinServerVer: winServerVer,
			},
		}
		test := testsuites.DynamicallyProvisionedCmdVolumeTest{
			CSIDriver: testDriver,
			Pods:      pods,
			StorageClassParameters: map[string]string{
				"skuname":                             "StandardSSD_LRS",
				"perfProfile":                         "advanced",
				"device-setting/queue/max_sectors_kb": "211",
				"device-setting/queue/scheduler":      "none",
				"device-setting/device/queue_depth":   "17",
				"device-setting/queue/nr_requests":    "44",
				"device-setting/queue/read_ahead_kb":  readAheadKiB,
				"device-setting/queue/wbt_lat_usec":   "0",
				"device-setting/queue/rotational":     "0",
			},
		}

		test.Run(ctx, cs, ns)
	})

	if !isMultiZone {
		ginkgo.It("should enforce the advertised CSI attachment limit and schedule after a slot is freed [disk.csi.azure.com]", ginkgo.Serial, func(ctx ginkgo.SpecContext) {
			skipIfTestingInWindowsCluster()
			skipIfOnAzureStackCloud()
			skipIfUsingInTreeVolumePlugin()
			testsuites.VerifyAttachmentLimit(ctx, cs, ns, testDriver)
		})
	}
}

// Normalize volumes by adding allowed topology values and WaitForFirstConsumer binding mode if we are testing in a multi-az cluster
func (t *dynamicProvisioningTestSuite) runCrossRegionRestore(ctx ginkgo.SpecContext, client clientset.Interface, snapshots restclientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, isMultiZone bool, size string, verifyDestination bool) {
	skipIfUsingInTreeVolumePlugin()
	skipIfTestingInWindowsCluster()
	skipIfOnAzureStackCloud()
	target := "westus2"
	if location == target {
		target = "westeurope"
	}
	test := testsuites.DynamicallyProvisionedVolumeSnapshotCrossRegionTest{
		CSIDriver: csiDriver,
		Pod: testsuites.PodDetails{
			Cmd: "echo 'hello world' > /mnt/test-1/data",
			Volumes: t.normalizeVolumes([]testsuites.VolumeDetails{{
				FSType:    getFSType(false),
				ClaimSize: size,
				VolumeMount: testsuites.VolumeMountDetails{
					NameGenerate:      "test-volume-",
					MountPathGenerate: "/mnt/test-",
				},
				VolumeAccessMode: v1.ReadWriteOnce,
			}}, isMultiZone),
		},
		PodWithSnapshot:                testsuites.PodDetails{Cmd: "grep -qx 'hello world' /mnt/test-1/data"},
		StorageClassParameters:         map[string]string{"skuName": "StandardSSD_LRS"},
		SnapshotStorageClassParameters: map[string]string{"incremental": "true", "dataAccessAuthMode": "AzureActiveDirectory", "location": target},
	}
	if size == "100Gi" {
		test.SnapshotStorageClassParameters["tags"] = "environment=test,owner=e2e"
		test.SnapshotStorageClassParameters["userAgent"] = "azuredisk-csi-driver-e2e"
	}
	test.Run(ctx, client, snapshots, ns, verifyDestination)
}

func (t *dynamicProvisioningTestSuite) normalizeVolumes(volumes []testsuites.VolumeDetails, isMultiZone bool) []testsuites.VolumeDetails {
	for i := range volumes {
		volumes[i] = t.normalizeVolume(volumes[i], isMultiZone)
	}
	return volumes
}

func (t *dynamicProvisioningTestSuite) normalizeVolume(volume testsuites.VolumeDetails, isMultiZone bool) testsuites.VolumeDetails {
	if isWindowsCluster && volume.FSType != "" && volume.VolumeMode != testsuites.Block {
		volume.FSType = getFSType(true)
	}
	driverName := os.Getenv(driver.AzureDriverNameVar)
	switch driverName {
	case "kubernetes.io/azure-disk":
		volumeBindingMode := storagev1.VolumeBindingWaitForFirstConsumer
		volume.VolumeBindingMode = &volumeBindingMode
	case "", consts.DefaultDriverName:
		if !isMultiZone {
			return volume
		}
		volume.AllowedTopologyValues = t.allowedTopologyValues
		volumeBindingMode := storagev1.VolumeBindingWaitForFirstConsumer
		volume.VolumeBindingMode = &volumeBindingMode
	}

	return volume
}

func restClient(group string, version string) (restclientset.Interface, error) {
	config, err := framework.LoadConfig()
	if err != nil {
		ginkgo.Fail(fmt.Sprintf("could not load config: %v", err))
	}
	gv := schema.GroupVersion{Group: group, Version: version}
	config.GroupVersion = &gv
	config.APIPath = "/apis"
	config.NegotiatedSerializer = serializer.WithoutConversionCodecFactory{CodecFactory: serializer.NewCodecFactory(runtime.NewScheme())}
	return restclientset.RESTClientFor(config)
}
