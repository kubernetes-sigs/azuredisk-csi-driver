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

For same-size clones and raw block data recovery, use `-ginkgo.focus='same-size clone|raw block data after reattach'`. The Linux same-size clone specs use ARM disk read/list access and the provisioner default `--extra-create-metadata=true` to detect unexpected disks by PVC tags.

- Set `AZURE_DISK_E2E_DISK_ENCRYPTION_SET_ID` to the full resource ID of an existing customer-managed Disk Encryption Set usable by the CSI controller in the cluster's region and subscription.
- Set `AZURE_DISK_E2E_CLONE_DENIED_RESOURCE_GROUP` to an existing test resource group in the same subscription where the E2E identity can list disks but the CSI controller cannot create them. Use a disposable resource group: the spec attempts a clone there to verify Azure rejects it. The spec does not change IAM.

The retry and deletion tests cover a missing or terminating source at provisioning time; they do not inject an Azure failure mid-copy.

To verify usable capacity on a larger clone, use `-ginkgo.focus='clone a volume of larger size'`. The Linux case
requires Azure disk read access and writes and verifies just over 10 GiB on the
20 GiB clone. The Windows case remains a reported-capacity smoke test.

For full snapshot properties and lifecycle checks, use `-ginkgo.focus='verify full snapshot properties and deletion policies'`.
The Linux tests require Azure snapshot read/delete access and verify full
snapshot properties, restored data, and both Delete and Retain. The
customer-managed case uses `AZURE_DISK_E2E_DISK_ENCRYPTION_SET_ID`, the same
fixture used by the encrypted clone tests.

For same-region, cross-subscription snapshots, use `-ginkgo.focus='cross-subscription snapshot'`
and set the fixture environment variables on the test runner:

| Variable | Dummy example (do not use for a live run) | Fixture requirements |
| --- | --- | --- |
| `AZURE_DISK_E2E_SNAPSHOT_TARGET_SUBSCRIPTION` | `00000000-0000-0000-0000-000000000000` | Approved non-production subscription in the same tenant, distinct from the source. |
| `AZURE_DISK_E2E_SNAPSHOT_TARGET_RESOURCE_GROUP` | `dummy-snapshot-target-rg` | The CSI controller can read, create, and delete snapshots. |
| `AZURE_DISK_E2E_SNAPSHOT_DENIED_RESOURCE_GROUP` | `dummy-snapshot-denied-rg` | The CSI controller cannot write snapshots. |

Both the runner and controller must be able to read the source disk. The
runner must also be able to read and list snapshots in the destination groups.
Each spec skips if the subscription or its own resource group is unset.
The specs check full snapshot placement, source lineage, denied
destination writes, and backend cleanup. They do not create resource groups or
modify Azure role assignments.

To verify restores from multiple incremental snapshots, use `-ginkgo.focus='restore incremental snapshot generations'`.
The Linux test needs Azure disk and snapshot read access. It checks distinct
incremental snapshots, submits two requests before waiting for readiness, and
restores each recovery point after the source disk has been deleted.

For instant-access snapshots, use `-ginkgo.focus='instant-access snapshot|enabling instant access'`.
Set `AZURE_DISK_E2E_INSTANT_ACCESS_SKU` to `PremiumV2_LRS` or `UltraSSD_LRS`
and run once per tier on a Linux cluster that can provision and attach that SKU.
Ultra Disk requires an Ultra-enabled node pool and compatible VM sizes. The
restore test needs Azure snapshot read access and checks that the restore PVC
binds before Azure finishes copying the snapshot, then verifies the restored
payload checksum in a pod. The Standard SSD cases exercise invalid durations
and the unsupported instant-access configuration without specialized nodes.

To test expiry separately, select `-ginkgo.focus='expire instant access'`, set
`AZURE_DISK_E2E_INSTANT_ACCESS_SKU=PremiumV2_LRS` and
`AZURE_DISK_E2E_INSTANT_ACCESS_EXPIRY=true`, and give the Go test runner at least
90 minutes. Azure's minimum access window is 60 minutes; the test keeps the
source disk and snapshot until the window closes.

For initial VolumeAttributesClass provisioning, set `AZURE_DISK_E2E_INITIAL_VAC=true`
and use `-ginkgo.focus='VolumeAttributesClass during initial provisioning'`.
Use a Linux cluster with the `storage.k8s.io/v1` VolumeAttributesClass API,
a VAC-enabled CSI provisioner, and nodes that can attach Premium SSD v2.
The runner needs permission to create and delete a VolumeAttributesClass and
read the Azure disk. The test checks that the initial VAC overrides the
StorageClass SKU, IOPS, and throughput, and verifies pod write/read access.

For in-place VolumeAttributesClass updates, set `AZURE_DISK_E2E_VAC_UPDATE=true`
and use `-ginkgo.focus='VolumeAttributesClass update to a bound PVC'`.
Use the same prerequisites plus a VAC-enabled CSI resizer and permission to
patch PVCs. The test checks that the same Azure disk receives the new
performance settings and still serves reads and writes from the original pod.
Use `-ginkgo.focus='VolumeAttributesClass update'` to also run the rejection
and recovery cases. They require permission to list PVC events in the test
namespace and check that invalid IOPS and a rejected online SKU change leave
the disk and workload data unchanged before applying a valid class.

For VAC restart recovery, use `-ginkgo.focus='after a CSI resizer restart'`
with `AZURE_DISK_E2E_VAC_RESTART=true` **only on an approved test cluster**.
This serial spec replaces one CSI controller pod that holds the resizer
lease while the update is in progress. It expects the standard controller
Deployment and resizer lease names in `kube-system`. The runner needs read
access to those resources and the controller ReplicaSet and pods, permission
to delete that pod, and permission to list Azure disks in the test disk's
resource group. The spec never patches the PVC again after the restart.

For Premium SSD to Premium SSD v2 migrations, set
`AZURE_DISK_E2E_PREMIUM_V2_MIGRATION=true` and use
`-ginkgo.focus='migrate a Premium SSD to Premium SSD v2'`. Use a Linux
cluster with compatible zonal nodes, CSI snapshots and VAC updates enabled,
the CSI migration monitor enabled, and Azure support for converting a detached
Premium SSD disk in place. The runner needs Azure disk/snapshot read access
and permission to list PVC events. The specs check separate snapshot restore
and in-place conversion paths, Azure copy completion, migration events, data
integrity, snapshot-based recovery, and backend cleanup. They do not restart
shared controllers or change migration timeout settings.

For CSI inventory, use `-ginkgo.focus='should list CSI (volumes|snapshots)'`
and set `AZURE_DISK_E2E_INVENTORY_ENDPOINT` to a trusted local gRPC endpoint
(for example, a loopback port-forward to an isolated controller with no
sidecars). Enable `--enable-list-volumes` and `--enable-list-snapshots` on
that controller. On the current driver, `--enable-list-snapshots` alone does
not advertise snapshot listing; enable both flags even for the snapshot spec.
The controller must use the same cluster, driver name, subscription, and
default resource group as the controller that provisions the test fixtures.
The endpoint is plaintext; do not expose it publicly. Run against a quiet
test cluster so unrelated inventory changes do not affect pagination checks.
Set `AZURE_DISK_E2E_INVENTORY_RESOURCE_GROUP` to a different, pre-authorized
resource group in the same subscription and region to exercise cross-group
disk discovery and exact snapshot lookup. Tests do not create resource groups
or grant permissions.

To test retained snapshot recovery, focus `full snapshot properties and
deletion policies in Azure`. The test removes the original retained
Kubernetes content, imports the same Azure handle, and checks restored data
before verifying backend deletion.

For CSI snapshot readiness, use
`-ginkgo.focus='pending CSI snapshot|wait inside the CSI call'`. Set
`AZURE_DISK_E2E_SNAPSHOT_ASYNC_ENDPOINT` and
`AZURE_DISK_E2E_SNAPSHOT_WAIT_ENDPOINT` to private loopback forwards to
isolated controllers with `--wait-for-snapshot-ready=false` and `true`,
respectively. Use the same cluster, subscription, and driver identity as the
installed controller. The runner needs Azure disk and snapshot read access,
and the cluster must support Premium SSD v2. The deadline assertion uses a
short client RPC deadline; it does not shorten the driver's internal timeout.

For Linux CSI node volume stats, set `AZURE_DISK_E2E_NODE_VOLUME_STATS=true`
and use `-ginkgo.focus='should report CSI node volume stats'`. The specs use
the Linux Azure Disk node DaemonSet in `kube-system`, the standard
`/var/lib/kubelet` paths, and Python 3.8+ in the `azuredisk` container to
relay the CSI Unix socket over Kubernetes exec. The runner needs permission
to list node pods and exec into them. No network listener or driver change is
needed.

For Windows CSI node volume stats, use the same opt-in flag and focus with
`TEST_WINDOWS=true` and `WINDOWS_SERVER_VERSION` matching the Windows node
pool (for example, `windows-2022`). The test compares the CSI-backed PVC
entries from kubelet's `/stats/summary` with the NTFS workload before and
after a flushed write. The runner needs `get` on `nodes/proxy` and pod exec
access in the workload namespace. The refresh window assumes a driver
stats cache TTL of at most 10 minutes and the usual kubelet sampling period
of one minute.

To verify restored data in the destination region, use
`-ginkgo.focus='restored data checksum in the destination region'`. Set
`AZURE_DISK_E2E_DESTINATION_KUBECONFIG` to a Linux cluster with Azure Disk CSI
in a different region, and set `AZURE_DISK_E2E_DESTINATION_REGION` to that region.
It must support `StandardSSD_ZRS`, and the destination CSI identity must be able
to attach the restored disk. These specs skip when no destination kubeconfig
is supplied; a cross-region workload restore job should require that variable and check that
the workload specs passed rather than skipped. Provisioning-only specs are
separate and can run without a destination cluster.

Optionally set `AZURE_DISK_E2E_CROSS_REGION_RESOURCE_GROUP` to an existing
dedicated group in the source subscription for the snapshots and restored
disks. This allows permissions to be scoped to those test resources. The test
does not delete a supplied resource group.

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
