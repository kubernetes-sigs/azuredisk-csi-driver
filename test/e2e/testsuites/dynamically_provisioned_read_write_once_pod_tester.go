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

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"

	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

// VerifyReadWriteOncePod checks same-node exclusivity and handoff of a CSI claim.
func VerifyReadWriteOncePod(ctx context.Context, client clientset.Interface, namespace *v1.Namespace, csiDriver driver.DynamicPVTestDriver, volume VolumeDetails) {
	claim, cleanup := volume.SetupDynamicPersistentVolumeClaim(ctx, client, namespace, csiDriver, map[string]string{"skuName": "StandardSSD_LRS"})
	for _, clean := range cleanup {
		ginkgo.DeferCleanup(clean)
	}
	gomega.Expect(claim.persistentVolumeClaim.Spec.AccessModes).To(gomega.Equal([]v1.PersistentVolumeAccessMode{v1.ReadWriteOncePod}))

	ginkgo.By("writing data and keeping the first pod running")
	const mountPath = "/mnt/rwop"
	const marker = mountPath + "/marker"
	writer := NewTestPod(client, namespace, "echo rwop > "+marker+" && exec sleep 3600", false, "")
	writer.SetupVolume(claim.persistentVolumeClaim, "disk", mountPath, false)
	writer.pod.Spec.Containers[0].ReadinessProbe = &v1.Probe{
		ProbeHandler: v1.ProbeHandler{Exec: &v1.ExecAction{Command: []string{"grep", "-qx", "rwop", marker}}},
	}
	writer.Create(ctx)
	ginkgo.DeferCleanup(e2epod.DeletePodWithWait, client, writer.pod)
	framework.ExpectNoError(e2epod.WaitTimeoutForPodReadyInNamespace(ctx, client, writer.pod.Name, namespace.Name, slowPodStartTimeout))
	running, err := client.CoreV1().Pods(namespace.Name).Get(ctx, writer.pod.Name, metav1.GetOptions{})
	framework.ExpectNoError(err)

	ginkgo.By("verifying the scheduler blocks a second pod on the same node")
	reader := NewTestPod(client, namespace, "grep -qx rwop "+marker, false, "")
	reader.SetupVolume(claim.persistentVolumeClaim, "disk", mountPath, false)
	// Use affinity rather than setting nodeName, which would bypass the scheduler.
	e2epod.SetNodeAffinity(&reader.pod.Spec, running.Spec.NodeName)
	reader.Create(ctx)
	ginkgo.DeferCleanup(e2epod.DeletePodWithWait, client, reader.pod)
	framework.ExpectNoError(e2epod.WaitForPodCondition(ctx, client, namespace.Name, reader.pod.Name, "blocked by ReadWriteOncePod", pollLongTimeout, func(pod *v1.Pod) (bool, error) {
		if pod.Spec.NodeName != "" {
			return false, gomega.StopTrying("second pod was scheduled while the first pod was using the ReadWriteOncePod claim")
		}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == v1.PodScheduled && condition.Status == v1.ConditionFalse &&
				condition.Reason == v1.PodReasonUnschedulable && strings.Contains(condition.Message, "same ReadWriteOncePod access mode") {
				return true, nil
			}
		}
		return false, nil
	}))

	ginkgo.By("deleting the first pod and verifying the second pod reads its data")
	framework.ExpectNoError(e2epod.DeletePodWithWait(ctx, client, writer.pod))
	reader.WaitForSuccess(ctx)
}
