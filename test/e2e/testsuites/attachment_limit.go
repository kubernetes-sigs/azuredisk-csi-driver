/*
Copyright 2024 The Kubernetes Authors.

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
	"os"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"
)

func VerifyAttachmentLimit(ctx context.Context, client clientset.Interface, ns *v1.Namespace, csiDriver driver.DynamicPVTestDriver) {
	nodeName := os.Getenv("AZURE_DISK_E2E_DEDICATED_NODE")
	if nodeName == "" {
		ginkgo.Skip("set AZURE_DISK_E2E_DEDICATED_NODE to an isolated Linux test node")
	}
	node, err := client.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	framework.ExpectNoError(err)
	gomega.Expect(node.Spec.Unschedulable).To(gomega.BeFalse())
	gomega.Expect(node.Labels[v1.LabelOSStable]).To(gomega.Equal("linux"))
	gomega.Expect(node.Status.Conditions).To(gomega.ContainElement(gomega.And(
		gomega.HaveField("Type", v1.NodeReady), gomega.HaveField("Status", v1.ConditionTrue))))

	pods, err := client.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", nodeName).String(),
	})
	framework.ExpectNoError(err)
	for _, pod := range pods.Items {
		for _, volume := range pod.Spec.Volumes {
			if volume.PersistentVolumeClaim != nil || volume.Ephemeral != nil || volume.AzureDisk != nil || volume.CSI != nil {
				ginkgo.Skip(fmt.Sprintf("test node %s already has a disk-backed pod %s/%s", nodeName, pod.Namespace, pod.Name))
			}
		}
	}

	mode := storagev1.VolumeBindingWaitForFirstConsumer
	volume := VolumeDetails{ClaimSize: "1Gi", VolumeAccessMode: v1.ReadWriteOnce, VolumeBindingMode: &mode}
	parameters := map[string]string{"skuName": "StandardSSD_LRS"}
	provisioner := csiDriver.GetDynamicProvisionStorageClass(parameters, nil, nil, &mode, nil, ns.Name).Provisioner
	registration := registeredCSIDriver(ctx, client, nodeName, provisioner)
	gomega.Expect(registration.Allocatable).NotTo(gomega.BeNil())
	limit := ptr.Deref(registration.Allocatable.Count, 0)
	gomega.Expect(limit).To(gomega.BeNumerically(">", 0))
	attachments, err := client.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{})
	framework.ExpectNoError(err)
	for _, attachment := range attachments.Items {
		if attachment.Spec.NodeName == nodeName && attachment.Spec.Attacher == provisioner {
			ginkgo.Skip(fmt.Sprintf("test node %s already has volume attachment %s", nodeName, attachment.Name))
		}
	}

	sc, cleanup := volume.CreateStorageClass(ctx, client, ns, csiDriver, parameters)
	ginkgo.DeferCleanup(cleanup)
	// Register claim cleanup before pod cleanup, even if a later mount fails.
	claims := make([]*TestPersistentVolumeClaim, 0, int(limit)+1)
	for i := 0; i <= int(limit); i++ {
		claim := NewTestPersistentVolumeClaim(client, ns, volume.ClaimSize, volume.VolumeMode, volume.VolumeAccessMode, sc.storageClass)
		claim.Create(ctx)
		ginkgo.DeferCleanup(claim.Cleanup)
		claims = append(claims, claim)
	}
	holder := func(claims []*TestPersistentVolumeClaim) *TestPod {
		cmd := "set -eu\n"
		pod := NewTestPod(client, ns, "", false, "")
		pod.pod.Spec.Affinity = &v1.Affinity{NodeAffinity: &v1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{{
				MatchFields: []v1.NodeSelectorRequirement{{Key: "metadata.name", Operator: v1.NodeSelectorOpIn, Values: []string{nodeName}}},
			}}},
		}}
		for i, claim := range claims {
			name, path := fmt.Sprintf("disk-%d", i), fmt.Sprintf("/mnt/disk-%d", i)
			pod.SetupVolume(claim.persistentVolumeClaim, name, path, false)
			cmd += fmt.Sprintf("echo attached > %s/marker; grep -qx attached %s/marker\n", path, path)
		}
		pod.pod.Spec.Containers[0].Args[1] = cmd + "touch /tmp/ready; sleep 3600"
		pod.pod.Spec.Containers[0].ReadinessProbe = &v1.Probe{ProbeHandler: v1.ProbeHandler{
			Exec: &v1.ExecAction{Command: []string{"test", "-f", "/tmp/ready"}},
		}}
		pod.Create(ctx)
		ginkgo.DeferCleanup(removeBaselinePod, pod)
		return pod
	}
	waitReady := func(pod *TestPod) {
		framework.ExpectNoError(e2epod.WaitForPodCondition(ctx, client, ns.Name, pod.pod.Name, "disk I/O complete", slowPodStartTimeout, func(p *v1.Pod) (bool, error) {
			if p.Status.Phase == v1.PodFailed || p.Status.Phase == v1.PodSucceeded {
				return false, fmt.Errorf("holder terminated: %s (%s)", p.Status.Phase, p.Status.Message)
			}
			for _, c := range p.Status.Conditions {
				if c.Type == v1.PodReady && c.Status == v1.ConditionTrue {
					return p.Spec.NodeName == nodeName, nil
				}
			}
			return false, nil
		}))
	}
	ginkgo.By(fmt.Sprintf("performing I/O on all %d advertised slots", limit))
	var first *TestPod
	if limit > 1 {
		first = holder(claims[:limit-1])
		waitReady(first)
	}
	last := holder(claims[limit-1 : limit])
	waitReady(last)
	ginkgo.By("checking that the scheduler blocks one more disk at the volume limit")
	extra := holder(claims[limit:])
	expectSchedulingRejection(ctx, extra, "exceed max volume count")
	ginkgo.By("freeing one slot and verifying the same blocked pod can mount its disk")
	removeBaselinePod(ctx, last)
	waitReady(extra)
	if first != nil {
		waitReady(first)
	}
}

func expectSchedulingRejection(ctx context.Context, pod *TestPod, reason string) {
	framework.ExpectNoError(e2epod.WaitForPodCondition(ctx, pod.client, pod.namespace.Name, pod.pod.Name, reason, 2*time.Minute, func(p *v1.Pod) (bool, error) {
		if p.Spec.NodeName != "" {
			return false, fmt.Errorf("pod %s unexpectedly scheduled on %s", p.Name, p.Spec.NodeName)
		}
		return hasSchedulingRejection(p, reason), nil
	}))
}

func hasSchedulingRejection(p *v1.Pod, reason string) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == v1.PodScheduled && c.Status == v1.ConditionFalse && c.Reason == v1.PodReasonUnschedulable {
			return strings.Contains(c.Message, reason)
		}
	}
	return false
}
