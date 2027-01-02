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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/kubernetes/test/e2e/framework"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

func volumeStatsNodeClient(ctx context.Context, client clientset.Interface, node string) csi.NodeClient {
	pods, err := client.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{
		LabelSelector: "app=csi-azuredisk-node",
		FieldSelector: fields.Set{"spec.nodeName": node, "status.phase": string(v1.PodRunning)}.AsSelector().String(),
	})
	framework.ExpectNoError(err)
	gomega.Expect(pods.Items).To(gomega.HaveLen(1), "Azure Disk CSI node pod on %s", node)

	// Relay through pods/exec rather than exposing the CSI Unix socket on the network.
	const relay = `
import os, socket, sys, threading
s = socket.socket(socket.AF_UNIX)
s.connect("/csi/csi.sock")
def send():
    while data := os.read(0, 65536):
        s.sendall(data)
    s.shutdown(socket.SHUT_WR)
threading.Thread(target=send, daemon=True).start()
with s:
    while data := s.recv(65536):
        sys.stdout.buffer.write(data)
        sys.stdout.buffer.flush()
`
	req := client.CoreV1().RESTClient().Post().Namespace("kube-system").Resource("pods").Name(pods.Items[0].Name).SubResource("exec").
		VersionedParams(&v1.PodExecOptions{
			Container: "azuredisk", Command: []string{"python3", "-c", relay},
			Stdin: true, Stdout: true, Stderr: true,
		}, scheme.ParameterCodec)
	config, err := framework.LoadConfig()
	framework.ExpectNoError(err)
	executor, err := remotecommand.NewSPDYExecutor(config, "POST", req.URL())
	framework.ExpectNoError(err)
	conn, err := grpc.NewClient("passthrough:///csi-node", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			local, remote := net.Pipe()
			go func() {
				defer remote.Close()
				var stderr bytes.Buffer
				if err := executor.StreamWithContext(ctx, remotecommand.StreamOptions{
					Stdin: remote, Stdout: remote, Stderr: &stderr,
				}); err != nil && ctx.Err() == nil {
					framework.Logf("node socket exec stream: %v: %s", err, stderr.String())
				}
			}()
			return local, nil
		}))
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(conn.Close)
	return csi.NewNodeClient(conn)
}

func VerifyNodeVolumeStats(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, mode VolumeMode) {
	const mountPath, devicePath = "/mnt", "/dev/test-disk"
	volume := VolumeDetails{ClaimSize: "4Gi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": "StandardSSD_LRS", "fstype": "ext4"})
	ginkgo.DeferCleanup(cleanup)
	claim := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, mode, v1.ReadWriteOnce, class.storageClass)
	claim.Create(ctx)
	ginkgo.DeferCleanup(claim.Cleanup)

	pod := NewTestPod(client, ns, "sleep 3600", false, "")
	switch mode {
	case Block:
		pod.SetupRawBlockVolume(claim.persistentVolumeClaim, "disk", devicePath)
	default:
		pod.SetupVolume(claim.persistentVolumeClaim, "disk", mountPath, false)
	}
	pod.Create(ctx)
	ginkgo.DeferCleanup(removeBaselinePod, pod)
	pod.WaitForRunning(ctx)
	running, err := client.CoreV1().Pods(ns.Name).Get(ctx, pod.pod.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)
	bound := claim.WaitForBound(ctx)
	diskID := boundCSIDiskID(ctx, client, &bound)
	target := path.Join("/var/lib/kubelet/pods", string(running.UID), "volumes/kubernetes.io~csi", bound.Spec.VolumeName, "mount")
	if mode == Block {
		target = path.Join("/var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish", bound.Spec.VolumeName, string(running.UID))
	}
	node := volumeStatsNodeClient(ctx, client, running.Spec.NodeName)
	rpcCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	capabilities, err := node.NodeGetCapabilities(rpcCtx, &csi.NodeGetCapabilitiesRequest{})
	cancel()
	framework.ExpectNoError(err)
	var types []csi.NodeServiceCapability_RPC_Type
	for _, cap := range capabilities.GetCapabilities() {
		types = append(types, cap.GetRpc().GetType())
	}
	gomega.Expect(types).To(gomega.ContainElement(csi.NodeServiceCapability_RPC_GET_VOLUME_STATS))
	request := &csi.NodeGetVolumeStatsRequest{VolumeId: diskID, VolumePath: target}
	stats := func() []*csi.VolumeUsage {
		rpcCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		response, err := node.NodeGetVolumeStats(rpcCtx, request)
		framework.ExpectNoError(err)
		return response.GetUsage()
	}
	checkUsage := func(want ...*csi.VolumeUsage) {
		got := stats()
		gomega.Expect(got).To(gomega.HaveLen(len(want)))
		for _, usage := range want {
			gomega.Expect(got).To(gomega.ContainElement(gomega.WithTransform(func(actual *csi.VolumeUsage) bool {
				return proto.Equal(actual, usage)
			}, gomega.BeTrue())), "expected usage %v in %v", usage, got)
		}
	}
	run := func(script string) string {
		out, err := e2ekubectl.RunKubectl(ns.Name, "exec", running.Name, "--", "sh", "-ec", script)
		framework.ExpectNoError(err)
		return strings.TrimSpace(out)
	}

	if mode == Block {
		ginkgo.By("comparing CSI raw block capacity to the device exposed in the workload")
		size, err := strconv.ParseInt(run("test -b "+devicePath+"; blockdev --getsize64 "+devicePath), 10, 64)
		framework.ExpectNoError(err)
		gomega.Expect(size).To(gomega.BeNumerically(">", 0))
		checkUsage(&csi.VolumeUsage{Unit: csi.VolumeUsage_BYTES, Total: size})
	} else {
		check := func() (bytesUsed, inodesUsed int64) {
			out := run("stat -f -c '%S %b %f %a %c %d' " + mountPath)
			var blockSize, blocks, free, available, inodes, freeInodes int64
			_, err := fmt.Fscan(strings.NewReader(out), &blockSize, &blocks, &free, &available, &inodes, &freeInodes)
			framework.ExpectNoError(err, "parse workload statfs output %q", out)
			gomega.Expect(blockSize * blocks).To(gomega.BeNumerically(">", 0))
			gomega.Expect(inodes).To(gomega.BeNumerically(">", 0))
			bytesUsed, inodesUsed = (blocks-free)*blockSize, inodes-freeInodes
			checkUsage(
				&csi.VolumeUsage{Unit: csi.VolumeUsage_BYTES, Total: blocks * blockSize, Available: available * blockSize, Used: bytesUsed},
				&csi.VolumeUsage{Unit: csi.VolumeUsage_INODES, Total: inodes, Available: freeInodes, Used: inodesUsed},
			)
			return bytesUsed, inodesUsed
		}
		ginkgo.By("comparing CSI byte and inode usage against the mounted filesystem before and after writes")
		beforeBytes, beforeInodes := check()
		run(`cd /mnt; dd if=/dev/zero of=payload bs=1M count=32; touch file1 file2 file3; sync`)
		afterBytes, afterInodes := check()
		gomega.Expect(afterBytes - beforeBytes).To(gomega.BeNumerically(">=", 32*1024*1024))
		gomega.Expect(afterInodes - beforeInodes).To(gomega.BeNumerically(">=", 4))
	}

	ginkgo.By("checking that the old publish path returns NotFound after unpublish")
	removeBaselinePod(ctx, pod)
	framework.ExpectNoError(wait.PollUntilContextTimeout(ctx, 2*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		rpcCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		_, err := node.NodeGetVolumeStats(rpcCtx, request)
		if status.Code(err) == codes.NotFound {
			return true, nil
		}
		return false, err
	}), "waiting for removal of %s", target)
}

func VerifyWindowsNodeVolumeStats(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.PVTestDriver, winServerVer string) {
	const mountPath = `C:\mnt`
	const payloadBytes, tolerance = 64 << 20, 8 << 20
	volume := VolumeDetails{ClaimSize: "4Gi", VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer)}
	class, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, map[string]string{"skuName": "StandardSSD_LRS", "fstype": "ntfs"})
	ginkgo.DeferCleanup(cleanup)
	claim := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, FileSystem, v1.ReadWriteOnce, class.storageClass)
	claim.Create(ctx)
	ginkgo.DeferCleanup(claim.Cleanup)

	pod := NewTestPod(client, ns, "Start-Sleep -Seconds 3600", true, winServerVer)
	pod.SetupVolume(claim.persistentVolumeClaim, "disk", mountPath, false)
	pod.Create(ctx)
	ginkgo.DeferCleanup(removeBaselinePod, pod)
	pod.WaitForRunning(ctx)
	running, err := client.CoreV1().Pods(ns.Name).Get(ctx, pod.pod.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)

	run := func(script string) string {
		timer := time.NewTimer(time.Minute)
		defer timer.Stop()
		out, err := e2ekubectl.NewKubectlCommand(ns.Name, "exec", running.Name, "--", "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			`$ErrorActionPreference = 'Stop'; $mount = '`+mountPath+`'; `+script).WithTimeout(timer.C).Exec()
		framework.ExpectNoError(err)
		return strings.TrimSpace(out)
	}
	run(`New-Item -ItemType File -Path (Join-Path $mount 'marker') | Out-Null`)
	capacity := func() (total, available int64) {
		out := run(`$volume = Get-Volume -FilePath (Join-Path $mount 'marker'); '{0} {1}' -f $volume.Size, $volume.SizeRemaining`)
		_, err := fmt.Sscan(out, &total, &available)
		framework.ExpectNoError(err, "parse Windows volume capacity %q", out)
		gomega.Expect(total).To(gomega.BeNumerically(">", payloadBytes))
		gomega.Expect(available).To(gomega.BeNumerically(">=", 0))
		gomega.Expect(available).To(gomega.BeNumerically("<=", total))
		return total, available
	}

	// Kubelet fills PVC stats from the node driver's CSI RPC; polling includes both cache and collection delays.
	type volumeSample struct {
		PVCRef         *struct{ Name, Namespace string } `json:"pvcRef"`
		CapacityBytes  *int64                            `json:"capacityBytes"`
		AvailableBytes *int64                            `json:"availableBytes"`
		UsedBytes      *int64                            `json:"usedBytes"`
	}
	waitForUsage := func(total, available int64, timeout time.Duration) {
		last := "no sample for the test PVC"
		err := wait.PollUntilContextTimeout(ctx, 15*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			var summary struct {
				Pods []struct {
					PodRef struct{ UID string }
					Volume []volumeSample
				}
			}
			raw, err := client.CoreV1().RESTClient().Get().Resource("nodes").Name(running.Spec.NodeName).
				SubResource("proxy").Suffix("stats", "summary").Timeout(30 * time.Second).DoRaw(ctx)
			if err != nil {
				return false, err
			}
			if err = json.Unmarshal(raw, &summary); err != nil {
				return false, err
			}
			for _, pod := range summary.Pods {
				if pod.PodRef.UID != string(running.UID) {
					continue
				}
				for _, sample := range pod.Volume {
					if sample.PVCRef == nil || sample.PVCRef.Namespace != ns.Name || sample.PVCRef.Name != claim.persistentVolumeClaim.Name {
						continue
					}
					if sample.CapacityBytes == nil || sample.AvailableBytes == nil || sample.UsedBytes == nil {
						last = "PVC sample is missing capacity, available, or used bytes"
						continue
					}
					gotTotal, gotAvailable, gotUsed := *sample.CapacityBytes, *sample.AvailableBytes, *sample.UsedBytes
					last = fmt.Sprintf("total=%d available=%d used=%d", gotTotal, gotAvailable, gotUsed)
					diff := gotAvailable - available
					return gotTotal == total && diff >= -tolerance && diff <= tolerance &&
						gotAvailable >= 0 && gotAvailable <= total && gotUsed == total-gotAvailable, nil
				}
			}
			return false, nil
		})
		framework.ExpectNoError(err, "waiting for Windows PVC stats: expected total=%d available=%d (within %d bytes); last: %s", total, available, tolerance, last)
	}

	ginkgo.By("matching the initial CSI-backed Windows PVC stats against the mounted NTFS volume")
	total, before := capacity()
	waitForUsage(total, before, 3*time.Minute)
	ginkgo.By("checking that a flushed write is reflected within the default cache expiry and kubelet collection window")
	run(fmt.Sprintf(`
$buffer = New-Object byte[] (1MB)
$random = New-Object System.Random
$file = [System.IO.File]::Create((Join-Path $mount 'payload'))
try {
    for ($i = 0; $i -lt %d; $i++) {
        $random.NextBytes($buffer)
        $file.Write($buffer, 0, $buffer.Length)
    }
    $file.Flush($true)
} finally {
    $file.Dispose()
}`, payloadBytes>>20))
	afterTotal, after := capacity()
	gomega.Expect(afterTotal).To(gomega.Equal(total))
	gomega.Expect(before - after).To(gomega.BeNumerically(">=", payloadBytes-tolerance))
	waitForUsage(total, after, 13*time.Minute)
}
