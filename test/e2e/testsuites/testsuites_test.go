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
	"errors"
	"maps"
	"net/http"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/diskclient/mock_diskclient"

	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

func TestAttachmentLimitRejection(t *testing.T) {
	const reason = "exceed max volume count"
	for _, tt := range []struct {
		name    string
		status  v1.ConditionStatus
		reason  string
		message string
		want    bool
	}{
		{"limit", v1.ConditionFalse, v1.PodReasonUnschedulable, "1 node(s) exceed max volume count", true},
		{"other scheduler predicate", v1.ConditionFalse, v1.PodReasonUnschedulable, "1 node(s) didn't match Pod's node affinity/selector", false},
		{"scheduler error", v1.ConditionFalse, "SchedulerError", reason, false},
		{"scheduled", v1.ConditionTrue, v1.PodReasonUnschedulable, reason, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := &v1.Pod{Status: v1.PodStatus{Conditions: []v1.PodCondition{{
				Type: v1.PodScheduled, Status: tt.status, Reason: tt.reason, Message: tt.message,
			}}}}
			if got := hasSchedulingRejection(pod, reason); got != tt.want {
				t.Fatalf("volume limit rejection = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCleanupUnboundClaim(t *testing.T) {
	ns := &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test"}}
	pvc := &v1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "unbound", Namespace: ns.Name}}
	client := fake.NewSimpleClientset(pvc)
	claim := &TestPersistentVolumeClaim{client: client, namespace: ns, persistentVolumeClaim: pvc}
	claim.Cleanup(t.Context())
	for _, action := range client.Actions() {
		if action.GetResource().Resource != "persistentvolumeclaims" {
			t.Fatalf("unbound claim cleanup touched %s", action.GetResource().Resource)
		}
	}
	if _, err := client.CoreV1().PersistentVolumeClaims(ns.Name).Get(t.Context(), pvc.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("cleanup did not remove the unbound claim: %v", err)
	}
	claim.Cleanup(t.Context()) // An already deleted claim is also safe to clean up.
}

func TestWaitForAzureDiskDeletion(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			disks := mock_diskclient.NewMockInterface(gomock.NewController(t))
			response := &azcore.ResponseError{StatusCode: status}
			disks.EXPECT().Get(gomock.Any(), "group", "disk").Return(nil, response)
			err := waitForAzureDiskDeletion(t.Context(), disks, "group", "disk")
			if status == http.StatusNotFound && err != nil {
				t.Fatalf("disk absence should pass: %v", err)
			}
			if status == http.StatusForbidden && !errors.Is(err, response) {
				t.Fatalf("permission failure must not count as disk absence: %v", err)
			}
		})
	}
}

func TestDestinationRestoreVolumes(t *testing.T) {
	const namespace = "azuredisk-restore-test"
	const diskID = "/subscriptions/test/resourceGroups/group/providers/Microsoft.Compute/disks/restored"
	pv, claim := destinationRestoreVolumes(driver.InitAzureDiskDriver(), VolumeDetails{FSType: "xfs", ClaimSize: "10Gi"}, diskID, namespace)
	if pv.Spec.CSI.VolumeHandle != diskID || pv.Spec.CSI.FSType != "xfs" || !pv.Spec.CSI.ReadOnly || pv.Spec.PersistentVolumeReclaimPolicy != v1.PersistentVolumeReclaimRetain {
		t.Fatalf("destination PV must retain and import only the supplied disk read-only: %+v", pv.Spec)
	}
	if pv.Namespace != "" || claim.Spec.VolumeName != pv.Name || pv.Spec.ClaimRef.Name != claim.Name || pv.Spec.ClaimRef.Namespace != claim.Namespace {
		t.Fatalf("destination volumes are not prebound: claim ref=%+v, PVC=%+v", pv.Spec.ClaimRef, claim)
	}
	if claim.Spec.StorageClassName == nil || ptr.Deref(claim.Spec.StorageClassName, "") != "" || claim.Spec.DataSource != nil {
		t.Fatalf("destination claim must not trigger dynamic provisioning: %+v", claim.Spec)
	}
}

func TestGeneratePVCAccessMode(t *testing.T) {
	const unsupported v1.PersistentVolumeAccessMode = "unsupported"
	for _, mode := range []v1.PersistentVolumeAccessMode{"", unsupported, v1.ReadWriteOnce, v1.ReadWriteOncePod, v1.ReadOnlyMany, v1.ReadWriteMany} {
		want := mode
		if mode == "" || mode == unsupported {
			want = v1.ReadWriteOnce
		}
		pvc := generatePVC("test", "test-sc", "pvc", "10Gi", v1.PersistentVolumeFilesystem, mode, nil)
		if got := pvc.Spec.AccessModes; len(got) != 1 || got[0] != want {
			t.Errorf("access mode %q: claim has %v, want [%s]", mode, got, want)
		}
	}
}

func TestNewTestStatefulsetVolumeMode(t *testing.T) {
	const path = "/dev/test-disk-1"
	for _, mode := range []v1.PersistentVolumeMode{v1.PersistentVolumeBlock, v1.PersistentVolumeFilesystem} {
		t.Run(string(mode), func(t *testing.T) {
			pvc := generatePVC("test", "test-sc", "pvc", "10Gi", mode, v1.ReadWriteOnce, nil)
			sts := NewTestStatefulset(nil, nil, "sleep 3600", pvc, "pvc", path, true, false, false, "")
			spec := sts.statefulset.Spec
			if got := spec.VolumeClaimTemplates[0].Spec.VolumeMode; got == nil || *got != mode {
				t.Fatalf("claim volume mode = %v, want %s", got, mode)
			}
			container := spec.Template.Spec.Containers[0]
			if mode == v1.PersistentVolumeBlock {
				if len(container.VolumeMounts) != 0 || len(container.VolumeDevices) != 1 || container.VolumeDevices[0] != (v1.VolumeDevice{Name: pvc.Name, DevicePath: path}) {
					t.Fatalf("want raw device only, got mounts %v and devices %v", container.VolumeMounts, container.VolumeDevices)
				}
			} else if len(container.VolumeDevices) != 0 || len(container.VolumeMounts) != 1 || container.VolumeMounts[0].Name != pvc.Name || container.VolumeMounts[0].MountPath != path || !container.VolumeMounts[0].ReadOnly {
				t.Fatalf("want read-only filesystem mount only, got mounts %v and devices %v", container.VolumeMounts, container.VolumeDevices)
			}
		})
	}
}

func TestDynamicStorageClassFilesystem(t *testing.T) {
	for _, tt := range []struct {
		name, fixture string
		mode          VolumeMode
		input, want   map[string]string
		wantErr       bool
	}{
		{name: "fixture only", fixture: "XFS", want: map[string]string{"fsType": "xfs"}},
		{name: "driver default", input: map[string]string{"skuName": "Standard_LRS"}, want: map[string]string{"skuName": "Standard_LRS"}},
		{name: "parameter only", input: map[string]string{"FSType": "ext3"}, want: map[string]string{"fsType": "ext3"}},
		{name: "matching CSI parameter", fixture: "xfs", input: map[string]string{"csi.storage.k8s.io/fstype": "XFS"}, want: map[string]string{"csi.storage.k8s.io/fstype": "xfs"}},
		{name: "conflicting fixture", fixture: "ext3", input: map[string]string{"fsType": "xfs"}, wantErr: true},
		{name: "conflicting aliases", input: map[string]string{"fsType": "xfs", "csi.storage.k8s.io/fstype": "ext3"}, wantErr: true},
		{name: "raw block", mode: Block, fixture: "ext4", input: map[string]string{"fsType": "xfs", "csi.storage.k8s.io/fstype": "ext3", "skuName": "Standard_LRS"}, want: map[string]string{"skuName": "Standard_LRS"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			volume := VolumeDetails{FSType: tt.fixture, VolumeMode: tt.mode}
			original := maps.Clone(tt.input)
			got, err := volume.dynamicStorageClassParameters(tt.input)
			if (err != nil) != tt.wantErr || !maps.Equal(got, tt.want) {
				t.Fatalf("got (%v, %v), want (%v, error=%v)", got, err, tt.want, tt.wantErr)
			}
			if !maps.Equal(tt.input, original) {
				t.Fatalf("caller parameters changed: got %v, want %v", tt.input, original)
			}
		})
	}
}

func TestValidateReusedStorageClassFilesystem(t *testing.T) {
	volume := VolumeDetails{FSType: "xfs"}
	for _, tt := range []struct {
		name       string
		parameters map[string]string
		wantErr    bool
	}{
		{name: "matches", parameters: map[string]string{"fsType": "XFS"}},
		{name: "missing", wantErr: true},
		{name: "different", parameters: map[string]string{"fsType": "ext4"}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sc := &storagev1.StorageClass{Parameters: maps.Clone(tt.parameters)}
			err := volume.validateStorageClassFilesystem(sc, nil)
			if (err != nil) != tt.wantErr || !maps.Equal(sc.Parameters, tt.parameters) {
				t.Fatalf("reused class parameters = %v, error = %v; want unchanged %v, error=%v", sc.Parameters, err, tt.parameters, tt.wantErr)
			}
		})
	}
}

func TestParseResizeFilesystemCapacity(t *testing.T) {
	for _, tt := range []struct {
		name        string
		output      string
		windows     bool
		total, free int64
		wantErr     bool
	}{
		{name: "Linux KiB", output: "10485760 9437184\n", total: 10 << 30, free: 9 << 30},
		{name: "Windows bytes", output: "10737418240 9663676416\r\n", windows: true, total: 10 << 30, free: 9 << 30},
		{name: "full filesystem", output: "1024 0\n", total: 1 << 20},
		{name: "missing capacity", output: "10", wantErr: true},
		{name: "free exceeds total", output: "10 11", wantErr: true},
		{name: "KiB conversion overflows", output: "9223372036854775807 1", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			total, free, err := parseResizeFilesystemCapacity(tt.output, tt.windows)
			if (err != nil) != tt.wantErr || total != tt.total || free != tt.free {
				t.Fatalf("got (%d, %d, %v), want (%d, %d, error=%v)", total, free, err, tt.total, tt.free, tt.wantErr)
			}
		})
	}
}

func TestResizeStorageClassParameters(t *testing.T) {
	for _, tt := range []struct {
		name       string
		qadEnabled bool
		want       map[string]string
	}{
		{
			name: "explicit SKU and filesystem",
			want: map[string]string{"skuName": "StandardSSD_ZRS", "fsType": "btrfs"},
		},
		{
			name:       "QAD enabled, resize remains controller driven",
			qadEnabled: true,
			want:       map[string]string{"skuName": "StandardSSD_ZRS", "fsType": "btrfs", "attachMode": "ControllerDriven"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			original := map[string]string{"skuName": "StandardSSD_ZRS", "fsType": "btrfs"}
			resize := DynamicallyProvisionedResizeVolumeTest{StorageClassParameters: maps.Clone(original)}
			got := resize.storageClassParameters(tt.qadEnabled)
			if !maps.Equal(got, tt.want) {
				t.Fatalf("storageClassParameters() = %v, want %v", got, tt.want)
			}
			got["skuName"] = "Standard_LRS"
			if !maps.Equal(resize.StorageClassParameters, original) {
				t.Errorf("scenario parameters changed: got %v, want %v", resize.StorageClassParameters, original)
			}
		})
	}
}

func TestGetWinImageTag(t *testing.T) {
	for _, tt := range []struct {
		version string
		want    string
	}{
		{version: "", want: "ltsc2019"},
		{version: "windows-2019", want: "ltsc2019"},
		{version: "windows-2022", want: "ltsc2022"},
		{version: "windows-2025", want: "ltsc2025"},
	} {
		t.Run(tt.version, func(t *testing.T) {
			if got := getWinImageTag(tt.version); got != tt.want {
				t.Errorf("getWinImageTag(%q) = %q, want %q", tt.version, got, tt.want)
			}
		})
	}
}
