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
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	scale "k8s.io/api/autoscaling/v1"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
	"k8s.io/utils/ptr"

	consts "sigs.k8s.io/azuredisk-csi-driver/pkg/azureconstants"
	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
	volumehelper "sigs.k8s.io/azuredisk-csi-driver/pkg/util"
	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

// DynamicallyProvisionedResizeVolumeTest will provision required StorageClass(es), PVC(s)
// Waiting for the PV provisioner to resize the PV
// Testing if the PV is resized successfully.
type DynamicallyProvisionedResizeVolumeTest struct {
	CSIDriver              driver.DynamicPVTestDriver
	StorageClassParameters map[string]string
	Pod                    PodDetails
	ResizeOffline          bool
}

func (t *DynamicallyProvisionedResizeVolumeTest) storageClassParameters(qadEnabled bool) map[string]string {
	parameters := maps.Clone(t.StorageClassParameters)
	if parameters == nil {
		parameters = driver.GetParameters()
	}
	if qadEnabled {
		// Controller expansion is unsupported for QAD volumes.
		parameters["attachMode"] = consts.AttachModeControllerDriven
	}
	return parameters
}

func (t *DynamicallyProvisionedResizeVolumeTest) Run(ctx context.Context, client clientset.Interface, namespace *v1.Namespace) {
	expectedParameters := t.storageClassParameters(driver.QADEnabled())
	tStatefulSet, cleanup := t.Pod.SetupStatefulset(ctx, client, namespace, t.CSIDriver, maps.Clone(expectedParameters))
	// Defer must be called here for resources not get removed before using them
	for i := range cleanup {
		i := i
		defer cleanup[i](ctx)
	}

	ginkgo.By("deploying the statefulset")
	tStatefulSet.Create(ctx)

	ginkgo.By("checking that the pod for statefulset is running")
	tStatefulSet.WaitForPodReady(ctx)

	ginkgo.By("checking the StorageClass used by the resize workload")
	pvcName := fmt.Sprintf("pvc-%s-%d", tStatefulSet.statefulset.ObjectMeta.Name, 0)

	pvc, err := client.CoreV1().PersistentVolumeClaims(namespace.Name).Get(ctx, pvcName, metav1.GetOptions{})
	framework.ExpectNoError(err, "getting original PVC %s", pvcName)
	var devicePath string
	var originalDeviceBytes int64
	var mountPath string
	var originalFSBytes, originalFreeBytes int64
	if t.Pod.Volumes[0].VolumeMode == Block {
		ginkgo.By("checking the raw block device and writing pre-resize data")
		gomega.Expect(pvc.Spec.VolumeMode).NotTo(gomega.BeNil())
		gomega.Expect(*pvc.Spec.VolumeMode).To(gomega.Equal(v1.PersistentVolumeBlock))
		devices := tStatefulSet.statefulset.Spec.Template.Spec.Containers[0].VolumeDevices
		gomega.Expect(devices).To(gomega.HaveLen(1))
		devicePath = devices[0].DevicePath
		originalDeviceBytes, err = tStatefulSet.blockDeviceBytes(devicePath)
		framework.ExpectNoError(err, "reading initial capacity of %s", devicePath)
		requested := pvc.Spec.Resources.Requests[v1.ResourceStorage]
		gomega.Expect(originalDeviceBytes).To(gomega.BeNumerically(">=", requested.Value()))
		_, err = e2ekubectl.RunKubectl(namespace.Name, "exec", tStatefulSet.podName, "--", "sh", "-ec",
			`test -b "$1"
dd if=/dev/urandom of=/tmp/resize-marker bs=4096 count=1
dd if=/tmp/resize-marker of="$1" bs=4096 count=1 conv=fsync`, "sh", devicePath)
		framework.ExpectNoError(err, "writing pre-resize data to %s", devicePath)
	} else {
		ginkgo.By("writing a filesystem marker and recording capacity before resizing")
		mountPath = tStatefulSet.statefulset.Spec.Template.Spec.Containers[0].VolumeMounts[0].MountPath
		_, err := tStatefulSet.resizeFilesystemExec(t.Pod.IsWindows, mountPath, 30*time.Second,
			`printf '%s' 'azuredisk-resize-marker' > "$1/.resize-marker"; sync`,
			`[IO.File]::WriteAllText((Join-Path $mount '.resize-marker'), 'azuredisk-resize-marker')`)
		framework.ExpectNoError(err, "writing pre-resize data to %s", mountPath)
		originalFSBytes, originalFreeBytes, err = tStatefulSet.resizeFilesystemCapacity(t.Pod.IsWindows, mountPath)
		framework.ExpectNoError(err, "reading initial capacity at %s", mountPath)
	}
	gomega.Expect(pvc.Spec.StorageClassName).NotTo(gomega.BeNil())
	sc, err := client.StorageV1().StorageClasses().Get(ctx, *pvc.Spec.StorageClassName, metav1.GetOptions{})
	framework.ExpectNoError(err, "getting StorageClass for PVC %s", pvcName)
	for key, expected := range expectedParameters {
		gomega.Expect(sc.Parameters).To(gomega.HaveKeyWithValue(key, expected), "StorageClass %s", sc.Name)
	}

	ginkgo.By("checking the Azure disk SKU before resizing")
	pv, err := client.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
	framework.ExpectNoError(err, "getting PV for PVC %s", pvcName)
	volumeHandle := func(volume *v1.PersistentVolume) string {
		if volume.Spec.CSI != nil {
			return volume.Spec.CSI.VolumeHandle
		}
		if volume.Spec.AzureDisk != nil {
			return volume.Spec.AzureDisk.DataDiskURI
		}
		return ""
	}
	diskURI := volumeHandle(pv)
	_, resourceGroup, diskName, err := azureutils.GetInfoFromURI(diskURI)
	framework.ExpectNoError(err, "getting disk name from %q", diskURI)
	disksClient, err := baselineAzureClient().GetAzureDisksClient()
	framework.ExpectNoError(err, "getting Azure disks client")
	if sku := expectedParameters["skuName"]; sku != "" {
		disk, err := disksClient.Get(ctx, resourceGroup, diskName)
		framework.ExpectNoError(err, "getting Azure disk %s before resizing", diskURI)
		gomega.Expect(disk.SKU).NotTo(gomega.BeNil(), "Azure disk %s", diskURI)
		gomega.Expect(disk.SKU.Name).NotTo(gomega.BeNil(), "Azure disk %s", diskURI)
		gomega.Expect(string(*disk.SKU.Name)).To(gomega.Equal(sku), "Azure disk %s", diskURI)
	}

	if fsType := expectedParameters["fsType"]; fsType != "" && !t.Pod.IsWindows && (pvc.Spec.VolumeMode == nil || *pvc.Spec.VolumeMode == v1.PersistentVolumeFilesystem) {
		ginkgo.By("checking the requested filesystem on the workload's mount")
		// Match the exact mount point, not the filesystem of its parent directory.
		actual, err := e2ekubectl.RunKubectl(namespace.Name, "exec", tStatefulSet.podName, "--", "awk", "-v", "mount="+mountPath,
			mountFilesystemProgram, "/proc/self/mountinfo")
		framework.ExpectNoError(err, "inspecting mount %s in pod %s", mountPath, tStatefulSet.podName)
		gomega.Expect(strings.TrimSpace(actual)).To(gomega.Equal(fsType), "filesystem at %s in pod %s", mountPath, tStatefulSet.podName)
	}

	pods := client.CoreV1().Pods(namespace.Name)
	originalPod, err := pods.Get(ctx, tStatefulSet.podName, metav1.GetOptions{})
	framework.ExpectNoError(err, "getting the original resize pod")
	attachments := client.StorageV1().VolumeAttachments()
	list, err := attachments.List(ctx, metav1.ListOptions{})
	framework.ExpectNoError(err, "finding the attachment for PV %s", pv.Name)
	var originalAttachment *storagev1.VolumeAttachment
	for i := range list.Items {
		a := &list.Items[i]
		if a.Spec.Source.PersistentVolumeName != nil && *a.Spec.Source.PersistentVolumeName == pv.Name && a.Spec.NodeName == originalPod.Spec.NodeName {
			originalAttachment = a
			break
		}
	}
	gomega.Expect(originalAttachment).NotTo(gomega.BeNil(), "volume attachment for PV %s on node %s", pv.Name, originalPod.Spec.NodeName)
	gomega.Expect(originalAttachment.Status.Attached).To(gomega.BeTrue())
	gomega.Expect(originalAttachment.DeletionTimestamp).To(gomega.BeNil())

	// shortcut: samples Kubernetes state during resize; use a watch if between-sample changes must be detected.
	checkOnline := func(ctx context.Context) error {
		if t.ResizeOffline {
			return nil
		}
		pod, err := pods.Get(ctx, originalPod.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("getting original online resize pod: %w", err)
		}
		if pod.UID != originalPod.UID || pod.Spec.NodeName != originalPod.Spec.NodeName || pod.DeletionTimestamp != nil || pod.Status.Phase != v1.PodRunning {
			return fmt.Errorf("online resize did not keep pod %s running on %s", originalPod.Name, originalPod.Spec.NodeName)
		}
		if len(pod.Status.ContainerStatuses) != 1 || len(originalPod.Status.ContainerStatuses) != 1 ||
			pod.Status.ContainerStatuses[0].RestartCount != originalPod.Status.ContainerStatuses[0].RestartCount ||
			pod.Status.ContainerStatuses[0].State.Running == nil {
			return fmt.Errorf("online resize did not keep the workload container in pod %s running", originalPod.Name)
		}
		attachment, err := attachments.Get(ctx, originalAttachment.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("getting original online resize attachment: %w", err)
		}
		if attachment.UID != originalAttachment.UID || !attachment.Status.Attached || attachment.DeletionTimestamp != nil {
			return fmt.Errorf("online resize did not preserve attachment %s", originalAttachment.Name)
		}
		return nil
	}

	// Define a new scale for statefulset
	newScale := &scale.Scale{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tStatefulSet.statefulset.Name,
			Namespace: tStatefulSet.namespace.Name,
		},
		Spec: scale.ScaleSpec{
			Replicas: int32(0)}}

	if t.ResizeOffline {
		// Scale statefulset to 0
		_, err = client.AppsV1().StatefulSets(tStatefulSet.namespace.Name).UpdateScale(ctx, tStatefulSet.statefulset.Name, newScale, metav1.UpdateOptions{})
		framework.ExpectNoError(err)

		ginkgo.By("waiting for pod removal and confirmed disk detach before resizing")
		err = wait.PollUntilContextTimeout(ctx, 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
			if _, err := pods.Get(ctx, originalPod.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				return false, err
			}
			if _, err := attachments.Get(ctx, originalAttachment.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				return false, err
			}
			disk, err := disksClient.Get(ctx, resourceGroup, diskName)
			if err != nil {
				return false, err
			}
			return disk.Properties != nil && disk.Properties.DiskState != nil && *disk.Properties.DiskState == armcompute.DiskStateUnattached, nil
		})
		framework.ExpectNoError(err, "waiting for Azure disk %s to detach", diskURI)
	}

	ginkgo.By("resizing the pvc")
	claims := client.CoreV1().PersistentVolumeClaims(namespace.Name)
	claim, err := claims.Get(ctx, pvcName, metav1.GetOptions{})
	framework.ExpectNoError(err, "refreshing PVC %s before resizing", pvcName)
	gomega.Expect(claim.UID).To(gomega.Equal(pvc.UID), "PVC %s was replaced before resize", pvcName)
	newSize := claim.Spec.Resources.Requests[v1.ResourceStorage]
	newSize.Add(*resource.NewQuantity(volumehelper.GiBToBytes(10), resource.BinarySI))
	claim.Spec.Resources.Requests[v1.ResourceStorage] = newSize
	_, err = claims.Update(ctx, claim, metav1.UpdateOptions{})
	framework.ExpectNoError(err, "resizing PVC %s", pvcName)

	ginkgo.By("waiting for PV and Azure disk expansion")
	var newPvSize resource.Quantity
	err = wait.PollUntilContextTimeout(ctx, 10*time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
		if err := checkOnline(ctx); err != nil {
			return false, err
		}
		newPv, err := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if newPv.UID != pv.UID || !strings.EqualFold(volumeHandle(newPv), diskURI) {
			return false, fmt.Errorf("PV %s no longer references the original disk %s", pv.Name, diskURI)
		}
		newPvSize = newPv.Spec.Capacity["storage"]
		if !newSize.Equal(newPvSize) {
			return false, nil
		}
		disk, err := disksClient.Get(ctx, resourceGroup, diskName)
		if err != nil {
			return false, err
		}
		if disk.Properties == nil || disk.Properties.DiskSizeGB == nil {
			return false, fmt.Errorf("Azure disk %s has no reported size", diskURI)
		}
		if state := ptr.Deref(disk.Properties.DiskState, ""); !t.ResizeOffline && state != armcompute.DiskStateAttached {
			return false, fmt.Errorf("Azure disk %s was %q during online expansion, expected Attached", diskURI, state)
		}
		if volumehelper.GiBToBytes(int64(*disk.Properties.DiskSizeGB)) != newSize.Value() {
			return false, nil
		}
		if t.ResizeOffline {
			if state := ptr.Deref(disk.Properties.DiskState, ""); state != armcompute.DiskStateUnattached {
				return false, fmt.Errorf("Azure disk %s was %q at the expanded size, expected Unattached", diskURI, state)
			}
			if sku := expectedParameters["skuName"]; sku != "" && (disk.SKU == nil || string(ptr.Deref(disk.SKU.Name, "")) != sku) {
				return false, fmt.Errorf("Azure disk %s does not have the requested SKU %s after expansion: %+v", diskURI, sku, disk.SKU)
			}
		}
		return true, nil
	})
	framework.ExpectNoError(err, "waiting for PV %s and Azure disk to reach %s (last PV capacity %s)", pv.Name, newSize.String(), newPvSize.String())

	if t.ResizeOffline {
		// Scale the stateful set back to 1 pod
		newScale.Spec.Replicas = int32(1)

		_, err = client.AppsV1().StatefulSets(tStatefulSet.namespace.Name).UpdateScale(ctx, tStatefulSet.statefulset.Name, newScale, metav1.UpdateOptions{})
		framework.ExpectNoError(err)

		ginkgo.By("checking that the pod for statefulset is running")
		err = waitForStatefulSetComplete(ctx, client, namespace, tStatefulSet.statefulset)
		framework.ExpectNoError(err, "waiting for the resized StatefulSet to remount its disk")
		tStatefulSet.WaitForPodReady(ctx)

		ginkgo.By("confirming the resized disk reattaches to the replacement pod")
		replacement, err := pods.Get(ctx, originalPod.Name, metav1.GetOptions{})
		framework.ExpectNoError(err)
		gomega.Expect(replacement.UID).NotTo(gomega.Equal(originalPod.UID))
		framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 5*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
			list, err := attachments.List(ctx, metav1.ListOptions{})
			if err != nil {
				return false, err
			}
			for _, a := range list.Items {
				if ptr.Deref(a.Spec.Source.PersistentVolumeName, "") != pv.Name || a.Spec.NodeName != replacement.Spec.NodeName ||
					a.Spec.Attacher != originalAttachment.Spec.Attacher || a.UID == originalAttachment.UID ||
					a.DeletionTimestamp != nil || !a.Status.Attached {
					continue
				}
				disk, err := disksClient.Get(ctx, resourceGroup, diskName)
				if err != nil {
					return false, err
				}
				return disk.Properties != nil && ptr.Deref(disk.Properties.DiskState, "") == armcompute.DiskStateAttached, nil
			}
			return false, nil
		}), "waiting for a new attached VolumeAttachment for PV %s on node %s and Azure disk %s to be attached", pv.Name, replacement.Spec.NodeName, diskURI)
	}

	ginkgo.By("waiting for the PVC to report the expanded capacity")
	var observedPVCSize resource.Quantity
	err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
		if err := checkOnline(ctx); err != nil {
			return false, err
		}
		current, err := claims.Get(ctx, pvcName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if current.UID != pvc.UID || current.Spec.VolumeName != pv.Name {
			return false, fmt.Errorf("PVC %s or its bound volume changed during resize", pvcName)
		}
		observedPVCSize = current.Status.Capacity[v1.ResourceStorage]
		return observedPVCSize.Cmp(newSize) >= 0, nil
	})
	framework.ExpectNoError(err, "waiting for PVC %s status capacity %s (last observed %s)", pvcName, newSize.String(), observedPVCSize.String())

	if devicePath != "" {
		ginkgo.By("checking raw block capacity and data after resizing")
		var actualBytes int64
		err = wait.PollUntilContextTimeout(ctx, 10*time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
			if err := checkOnline(ctx); err != nil {
				return false, err
			}
			size, err := tStatefulSet.blockDeviceBytes(devicePath)
			if err != nil {
				return false, err
			}
			actualBytes = size
			return actualBytes > originalDeviceBytes && actualBytes >= newSize.Value(), nil
		})
		framework.ExpectNoError(err, "waiting for device %s to grow from %d to at least %d bytes (last observed %d)", devicePath, originalDeviceBytes, newSize.Value(), actualBytes)
		_, err = e2ekubectl.RunKubectl(namespace.Name, "exec", tStatefulSet.podName, "--", "sh", "-ec",
			`dd if="$1" of=/tmp/resize-readback bs=4096 count=1
cmp /tmp/resize-marker /tmp/resize-readback
dd if=/dev/urandom of=/tmp/resize-tail-marker bs=4096 count=1
dd if=/tmp/resize-tail-marker of="$1" bs=4096 count=1 seek="$2" conv=fsync,notrunc
dd if="$1" of=/tmp/resize-readback bs=4096 count=1 skip="$2"
cmp /tmp/resize-tail-marker /tmp/resize-readback
dd if="$1" of=/tmp/resize-readback bs=4096 count=1
cmp /tmp/resize-marker /tmp/resize-readback`, "sh", devicePath, strconv.FormatInt((originalDeviceBytes+4095)/4096, 10))
		framework.ExpectNoError(err, "verifying existing data and writing beyond the old capacity of %s", devicePath)
	} else {
		ginkgo.By("checking filesystem growth and using newly available capacity")
		const chunk = 1 << 20
		chunks := originalFreeBytes/chunk + 1
		var total, free int64
		err = wait.PollUntilContextTimeout(ctx, 10*time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
			if err := checkOnline(ctx); err != nil {
				return false, err
			}
			var err error
			total, free, err = tStatefulSet.resizeFilesystemCapacity(t.Pod.IsWindows, mountPath)
			return total > originalFSBytes && free >= chunks*chunk, err
		})
		framework.ExpectNoError(err, "waiting for filesystem at %s to grow from %d bytes and have %d bytes free (last total %d, free %d)", mountPath, originalFSBytes, chunks*chunk, total, free)
		linuxWrite := fmt.Sprintf(`test "$(cat "$1/.resize-marker")" = azuredisk-resize-marker
dd if=/dev/urandom of="$1/.resize-fill" bs=1048576 count=%d conv=fsync
test "$(wc -c < "$1/.resize-fill")" -eq %d
rm "$1/.resize-fill"`, chunks, chunks*chunk)
		windowsWrite := fmt.Sprintf(`if ([IO.File]::ReadAllText((Join-Path $mount '.resize-marker')) -cne 'azuredisk-resize-marker') { throw 'resize marker changed' }
$file = Join-Path $mount '.resize-fill'
$stream = [IO.File]::Create($file)
try {
    $buffer = New-Object byte[] 1048576
    $random = New-Object System.Random
    for ($i = 0; $i -lt %d; $i++) {
        $random.NextBytes($buffer)
        $stream.Write($buffer, 0, $buffer.Length)
    }
    $stream.Flush($true)
    if ($stream.Length -ne %d) { throw 'incomplete resize write' }
} finally { $stream.Dispose() }
Remove-Item -LiteralPath $file`, chunks, chunks*chunk)
		_, err := tStatefulSet.resizeFilesystemExec(t.Pod.IsWindows, mountPath, 10*time.Minute, linuxWrite, windowsWrite)
		framework.ExpectNoError(err, "verifying original data and writing past the original free space at %s", mountPath)
	}
	framework.ExpectNoError(checkOnline(ctx))
}

func (t *TestStatefulset) resizeFilesystemExec(windows bool, mountPath string, timeout time.Duration, linuxScript, windowsScript string) (string, error) {
	args := []string{"exec", t.podName, "--", "sh", "-ec", linuxScript, "sh", mountPath}
	if windows {
		mountPath = `C:` + strings.ReplaceAll(mountPath, "/", `\`)
		args = []string{"exec", t.podName, "--", "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			`$ErrorActionPreference = 'Stop'; $mount = '` + strings.ReplaceAll(mountPath, "'", "''") + "'; " + windowsScript}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	return e2ekubectl.NewKubectlCommand(t.namespace.Name, args...).WithTimeout(timer.C).Exec()
}

func (t *TestStatefulset) resizeFilesystemCapacity(windows bool, mountPath string) (int64, int64, error) {
	out, err := t.resizeFilesystemExec(windows, mountPath, 30*time.Second,
		`df -kP "$1" | awk 'NR == 2 { print $2, $4 }'`,
		`$volume = Get-Volume -FilePath (Join-Path $mount '.resize-marker'); '{0} {1}' -f $volume.Size, $volume.SizeRemaining`)
	if err != nil {
		return 0, 0, err
	}
	return parseResizeFilesystemCapacity(out, windows)
}

func parseResizeFilesystemCapacity(out string, windows bool) (int64, int64, error) {
	fields := strings.Fields(out)
	if len(fields) == 2 {
		total, totalErr := strconv.ParseInt(fields[0], 10, 64)
		free, freeErr := strconv.ParseInt(fields[1], 10, 64)
		if totalErr == nil && freeErr == nil && total > 0 && free >= 0 && free <= total {
			if windows {
				return total, free, nil
			}
			if total <= (1<<63-1)/1024 {
				return total * 1024, free * 1024, nil
			}
		}
	}
	return 0, 0, fmt.Errorf("invalid filesystem capacity output %q", out)
}

func (t *TestStatefulset) blockDeviceBytes(devicePath string) (int64, error) {
	out, err := e2ekubectl.RunKubectl(t.namespace.Name, "exec", t.podName, "--", "sh", "-ec",
		`test -b "$1"; blockdev --getsize64 "$1"`, "sh", devicePath)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}
