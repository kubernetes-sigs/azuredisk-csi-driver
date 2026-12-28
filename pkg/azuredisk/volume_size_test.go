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
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	consts "sigs.k8s.io/azuredisk-csi-driver/pkg/azureconstants"
	volumehelper "sigs.k8s.io/azuredisk-csi-driver/pkg/util"
)

func TestGetCreateVolumeSizeGiB(t *testing.T) {
	const gib = volumehelper.GiB
	const minimum = consts.PerformancePlusMinimumDiskSizeGiB
	for _, tc := range []struct {
		name            string
		required, limit int64
		performancePlus bool
		wantGiB         int
		wantCode        codes.Code
	}{
		{name: "negative required bytes", required: -1, wantCode: codes.InvalidArgument},
		{name: "negative limit bytes", limit: -1, wantCode: codes.InvalidArgument},
		{name: "no limit", required: gib + 1, wantGiB: 2},
		{name: "exact limit after rounding", required: gib + 1, limit: 2 * gib, wantGiB: 2},
		{name: "non-integral limit with room", required: gib + 1, limit: 2*gib + 1, wantGiB: 2},
		{name: "rounded size exceeds limit", required: gib + 1, limit: 2*gib - 1, wantCode: codes.OutOfRange},
		{name: "minimum fits", limit: gib, wantGiB: 1},
		{name: "minimum exceeds limit", limit: gib - 1, wantCode: codes.OutOfRange},
		{name: "PerformancePlus minimum fits", required: gib, limit: minimum * gib, performancePlus: true, wantGiB: minimum},
		{name: "PerformancePlus minimum exceeds limit", required: gib, limit: minimum*gib - 1, performancePlus: true, wantCode: codes.OutOfRange},
		{name: "lower bound exceeds whole GiB limit", required: 2 * gib, limit: gib, wantCode: codes.InvalidArgument},
		{name: "invalid range", required: 2 * gib, limit: 2*gib - 1, wantCode: codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			size, err := getCreateVolumeSizeGiB(tc.required, tc.limit, tc.performancePlus)
			if size != tc.wantGiB || status.Code(err) != tc.wantCode {
				t.Errorf("got (%d, %v), want (%d, %v)", size, err, tc.wantGiB, tc.wantCode)
			}
		})
	}
}
