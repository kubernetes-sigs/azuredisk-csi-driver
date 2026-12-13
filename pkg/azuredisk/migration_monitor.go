/*
Copyright 2025 The Kubernetes Authors.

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

package azuredisk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/azuredisk-csi-driver/pkg/azureutils"
)

const (
	// Migration monitoring constants
	progressReportingThreshold = 20 // Report every 20% completion

	ReasonSKUMigrationStarted   = "SKUMigrationStarted"
	ReasonSKUMigrationProgress  = "SKUMigrationProgress"
	ReasonSKUMigrationCompleted = "SKUMigrationCompleted"
	ReasonSKUMigrationTimeout   = "SKUMigrationTimeout"

	// Label for migration status on PVC
	LabelMigrationInProgress = "disk.csi.azure.com/migration-in-progress"
	migrationSourceSKU       = "disk.csi.azure.com/migration-source-sku"
	migrationTargetSKU       = "disk.csi.azure.com/migration-target-sku"
	migrationStartedAt       = "disk.csi.azure.com/migration-started-at"
	migrationRestoreAccepted = "disk.csi.azure.com/migration-restore-accepted"

	// Volume size thresholds (in bytes)
	volumeSize2TB  = 2 * 1024 * 1024 * 1024 * 1024  // 2TB
	volumeSize4TB  = 4 * 1024 * 1024 * 1024 * 1024  // 4TB
	volumeSize16TB = 16 * 1024 * 1024 * 1024 * 1024 // 16TB
	volumeSize64TB = 64 * 1024 * 1024 * 1024 * 1024 // 64TB

	// Timeout durations based on volume size (worst-case size in band / assumed speed, rounded up to nearest hour)
	migrationTimeoutBelowTwoTB       = 13 * time.Hour // Below 2TB (2TiB @ 50MB/s)
	migrationTimeoutBelowFourTB      = 17 * time.Hour // 2TB to 4TB (4TiB @ 75MB/s)
	migrationTimeoutBelowSixteenTB   = 25 * time.Hour // 4TB to 16TB (16TiB @ 200MB/s)
	migrationTimeoutBelowSixtyFourTB = 66 * time.Hour // 16TB to 64TB (64TiB @ 300MB/s)
)

var (
	errMigrationTargetChanged = errors.New("migration target changed")
	migrationCheckInterval    = 60 * time.Second
	// Migration timeout map
	// Note: This is a global variable to allow overriding via environment variable
	// It is initialized in init() function
	// This allows for testing and flexibility in production environments
	migrationTimeouts = map[int64]time.Duration{
		volumeSize2TB:  migrationTimeoutBelowTwoTB,
		volumeSize4TB:  migrationTimeoutBelowFourTB,
		volumeSize16TB: migrationTimeoutBelowSixteenTB,
		volumeSize64TB: migrationTimeoutBelowSixtyFourTB,
	}

	// timeout array for small, medium and large volumes
	sortedMigrationSlabArray = []int64{
		volumeSize2TB,  // 2TB
		volumeSize4TB,  // 4TB
		volumeSize16TB, // 16TB
		volumeSize64TB, // 64TB
	}

	// Maximum migration timeout
	maxMigrationTimeout = 72 * time.Hour // Maximum allowed timeout for any migration
)

// getMigrationTimeout returns the appropriate timeout based on volume size
func getMigrationTimeout(volumeSize int64) time.Duration {
	for i, slab := range sortedMigrationSlabArray {
		// The last slab is treated as an inclusive upper bound so that a volume
		// size exactly matching the largest configured slab (e.g. 64TiB) still
		// receives that slab's timeout instead of falling through to the default.
		isLastSlab := i == len(sortedMigrationSlabArray)-1
		if volumeSize < slab || (isLastSlab && volumeSize == slab) {
			if timeout, exists := migrationTimeouts[slab]; exists {
				return timeout
			}
			break // No more slabs to check
		}
	}
	return migrationTimeoutBelowSixteenTB
}

func initializeTimeouts() {
	// Use env variable if exists to override the maximum migration timeout mainly for testing purposes

	// overrides migrationTimeouts map in form of comma separated values like "2TB=5h,4TB=9h"
	if migrationTimeoutsEnv := os.Getenv("MIGRATION_TIMEOUTS"); migrationTimeoutsEnv != "" {
		// migration size array
		for _, pair := range strings.Split(migrationTimeoutsEnv, ",") {
			parts := strings.Split(pair, "=")
			if len(parts) != 2 {
				klog.Warningf("Invalid migration timeout format: %s", pair)
				continue
			}

			sizeStr := parts[0]
			timeoutStr := parts[1]

			var size resource.Quantity
			var timeout time.Duration
			var err error

			if size, err = resource.ParseQuantity(sizeStr); err != nil {
				klog.Warningf("Invalid migration timeout size: %s", sizeStr)
				continue
			}

			if timeout, err = time.ParseDuration(timeoutStr); err != nil {
				klog.Warningf("Invalid migration timeout duration: %s", timeoutStr)
				continue
			}

			migrationTimeouts[size.Value()] = timeout
			sortedMigrationSlabArray = append(sortedMigrationSlabArray, size.Value())
		}
		// sort the migration size array
		sort.Slice(sortedMigrationSlabArray, func(i, j int) bool {
			return sortedMigrationSlabArray[i] < sortedMigrationSlabArray[j]
		})

		klog.V(4).Infof("Sorted migration slab array: %v", sortedMigrationSlabArray)
	}

	if maxMigrationTimeoutEnv := os.Getenv("MAX_MIGRATION_TIMEOUT"); maxMigrationTimeoutEnv != "" {
		if duration, err := time.ParseDuration(maxMigrationTimeoutEnv); err == nil {
			maxMigrationTimeout = duration
		}
	}
}

func init() {
	initializeTimeouts()
}

// MigrationTask represents an active disk migration monitoring task
type MigrationTask struct {
	DiskURI              string
	PVName               string
	PVUID                types.UID
	PVCName              string
	PVCNamespace         string
	FromSKU              string
	ToSKU                armcompute.DiskStorageAccountTypes
	StartTime            time.Time
	LastReportedProgress float32
	Context              context.Context
	CancelFunc           context.CancelFunc
	VolumeSize           int64         // Volume size in bytes
	MigrationTimeout     time.Duration // Calculated timeout based on volume size
	Timedout             bool          // Indicates if the task has timed out
	Cancelled            atomic.Bool   // Indicates if the task was cancelled
	PVLabeled            bool          // Indicates if the PV has been labelled for migration
	mutex                sync.RWMutex  // Ensures disk level migration details are accessed safely
}

// MigrationProgressMonitor monitors disk migration progress
type MigrationProgressMonitor struct {
	owner          context.Context // canceled by client-go when the Lease is lost
	publishCtx     context.Context
	stopPublishing context.CancelFunc
	pending        map[string]bool
	kubeClient     kubernetes.Interface
	eventRecorder  record.EventRecorder
	diskController *ManagedDiskController
	activeTasks    map[string]*MigrationTask
	mutex          sync.RWMutex // Ensures the activeTasks map is accessed safely
}

// NewMigrationProgressMonitor creates a new migration progress monitor
func NewMigrationProgressMonitor(kubeClient kubernetes.Interface, eventRecorder record.EventRecorder, diskController *ManagedDiskController) *MigrationProgressMonitor {
	ctx, cancel := context.WithCancel(context.Background())
	return &MigrationProgressMonitor{
		publishCtx: ctx, stopPublishing: cancel, pending: make(map[string]bool),
		kubeClient:     kubeClient,
		eventRecorder:  eventRecorder,
		diskController: diskController,
		activeTasks:    make(map[string]*MigrationTask),
	}
}

func (d *Driver) runMigrationMonitorElection(ctx context.Context) {
	m := d.migrationMonitor
	hostname, err := os.Hostname()
	if err != nil {
		klog.Errorf("Cannot start migration monitor election: %v", err)
		return
	}
	lock := &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Name: d.Name + "-migration-monitor", Namespace: metav1.NamespaceSystem},
		Client:     m.kubeClient.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: hostname + "-" + string(uuid.NewUUID())},
	}
	for ctx.Err() == nil {
		elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
			Lock: lock, LeaseDuration: 15 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 2 * time.Second,
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: func(owner context.Context) {
					m.mutex.Lock()
					if owner.Err() != nil {
						m.mutex.Unlock()
						return
					}
					m.owner = owner
					m.mutex.Unlock()
					go d.watchMigrationPVs(owner)
					wait.UntilWithContext(owner, func(ctx context.Context) {
						if err := d.recoverMigrationMonitorsFromLabels(ctx); err != nil && ctx.Err() == nil {
							klog.Errorf("Failed to recover migration monitors: %v", err)
						}
					}, 10*time.Minute)
				},
				OnStoppedLeading: func() { klog.V(2).Infof("Migration monitor %s stopped leading", lock.Identity()) },
			},
		})
		if err != nil {
			klog.Errorf("Invalid migration monitor election configuration: %v", err)
			return
		}
		elector.Run(ctx)
		// Old tasks must leave activeTasks before this replica's next recovery scan.
		if err := wait.PollUntilContextCancel(ctx, time.Second, true, func(context.Context) (bool, error) {
			m.mutex.RLock()
			defer m.mutex.RUnlock()
			return len(m.activeTasks) == 0, nil
		}); err != nil {
			return // Election context cancelled.
		}
	}
}

// StartMigrationMonitoring starts monitoring a disk migration with progress updates
func (m *MigrationProgressMonitor) StartMigrationMonitoring(ctx context.Context, isProvisioningFlow bool, diskURI, pvName string, fromSKU string, toSKU armcompute.DiskStorageAccountTypes, volumeSize int64) error {
	return m.startMigrationMonitoring(ctx, isProvisioningFlow, nil, diskURI, pvName, fromSKU, toSKU, volumeSize)
}

func (m *MigrationProgressMonitor) startMigrationMonitoring(ctx context.Context, isProvisioningFlow bool, observedPV *corev1.PersistentVolume, diskURI, pvName string, fromSKU string, toSKU armcompute.DiskStorageAccountTypes, volumeSize int64) error {
	recovery := observedPV != nil
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if recovery && (ctx.Err() != nil || m.owner == nil || m.owner.Err() != nil) {
		return nil
	}

	// Check if already monitoring this disk
	if _, exists := m.activeTasks[diskURI]; exists || (!recovery && m.pending[diskURI]) {
		klog.V(2).Infof("Migration monitoring already active for disk %s", diskURI)
		return nil
	}

	start := time.Now()
	var labeledPV *corev1.PersistentVolume
	leader := m.owner != nil && m.owner.Err() == nil
	if !recovery && (!isProvisioningFlow || !leader) {
		// A modify request must publish its marker even if this replica loses leadership.
		var uid types.UID
		publishOnce := func(ctx context.Context) error {
			pv, existed, err := m.addMigrationLabelIfNotExists(ctx, pvName, diskURI, &uid, fromSKU, toSKU, start)
			labeledPV = pv
			if err != nil || existed || pv.Spec.ClaimRef == nil {
				return err
			}
			task := &MigrationTask{Context: ctx, PVCName: pv.Spec.ClaimRef.Name, PVCNamespace: pv.Spec.ClaimRef.Namespace}
			// A notification failure must not retry a marker the leader may already have cleared.
			if err := m.emitMigrationEvent(task, corev1.EventTypeNormal, ReasonSKUMigrationStarted,
				fmt.Sprintf("Started monitoring SKU migration from %s to %s for volume %s (timeout: %v)", fromSKU, toSKU, pvName, getMigrationTimeout(volumeSize))); err != nil {
				klog.Warningf("Published migration marker for PV %s but could not report start: %v", pvName, err)
			}
			return nil
		}
		publish := func(ctx context.Context) error {
			return retry.RetryOnConflict(retry.DefaultRetry, func() error { return publishOnce(ctx) })
		}
		shouldRetry := func(err error) bool {
			if errors.Is(err, errMigrationTargetChanged) {
				return false
			}
			// A provisioning PV may not exist yet; a missing modify target is gone.
			return isProvisioningFlow || !(apierrors.IsNotFound(err) || apierrors.IsForbidden(err) ||
				apierrors.IsUnauthorized(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err))
		}
		err := publish(ctx)
		if err == nil {
			if !leader || labeledPV.Spec.ClaimRef == nil {
				return nil
			}
		} else if !shouldRetry(err) {
			return err
		} else {
			m.pending[diskURI] = true
			go func() {
				err := wait.PollUntilContextTimeout(m.publishCtx, migrationCheckInterval, maxMigrationTimeout, true, func(ctx context.Context) (bool, error) {
					err := publish(ctx)
					if err != nil {
						if !shouldRetry(err) {
							return false, err
						}
						klog.V(2).Infof("Retrying migration label for PV %s: %v", pvName, err)
					}
					return err == nil, nil
				})
				m.mutex.Lock()
				defer m.mutex.Unlock()
				delete(m.pending, diskURI)
				if err != nil && m.publishCtx.Err() == nil {
					klog.Errorf("Failed to publish migration for PV %s: %v", pvName, err)
				}
			}()
			return nil
		}
	}

	var pvcName, pvcNamespace string
	var pvUID types.UID
	labelExisted := recovery || labeledPV != nil

	if !isProvisioningFlow && pvName != "" {
		// Get PV to find associated PVC
		pv := labeledPV
		if recovery {
			var err error
			pv, err = m.kubeClient.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("failed to get PV %s: %w", pvName, err)
			}
		}
		// Check if PV has a claim reference
		if pv.Spec.ClaimRef == nil {
			klog.V(2).Infof("PV %s has no claim reference, skipping migration monitoring", pvName)
			return nil
		}

		pvcName = pv.Spec.ClaimRef.Name
		pvcNamespace = pv.Spec.ClaimRef.Namespace
		pvUID = pv.UID
		if recovery {
			if pv.UID != observedPV.UID || pv.Spec.CSI == nil || !strings.EqualFold(pv.Spec.CSI.VolumeHandle, diskURI) {
				return nil
			}
			if pv.Labels[LabelMigrationInProgress] != "true" {
				if !pendingRestoreMigration(pv) {
					return nil
				}
				attrs := pv.Spec.CSI.VolumeAttributes
				stamp, err := time.Parse(time.RFC3339Nano, attrs[migrationStartedAt])
				if err != nil {
					return fmt.Errorf("invalid migration start time on PV %s: %w", pvName, err)
				}
				start = stamp
				fromSKU = attrs[migrationSourceSKU]
				setMigrationLabel(pv, fromSKU, toSKU, start)
				// Consume the immutable restore intent in the same write as the active label.
				pv.Annotations[migrationRestoreAccepted] = "true"
				if _, err := m.kubeClient.CoreV1().PersistentVolumes().Update(ctx, pv, metav1.UpdateOptions{}); err != nil {
					return err
				}
				labelExisted = false
			}
			labeledPV = pv
		}
	}

	// Calculate timeout based on volume size
	migrationTimeout := getMigrationTimeout(volumeSize)

	// Create task context with calculated timeout
	taskCtx, cancelFunc := context.WithCancel(m.owner)

	task := &MigrationTask{
		DiskURI:              diskURI,
		PVName:               pvName,
		PVUID:                pvUID,
		PVCName:              pvcName,
		PVCNamespace:         pvcNamespace,
		FromSKU:              fromSKU,
		ToSKU:                toSKU,
		StartTime:            start,
		LastReportedProgress: 0,
		Context:              taskCtx,
		CancelFunc:           cancelFunc,
		VolumeSize:           volumeSize,
		MigrationTimeout:     migrationTimeout,
		PVLabeled:            false,
	}

	task.mutex.Lock()
	defer task.mutex.Unlock()

	// Add label to PV to track migration state and check if it was already present
	var err error
	if labeledPV == nil {
		labeledPV, labelExisted, err = m.addMigrationLabelIfNotExists(ctx, pvName, diskURI, &task.PVUID, fromSKU, toSKU, start)
		if errors.Is(err, errMigrationTargetChanged) {
			cancelFunc()
			return err
		}
	}
	if err != nil {
		klog.Warningf("Failed to add migration label to PV %s: %v", pvName, err)
	} else {
		if labelExisted {
			task.restoreMigrationMetadata(labeledPV)
		}
		task.PVLabeled = true
	}

	// Start async monitoring
	m.activeTasks[diskURI] = task
	go m.monitorMigrationProgress(task)

	// Log the timeout being used
	klog.V(2).Infof("Using migration timeout of %v for volume %s", migrationTimeout, pvName)

	// Only emit start event if label was not already present (new migration)
	if !isProvisioningFlow && !labelExisted {
		_ = m.emitMigrationEvent(task, corev1.EventTypeNormal, ReasonSKUMigrationStarted,
			fmt.Sprintf("Started monitoring SKU migration from %s to %s for volume %s (timeout: %v)", fromSKU, toSKU, pvName, migrationTimeout))
		klog.V(2).Infof("Started migration monitoring for disk %s (%s -> %s)", pvName, fromSKU, toSKU)
	} else {
		klog.V(2).Infof("Resumed migration monitoring for disk %s (%s -> %s)", pvName, fromSKU, toSKU)
	}

	return nil
}

// monitorMigrationProgress monitors the progress of a disk migration using PollUntilContextTimeout
func (m *MigrationProgressMonitor) monitorMigrationProgress(task *MigrationTask) {
	uid := task.PVUID

	isPvcInfoEmpty := func() bool {
		task.mutex.RLock()
		defer task.mutex.RUnlock()
		return (task.PVCName == "" || task.PVCNamespace == "")
	}

	// Poll condition function
	pollCondition := func(ctx context.Context) (bool, error) {
		if task.Cancelled.Load() || task.Context.Err() != nil {
			klog.Infof("Migration monitoring for disk %s cancelled", task.DiskURI)
			return true, nil // Stop polling if cancelled
		}

		// Check if we've exceeded max migration timeout
		if time.Since(task.StartTime) >= maxMigrationTimeout {
			if err := m.removeMigrationLabel(task); err != nil && !apierrors.IsNotFound(err) {
				return false, fmt.Errorf("failed to retire expired migration for PV %s: %w", task.PVName, err)
			}
			_ = m.emitMigrationEvent(task, corev1.EventTypeWarning, ReasonSKUMigrationTimeout,
				fmt.Sprintf("Stopping monitoring the migration for the disk %s after waiting for %vh", task.DiskURI, maxMigrationTimeout.Hours()))
			klog.Warningf("Migration monitoring for disk %s cancelling after waiting for %vh", task.DiskURI, maxMigrationTimeout.Hours())
			return true, fmt.Errorf("maximum migration timeout exceeded")
		}

		// when a volume is created from a snapshot, the PV will be created by external provisioner
		// & so we could not have added the label from StartMigrationMonitoring(), so we will try here
		if !task.PVLabeled {
			pv, existed, err := m.addMigrationLabelIfNotExists(task.Context, task.PVName, task.DiskURI, &uid, task.FromSKU, task.ToSKU, task.StartTime)
			if errors.Is(err, errMigrationTargetChanged) {
				return false, err
			}
			if err != nil {
				klog.Warningf("Failed to add migration label to PV %s: %v", task.PVName, err)
			} else {
				task.mutex.Lock()
				if existed {
					task.restoreMigrationMetadata(pv)
				}
				task.PVLabeled = true
				task.PVUID = uid
				task.mutex.Unlock()
			}
		}

		// During provisioning flow, we may not have PVC name and namespace in provisioning context,
		// so we would not have emitted the events
		if task.PVLabeled && isPvcInfoEmpty() {
			// Get PV to find associated PVC
			pv, err := m.kubeClient.CoreV1().PersistentVolumes().Get(task.Context, task.PVName, metav1.GetOptions{})
			if err == nil && pv.Spec.ClaimRef != nil {
				task.mutex.Lock()
				task.PVCName = pv.Spec.ClaimRef.Name
				task.PVCNamespace = pv.Spec.ClaimRef.Namespace
				task.mutex.Unlock()
				_ = m.emitMigrationEvent(task, corev1.EventTypeNormal, ReasonSKUMigrationStarted,
					fmt.Sprintf(
						"Started monitoring SKU migration from %s to %s for volume %s (timeout: %v)",
						task.FromSKU, task.ToSKU, task.PVName, task.MigrationTimeout))
				klog.V(2).Infof("Started migration monitoring for disk %s (%s -> %s)", task.PVName, task.FromSKU, task.ToSKU)
			}
		}

		// Check migration progress
		completed, err := m.checkMigrationProgress(ctx, task)
		if err != nil {
			klog.Warningf("Progress check error for disk %s (will retry): %v", task.DiskURI, err)
			return false, nil // Continue polling on transient errors
		}

		if completed && task.Context.Err() == nil {
			// Migration completed successfully
			if err := m.emitMigrationEvent(task, corev1.EventTypeNormal, ReasonSKUMigrationCompleted,
				fmt.Sprintf("Successfully completed SKU migration from %s to %s for volume %s (duration: %v)",
					task.FromSKU, task.ToSKU, task.PVName, time.Since(task.StartTime))); err != nil {
				klog.Errorf("Failed to emit completion event for disk %s: %v", task.DiskURI, err)
			}
			klog.V(2).Infof("Migration completed for disk %s in %v", task.DiskURI, time.Since(task.StartTime))

			// Remove label when migration completes
			if err := m.removeMigrationLabel(task); err != nil {
				klog.Warningf("Failed to remove migration label from PV %s: %v", task.PVName, err)
			}
			return true, nil // Stop polling - migration completed
		}

		return false, nil // Continue polling
	}

	// Start polling with the migration timeout
	pollErr := wait.PollUntilContextTimeout(task.Context, migrationCheckInterval, time.Until(task.StartTime.Add(task.MigrationTimeout)), true, pollCondition)

	// Handle different timeout/error scenarios
	if pollErr != nil {
		// Check if this is the initial migration timeout (not max timeout)
		if pollErr == context.DeadlineExceeded && task.Context.Err() == nil {
			// Initial migration timeout exceeded, but continue monitoring until max timeout
			_ = m.emitMigrationEvent(task, corev1.EventTypeWarning, ReasonSKUMigrationTimeout,
				fmt.Sprintf("Migration taking too long (running %v hours) for volume %s", task.MigrationTimeout.Hours(), task.PVName))
			klog.Warningf("Migration taking too long (running %v hours) for disk %s", task.MigrationTimeout.Hours(), task.DiskURI)
			task.mutex.Lock()
			task.Timedout = true
			task.mutex.Unlock()

			// Continue monitoring until max timeout with buffer of 5 minutes to ensure the task is not prematurely cancelled
			remaining := maxMigrationTimeout - time.Since(task.StartTime) + (migrationCheckInterval * 5)
			if remaining > (migrationCheckInterval * 5) {
				// Continue polling with extended timeout
				extendedPollErr := wait.PollUntilContextTimeout(task.Context, migrationCheckInterval, remaining, true, pollCondition)
				if extendedPollErr != nil {
					if wait.Interrupted(extendedPollErr) {
						klog.Infof("Extended migration monitoring for disk %s cancelled", task.DiskURI)
					} else {
						klog.Errorf("Extended migration monitoring for disk %s failed: %v", task.DiskURI, extendedPollErr)
					}
				}
			}
		} else {
			// Other error scenarios
			klog.Errorf("Migration monitoring for disk %s failed with error: %v", task.DiskURI, pollErr)
		}
	}

	m.mutex.Lock()
	defer m.mutex.Unlock()
	delete(m.activeTasks, task.DiskURI)
	task.CancelFunc()
}

// checkMigrationProgress checks the current progress of a disk migration
func (m *MigrationProgressMonitor) checkMigrationProgress(ctx context.Context, task *MigrationTask) (bool, error) {
	// Get current disk state
	disk, err := m.diskController.GetDiskByURI(ctx, task.DiskURI)
	if err != nil {
		return false, fmt.Errorf("failed to get disk %s: %v", task.DiskURI, err)
	}

	// A nil CompletionPercent means there is no pending background copy for the
	// disk - the same "done" state the Azure portal shows - whether the copy
	// finished or there was nothing to copy in the first place.
	var completionPercent float32
	if disk.Properties != nil {
		if disk.Properties.CompletionPercent != nil {
			completionPercent = *disk.Properties.CompletionPercent
		} else {
			klog.V(2).Infof("disk(%s) has no CompletionPercent, treating migration as complete", task.DiskURI)
			completionPercent = 100
		}
	}

	// Report progress if significant milestone reached
	if m.shouldReportProgress(completionPercent, task.LastReportedProgress) {
		_ = m.emitMigrationEvent(task, corev1.EventTypeNormal, ReasonSKUMigrationProgress,
			fmt.Sprintf("Migration progress: %.1f%% complete for volume %s (elapsed: %v)",
				completionPercent, task.PVName, time.Since(task.StartTime)))
		task.mutex.Lock()
		task.LastReportedProgress = completionPercent
		task.mutex.Unlock()
		klog.V(2).Infof("Migration progress for disk %s: %.1f%% complete", task.DiskURI, completionPercent)
	}

	return completionPercent >= 100, nil
}

// shouldReportProgress determines if progress should be reported based on milestones
func (m *MigrationProgressMonitor) shouldReportProgress(current, last float32) bool {
	// Report at every 20% milestone
	currentMilestone := int(current/progressReportingThreshold) * progressReportingThreshold
	lastMilestone := int(last/progressReportingThreshold) * progressReportingThreshold

	return current < 100 && (currentMilestone > lastMilestone && currentMilestone > 0)
}

// emitMigrationEvent emits a Kubernetes event for the PersistentVolumeClaim
func (m *MigrationProgressMonitor) emitMigrationEvent(task *MigrationTask, eventType, reason, message string) error {
	if m.eventRecorder == nil || m.kubeClient == nil {
		klog.Warningf("Event recorder or kube client not available, skipping event: %s", message)
		return fmt.Errorf("event recorder or kube client not available")
	}

	// Get PersistentVolumeClaim object
	pvc, err := m.kubeClient.CoreV1().PersistentVolumeClaims(task.PVCNamespace).Get(task.Context, task.PVCName, metav1.GetOptions{})
	if err != nil {
		klog.Errorf("Failed to get PersistentVolumeClaim %s/%s for event emission: %v", task.PVCNamespace, task.PVCName, err)
		// if error is not found, lets exit the migration go routine
		if apierrors.IsNotFound(err) {
			return err
		}
		return nil
	}

	// Emit event on the PersistentVolumeClaim
	if err := task.Context.Err(); err != nil {
		return err
	}
	m.eventRecorder.Event(pvc, eventType, reason, message)
	klog.V(4).Infof("Emitted event for PVC %s/%s: %s - %s", task.PVCNamespace, task.PVCName, reason, message)
	return nil
}

// addMigrationLabelIfNotExists adds migration label to the PersistentVolume if it doesn't already exist
// Returns true if label already existed, false if it was newly added
func (m *MigrationProgressMonitor) addMigrationLabelIfNotExists(ctx context.Context, pvName, diskURI string, uid *types.UID, fromSKU string, toSKU armcompute.DiskStorageAccountTypes, start time.Time) (*corev1.PersistentVolume, bool, error) {
	pv, err := m.kubeClient.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		return nil, false, err
	}

	if pv.Spec.CSI == nil || !strings.EqualFold(pv.Spec.CSI.VolumeHandle, diskURI) || (*uid != "" && pv.UID != *uid) {
		return nil, false, fmt.Errorf("%w: PV %s no longer identifies disk %s", errMigrationTargetChanged, pvName, diskURI)
	}
	// Pin the first matching PV even if its Update fails and we retry by name.
	*uid = pv.UID

	// Check if migration label already exists
	if pv.Labels != nil {
		if value, exists := pv.Labels[LabelMigrationInProgress]; exists && value == "true" {
			klog.V(2).Infof("Migration label already exists for PV %s (%s -> %s)", pvName, fromSKU, toSKU)
			return pv, true, nil
		}
	}

	setMigrationLabel(pv, fromSKU, toSKU, start)
	_, err = m.kubeClient.CoreV1().PersistentVolumes().Update(ctx, pv, metav1.UpdateOptions{})
	return pv, false, err
}

func setMigrationLabel(pv *corev1.PersistentVolume, fromSKU string, toSKU armcompute.DiskStorageAccountTypes, start time.Time) {
	if pv.Labels == nil {
		pv.Labels = make(map[string]string)
	}

	pv.Labels[LabelMigrationInProgress] = "true"
	if pv.Annotations == nil {
		pv.Annotations = make(map[string]string)
	}
	pv.Annotations[migrationSourceSKU] = fromSKU
	pv.Annotations[migrationTargetSKU] = string(toSKU)
	pv.Annotations[migrationStartedAt] = start.UTC().Format(time.RFC3339Nano)
}

func (task *MigrationTask) restoreMigrationMetadata(pv *corev1.PersistentVolume) {
	// Older or manually labeled PVs have no annotations; keep their existing defaults.
	if source := pv.Annotations[migrationSourceSKU]; source != "" {
		task.FromSKU = source
	}
	if target := pv.Annotations[migrationTargetSKU]; target != "" {
		task.ToSKU = armcompute.DiskStorageAccountTypes(target)
	}
	if value := pv.Annotations[migrationStartedAt]; value != "" {
		if start, err := time.Parse(time.RFC3339Nano, value); err == nil {
			task.StartTime = start
		} else {
			klog.Warningf("Ignoring invalid migration start time on PV %s: %v", pv.Name, err)
		}
	}
}

// removeMigrationLabel removes migration label from the PersistentVolume
func (m *MigrationProgressMonitor) removeMigrationLabel(task *MigrationTask) error {
	pv, err := m.kubeClient.CoreV1().PersistentVolumes().Get(task.Context, task.PVName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if pv.UID != task.PVUID || pv.Spec.CSI == nil || !strings.EqualFold(pv.Spec.CSI.VolumeHandle, task.DiskURI) {
		klog.V(2).Infof("Skipping migration cleanup for disk %s: PV %s no longer matches the monitored volume", task.DiskURI, task.PVName)
		return nil
	}
	if stamp := pv.Annotations[migrationStartedAt]; stamp != "" {
		if start, err := time.Parse(time.RFC3339Nano, stamp); err == nil && !start.Equal(task.StartTime) {
			klog.V(2).Infof("Skipping migration cleanup for PV %s: a newer attempt is marked", pv.Name)
			return nil
		}
	}

	delete(pv.Labels, LabelMigrationInProgress)
	delete(pv.Annotations, migrationSourceSKU)
	delete(pv.Annotations, migrationTargetSKU)
	delete(pv.Annotations, migrationStartedAt)

	_, err = m.kubeClient.CoreV1().PersistentVolumes().Update(task.Context, pv, metav1.UpdateOptions{})
	return err
}

// GetActiveMigrations returns currently active migration tasks
// GetActiveMigrations returns currently active migration tasks
func (m *MigrationProgressMonitor) GetActiveMigrations() map[string]*MigrationTask {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	result := make(map[string]*MigrationTask)
	for k, v := range m.activeTasks {
		// Create a new task with copied values instead of copying the entire struct
		v.mutex.RLock()
		taskCopy := &MigrationTask{
			DiskURI:              v.DiskURI,
			PVName:               v.PVName,
			PVUID:                v.PVUID,
			PVCName:              v.PVCName,
			PVCNamespace:         v.PVCNamespace,
			FromSKU:              v.FromSKU,
			ToSKU:                v.ToSKU,
			StartTime:            v.StartTime,
			LastReportedProgress: v.LastReportedProgress,
			Context:              v.Context,
			CancelFunc:           v.CancelFunc,
			VolumeSize:           v.VolumeSize,
			MigrationTimeout:     v.MigrationTimeout,
			Timedout:             v.Timedout,
			// For atomic.Bool, create a new one with the current value
		}
		taskCopy.Cancelled.Store(v.Cancelled.Load())
		v.mutex.RUnlock()
		result[k] = taskCopy
	}
	return result
}

// IsMigrationActive checks if migration is currently being monitored for a disk
func (m *MigrationProgressMonitor) IsMigrationActive(diskURI string) bool {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	_, exists := m.activeTasks[diskURI]
	return exists
}

// Stop stops all active migration monitoring tasks
func (m *MigrationProgressMonitor) Stop() {
	m.stopPublishing()
	func() {
		m.mutex.RLock()
		tasks := m.activeTasks
		defer m.mutex.RUnlock()

		for _, task := range tasks {
			task.mutex.Lock()
			if task.CancelFunc != nil && !task.Cancelled.Load() {
				task.Cancelled.Store(true) // Mark task as cancelled
				task.CancelFunc()
				task.Context.Done() // Ensure context is cancelled
			}
			task.mutex.Unlock()
		}
	}()

	// Wait for up to 2 minutes for all tasks to be cleaned up
	ctx, cancel := context.WithTimeout(context.Background(), 2*migrationCheckInterval)
	defer cancel()

	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 2*migrationCheckInterval, true, func(ctx context.Context) (bool, error) {
		if ctx.Err() != nil {
			klog.V(2).Infof("Migration monitoring stop cancelled")
			return true, nil // This WILL stop the polling
		}
		m.mutex.RLock()
		tasksRemaining := len(m.activeTasks) + len(m.pending)
		m.mutex.RUnlock()

		if tasksRemaining == 0 {
			klog.V(2).Infof("All migration tasks have been cancelled")
			return true, nil // This WILL stop the polling
		}

		klog.V(4).Infof("Still waiting for %d migration tasks to finish", tasksRemaining)
		return false, nil // Continue polling
	})

	if err != nil {
		m.mutex.RLock()
		remaining := len(m.activeTasks)
		m.mutex.RUnlock()

		if remaining > 0 {
			klog.Warningf("Stop timeout: %d migration tasks still active", remaining)
		}
	}

	klog.V(2).Infof("Stopped all active migration monitoring tasks")
}

func (d *Driver) watchMigrationPVs(ctx context.Context) {
	informer := coreinformers.NewPersistentVolumeInformer(d.cloud.KubeClient, 0, nil)
	observe := func(obj interface{}) {
		pv := obj.(*corev1.PersistentVolume)
		d.recoverMigrationPV(ctx, pv)
	}
	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    observe,
		UpdateFunc: func(_, obj interface{}) { observe(obj) },
	})
	if err != nil {
		klog.Errorf("Cannot watch migration PVs: %v", err)
		return
	}
	informer.RunWithContext(ctx)
}

func (d *Driver) recoverMigrationMonitorsFromLabels(ctx context.Context) error {
	pvList, err := d.cloud.KubeClient.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}

	for i := range pvList.Items {
		d.recoverMigrationPV(ctx, &pvList.Items[i])
	}
	return nil
}

func pendingRestoreMigration(pv *corev1.PersistentVolume) bool {
	return pv.Spec.CSI != nil && pv.Spec.CSI.VolumeAttributes[migrationSourceSKU] != "" &&
		pv.Spec.CSI.VolumeAttributes[migrationStartedAt] != "" && pv.Annotations[migrationRestoreAccepted] != "true"
}

func (d *Driver) recoverMigrationPV(ctx context.Context, pv *corev1.PersistentVolume) {
	if pv.Labels[LabelMigrationInProgress] != "true" && !pendingRestoreMigration(pv) {
		return
	}
	// Get the associated PVC
	if pv.Spec.ClaimRef == nil {
		klog.V(2).Infof("PV %s has no claim reference, skipping recovery", pv.Name)
		return
	}

	// Check if it's an Azure disk CSI volume
	if pv.Spec.CSI != nil && pv.Spec.CSI.Driver == d.Name {
		diskURI := pv.Spec.CSI.VolumeHandle

		klog.V(3).Infof("Recovering migration monitor for PV: %s", pv.Name)

		fromSKU := pv.Annotations[migrationSourceSKU]
		if fromSKU == "" {
			fromSKU = string(armcompute.DiskStorageAccountTypesPremiumLRS)
		}
		toSKU := armcompute.DiskStorageAccountTypesPremiumV2LRS

		// The provisioning SKU may predate this migration; use it only for legacy label-only PVs.
		if pv.Spec.CSI.VolumeAttributes != nil && pv.Annotations[migrationTargetSKU] == "" && !pendingRestoreMigration(pv) {
			if sku, exists := azureutils.ParseDiskParametersForKey(pv.Spec.CSI.VolumeAttributes, "storageAccountType"); exists {
				if !strings.EqualFold(sku, string(fromSKU)) && !strings.EqualFold(sku, string(toSKU)) {
					return
				}
			}
			if sku, exists := azureutils.ParseDiskParametersForKey(pv.Spec.CSI.VolumeAttributes, "skuName"); exists {
				if !strings.EqualFold(sku, string(fromSKU)) && !strings.EqualFold(sku, string(toSKU)) {
					return
				}
			}
		}

		storageQtyVal := pv.Spec.Capacity[corev1.ResourceStorage]
		storageQty := &storageQtyVal
		volumeSizeInBytes := storageQty.Value()

		if err := d.migrationMonitor.startMigrationMonitoring(ctx, false, pv, diskURI, pv.Name, fromSKU, toSKU, volumeSizeInBytes); err != nil {
			klog.Errorf("Failed to recover migration for PV %s: %v", pv.Name, err)
		}
	}
}
