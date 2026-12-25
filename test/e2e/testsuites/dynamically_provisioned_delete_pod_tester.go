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
	"strings"

	"sigs.k8s.io/azuredisk-csi-driver/test/e2e/driver"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
)

// DynamicallyProvisionedDeletePodTest will provision required StorageClass and Deployment
// Testing if the Pod can write and read to mounted volumes
// Deleting a pod, and again testing if the Pod can write and read to mounted volumes
type DynamicallyProvisionedDeletePodTest struct {
	CSIDriver driver.DynamicPVTestDriver
	Pod       PodDetails
	PodCheck  *PodExecCheck
}

type PodExecCheck struct {
	Cmd            []string
	ExpectedString string
}

//nolint:dupl
func (t *DynamicallyProvisionedDeletePodTest) Run(ctx context.Context, client clientset.Interface, namespace *v1.Namespace) {
	tDeployment, cleanup := t.Pod.SetupDeployment(ctx, client, namespace, t.CSIDriver, driver.GetParameters())
	// defer must be called here for resources not get removed before using them
	for i := range cleanup {
		defer cleanup[i](ctx)
	}

	ginkgo.By("deploying the deployment")
	tDeployment.Create(ctx)

	ginkgo.By("checking that the pod is running")
	tDeployment.WaitForPodReady(ctx)

	if t.PodCheck != nil {
		ginkgo.By("check pod exec")
		tDeployment.PollForStringInPodsExec(t.PodCheck.Cmd, t.PodCheck.ExpectedString)
	}

	var checksum string
	if !t.Pod.IsWindows && t.PodCheck != nil {
		gomega.Expect(tDeployment.podNames).To(gomega.HaveLen(1))
		checksum = restartChecksum(namespace.Name, tDeployment.podNames[0], t.Pod.Volumes[0], true)
	}

	ginkgo.By("deleting the pod for deployment")
	tDeployment.DeletePodAndWait(ctx)

	ginkgo.By("checking again that the pod is running")
	tDeployment.WaitForPodReady(ctx)
	if checksum != "" {
		gomega.Expect(tDeployment.podNames).To(gomega.HaveLen(1))
		gomega.Expect(restartChecksum(namespace.Name, tDeployment.podNames[0], t.Pod.Volumes[0], false)).To(gomega.Equal(checksum))
	}

	if t.PodCheck != nil {
		ginkgo.By("check pod exec after pod restart again")
		// pod will be restarted so expect to see 2 instances of string
		tDeployment.PollForStringInPodsExec(t.PodCheck.Cmd, t.PodCheck.ExpectedString+t.PodCheck.ExpectedString)
	}

}

func restartChecksum(namespace, pod string, volume VolumeDetails, seed bool) string {
	path := volume.VolumeMount.MountPathGenerate + "1/.restart-checksum"
	command := `sha256sum "$1"`
	if seed {
		command = `dd if=/dev/urandom of="$1" bs=4096 count=16; sync; ` + command
	}
	got, err := e2ekubectl.RunKubectl(namespace, "exec", pod, "--", "sh", "-ec", command, "sh", path)
	framework.ExpectNoError(err, "checking persistence marker in pod %s", pod)
	return strings.TrimSpace(got)
}
