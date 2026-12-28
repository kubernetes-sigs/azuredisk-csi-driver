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

package azuredisk

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"

	consts "sigs.k8s.io/azuredisk-csi-driver/pkg/azureconstants"
	volumehelper "sigs.k8s.io/azuredisk-csi-driver/pkg/util"
)

// getCreateVolumeSizeGiB applies the disk size minimum before checking the CSI byte limit.
func getCreateVolumeSizeGiB(capacityBytes, limitBytes int64, performancePlus bool) (int, error) {
	if capacityBytes < 0 || limitBytes < 0 {
		return 0, status.Error(codes.InvalidArgument, "capacity bounds must be nonnegative")
	}
	requestGiB := int(volumehelper.RoundUpGiB(capacityBytes))

	if performancePlus && requestGiB < consts.PerformancePlusMinimumDiskSizeGiB {
		klog.Warningf("using PerformancePlus, increasing requested disk size from %vGiB to %vGiB (minimal size for PerformancePlus feature)", requestGiB, consts.PerformancePlusMinimumDiskSizeGiB)
		requestGiB = consts.PerformancePlusMinimumDiskSizeGiB
	}
	if requestGiB < consts.MinimumDiskSizeGiB {
		klog.Infof("increasing requested disk size from %vGiB to %vGiB (minimal disk size)", requestGiB, consts.MinimumDiskSizeGiB)
		requestGiB = consts.MinimumDiskSizeGiB
	}

	// The limit can accommodate only whole GiB, even if the request rounds up.
	if limitBytes > 0 && int64(requestGiB) > volumehelper.BytesToGiB(limitBytes) {
		code := codes.OutOfRange
		if capacityBytes > limitBytes {
			code = codes.InvalidArgument
		}
		return 0, status.Errorf(code, "disk size %d GiB exceeds the limit of %d bytes", requestGiB, limitBytes)
	}
	return requestGiB, nil
}
