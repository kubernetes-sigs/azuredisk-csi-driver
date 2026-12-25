## End to End Test

## Run E2E tests Locally
### Prerequisite
 - Make sure a kubernetes cluster(with version >= 1.13) is set up and kubeconfig is under `$HOME/.kube/config`
 - Copy `/etc/kubernetes/azure.json` from agent node to local dev machine where you are going to run e2e tests

### How to run E2E tests
```console
# testing against CSI Driver by default
make e2e-test

# Run Windows e2e tests
export TEST_WINDOWS="true"
make e2e-test

# Run specific e2e tests
go test -v -timeout=0 ./test/e2e -ginkgo.noColor -ginkgo.v -ginkgo.focus="deployment"
```

For the Linux CSI check that a `ReadWriteOncePod` claim can be used by only one pod at a time, use `-ginkgo.focus="only one pod at a time"`.

The disk property checks in the basic performance, subpath, and applicable clone scenarios require Azure read access to the provisioned disks. The Linux advanced performance scenario checks the mounted device's read-ahead setting and requires driver performance optimization to be enabled.

For the Linux provisioning baselines, use `-ginkgo.focus='effective provisioning settings|independently copied Azure disk|raw block volume and a filesystem volume|shared read-only with a pod'`. The provisioning settings case requires Azure read access to disks and node VMs (or VM scale set instances) to verify attachment caching. The static import case also requires permission to copy and delete a test disk in the source disk's resource group, and runs in ZRS-capable regions.

The CSI reclaim and cross-resource-group checks require Azure read access to the test disks. The Linux zonal provisioning and ZRS failover checks need a cluster with nodes in at least two availability zones; the latter also requires a schedulable destination in another zone and regional ZRS support. These tests do not reboot nodes or restart CSI components.

For binding and steady-state node registration, use `-ginkgo.focus='binding and CSI node registration|unsatisfiable WaitForFirstConsumer'`. These checks do not inject registration failures. For raw-block persistence and generic ephemeral PVC cleanup, use `-ginkgo.focus='raw block data after reattach|generic ephemeral PVC'`. Both require ARM disk read access; the raw-block test also needs the snapshot API and Azure snapshot permissions. For access modes, use `-ginkgo.focus='only one pod at a time|shared read-only with a pod|reject filesystem ReadWriteMany'`.

For H8, use `-ginkgo.focus='advertised CSI attachment limit'` and set `AZURE_DISK_E2E_DEDICATED_NODE` to the Kubernetes name of a ready, schedulable Linux node reserved for this test. The test provisions up to the advertised limit plus one claim. It skips if the node is not specified or it already has disk-backed pods or Azure Disk volume attachments. Keep unrelated workloads off the node for the whole run; the preflight does not reserve it.

 - testing against in-tree volume driver
```console
export AZURE_STORAGE_DRIVER="kubernetes.io/azure-disk"
make e2e-test
```

 - migration test
```console
export TEST_MIGRATION="true"
export AZURE_STORAGE_DRIVER="kubernetes.io/azure-disk"
make e2e-test
```

The `inline volume remount in the CSI migration lane` spec verifies data survives between two pods on an existing migration fixture. It does not perform an upgrade or rollback and requires a Kubernetes version that still accepts in-tree Azure Disk inline volumes.
