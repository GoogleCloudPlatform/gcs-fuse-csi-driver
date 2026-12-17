/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package csimounter

import (
	"testing"
	"time"

	"k8s.io/mount-utils"
)

type spyForceMounter struct {
	*mount.FakeMounter
	mountCalled bool
}

func (s *spyForceMounter) MountSensitiveWithoutSystemdWithMountFlags(source, target, fstype string, options, sensitiveOptions, mountFlags []string) error {
	s.mountCalled = true
	return s.FakeMounter.MountSensitiveWithoutSystemdWithMountFlags(source, target, fstype, options, sensitiveOptions, mountFlags)
}

func (s *spyForceMounter) UnmountWithForce(target string, _ time.Duration) error {
	return s.FakeMounter.Unmount(target)
}

func TestMounterMountValidation(t *testing.T) {
	t.Parallel()

	const validTarget = "/var/lib/kubelet/pods/test-pod/volumes/kubernetes.io~csi/test-vol/mount"

	testCases := []struct {
		name   string
		source string
		target string
	}{
		{name: "empty_source", source: "", target: validTarget},
		{name: "source_short_flag", source: "-o", target: validTarget},
		{name: "source_long_flag", source: "--target=/tmp", target: validTarget},
		{name: "source_short_flag_with_path", source: "-T/tmp/custom", target: validTarget},
		{name: "source_uppercase", source: "My-Bucket", target: validTarget},
		{name: "source_path_separator", source: "bucket/sub", target: validTarget},
		{name: "source_colon_suffix", source: "my-bucket:12345", target: validTarget},
		{name: "source_too_short", source: "ab", target: validTarget},
		{name: "empty_target", source: "my-bucket", target: ""},
		{name: "relative_target", source: "my-bucket", target: "relative/mount"},
		{name: "dot_relative_target", source: "my-bucket", target: "./mount"},
		{name: "flag_like_target", source: "my-bucket", target: "--target=/tmp"},
		{name: "short_flag_target_with_dynamic_source", source: "_", target: "-a"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spy := &spyForceMounter{FakeMounter: mount.NewFakeMounter(nil)}
			m := &Mounter{MounterForceUnmounter: spy}

			if err := m.Mount(tc.source, tc.target, "fuse", nil); err == nil {
				t.Errorf("Mount(%q, %q) = nil, want non-nil error", tc.source, tc.target)
			}
			if spy.mountCalled {
				t.Errorf("Mount(%q, %q) invoked underlying mount binary, want rejected before mount", tc.source, tc.target)
			}
		})
	}
}
