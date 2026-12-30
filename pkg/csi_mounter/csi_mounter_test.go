/*
Copyright 2018 The Kubernetes Authors.
Copyright 2022 Google LLC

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
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"golang.org/x/sys/unix"
	"k8s.io/mount-utils"
)

var defaultCsiMountOptions = []string{
	"nodev",
	"nosuid",
	"allow_other",
	"default_permissions",
	"rootmode=40000",
	fmt.Sprintf("user_id=%d", os.Getuid()),
	fmt.Sprintf("group_id=%d", os.Getgid()),
}

func TestPrepareMountArgs(t *testing.T) {
	t.Parallel()

	pageSizeKB := max(minPageSizeKB, int64(os.Getpagesize()/util.KiB))

	testCases := []struct {
		name                        string
		inputMountOptions           []string
		expectedCsiMountOptions     []string
		expectedSidecarMountOptions []string
		expectedSysfsBDI            map[string]int64
		expectedFuseMaxPagesLimit   *int64
		expectErr                   bool
	}{
		{
			name:                        "should return valid options correctly with empty input",
			inputMountOptions:           []string{},
			expectedCsiMountOptions:     defaultCsiMountOptions,
			expectedSidecarMountOptions: []string{},
			expectedSysfsBDI:            map[string]int64{},
		},
		{
			name:                        "should return valid options correctly with CSI mount options only",
			inputMountOptions:           []string{"ro", "o=noexec", "o=noatime", "o=invalid"},
			expectedCsiMountOptions:     append(defaultCsiMountOptions, "ro", "noexec", "noatime"),
			expectedSidecarMountOptions: []string{},
			expectedSysfsBDI:            map[string]int64{},
		},
		{
			name:                        "should return valid options correctly with sidecar mount options only",
			inputMountOptions:           []string{"implicit-dirs", "max-conns-per-host=10"},
			expectedCsiMountOptions:     defaultCsiMountOptions,
			expectedSidecarMountOptions: []string{"implicit-dirs", "max-conns-per-host=10"},
			expectedSysfsBDI:            map[string]int64{},
		},
		{
			name:                        "should return valid options correctly with CSI and sidecar mount options",
			inputMountOptions:           []string{"ro", "implicit-dirs", "max-conns-per-host=10", "o=noexec", "o=noatime", "o=invalid"},
			expectedCsiMountOptions:     append(defaultCsiMountOptions, "ro", "noexec", "noatime"),
			expectedSidecarMountOptions: []string{"implicit-dirs", "max-conns-per-host=10"},
			expectedSysfsBDI:            map[string]int64{},
		},
		{
			name:                        "should return valid options correctly with CSI and sidecar mount options with read ahead configs",
			inputMountOptions:           []string{"ro", "implicit-dirs", "max-conns-per-host=10", "o=noexec", "o=noatime", "o=invalid", "read_ahead_kb=4096"},
			expectedCsiMountOptions:     append(defaultCsiMountOptions, "ro", "noexec", "noatime"),
			expectedSidecarMountOptions: []string{"implicit-dirs", "max-conns-per-host=10"},
			expectedSysfsBDI:            map[string]int64{"read_ahead_kb": 4096},
		},
		{
			name:              "invalid read ahead - not int",
			inputMountOptions: append(defaultCsiMountOptions, "read_ahead_kb=abc"),
			expectErr:         true,
		},
		{
			name:              "invalid read ahead - negative",
			inputMountOptions: append(defaultCsiMountOptions, "read_ahead_kb=-1"),
			expectErr:         true,
		},
		{
			name:                        "should return valid options correctly with node_fuse_max_request_limit_kb",
			inputMountOptions:           []string{"ro", "implicit-dirs", "node_fuse_max_request_limit_kb=8192"},
			expectedCsiMountOptions:     append(defaultCsiMountOptions, "ro"),
			expectedSidecarMountOptions: []string{"implicit-dirs"},
			expectedSysfsBDI:            map[string]int64{},
			expectedFuseMaxPagesLimit:   ptr(8192 / pageSizeKB),
		},
		{
			name:              "invalid node_fuse_max_request_limit_kb - not int",
			inputMountOptions: []string{"node_fuse_max_request_limit_kb=abc"},
			expectErr:         true,
		},
		{
			name:              "invalid node_fuse_max_request_limit_kb - negative",
			inputMountOptions: []string{"node_fuse_max_request_limit_kb=-100"},
			expectErr:         true,
		},
		{
			name:                        "should return valid options correctly with node_fuse_max_request_limit_kb - not multiple of page size (ceil up)",
			inputMountOptions:           []string{"node_fuse_max_request_limit_kb=8193"},
			expectedCsiMountOptions:     defaultCsiMountOptions,
			expectedSidecarMountOptions: []string{},
			expectedSysfsBDI:            map[string]int64{},
			expectedFuseMaxPagesLimit:   ptr(util.CeilDiv64(8193, pageSizeKB)),
		},
		{
			name:                        "should return valid options correctly with node_fuse_max_request_limit_kb at maximum allowed limit",
			inputMountOptions:           []string{fmt.Sprintf("node_fuse_max_request_limit_kb=%d", maxFuseMaxPagesLimit*pageSizeKB)},
			expectedCsiMountOptions:     defaultCsiMountOptions,
			expectedSidecarMountOptions: []string{},
			expectedSysfsBDI:            map[string]int64{},
			expectedFuseMaxPagesLimit:   ptr(int64(maxFuseMaxPagesLimit)),
		},
		{
			name:              "invalid node_fuse_max_request_limit_kb - exceeds max limit",
			inputMountOptions: []string{fmt.Sprintf("node_fuse_max_request_limit_kb=%d", maxFuseMaxPagesLimit*pageSizeKB+1)},
			expectErr:         true,
		},
		{
			name:                        "should return valid options correctly with node_fuse_max_request_limit_kb=0",
			inputMountOptions:           []string{"node_fuse_max_request_limit_kb=0"},
			expectedCsiMountOptions:     defaultCsiMountOptions,
			expectedSidecarMountOptions: []string{},
			expectedSysfsBDI:            map[string]int64{},
			expectedFuseMaxPagesLimit:   ptr(int64(0)),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			t.Logf("test case: %s", tc.name)

			c, s, sysfsBDI, fuseMaxPagesLimit, err := prepareMountOptions(tc.inputMountOptions)

			if tc.expectErr && err == nil {
				t.Errorf("test %q failed: expected an error, but got nil", tc.name)

				return
			}
			if !tc.expectErr && err != nil {
				t.Errorf("test %q failed: unexpected error: %v", tc.name, err)

				return
			}
			if tc.expectErr {
				return
			}

			if !reflect.DeepEqual(countOptionOccurrence(c), countOptionOccurrence(tc.expectedCsiMountOptions)) {
				t.Errorf("Got options %v, but expected %v", c, tc.expectedCsiMountOptions)
			}

			if !reflect.DeepEqual(countOptionOccurrence(s), countOptionOccurrence(tc.expectedSidecarMountOptions)) {
				t.Errorf("Got options %v, but expected %v", s, tc.expectedSidecarMountOptions)
			}

			if !reflect.DeepEqual(sysfsBDI, tc.expectedSysfsBDI) {
				t.Errorf("Got sysfsBDI %v, expected %v", sysfsBDI, tc.expectedSysfsBDI)
			}

			expectedPages := util.CeilDiv64(defaultNodeFuseMaxRequestLimitKB, pageSizeKB)
			if tc.expectedFuseMaxPagesLimit != nil {
				expectedPages = *tc.expectedFuseMaxPagesLimit
			}
			if fuseMaxPagesLimit != expectedPages {
				t.Errorf("Got fuseMaxPagesLimit %d, expected %d", fuseMaxPagesLimit, expectedPages)
			}
		})
	}
}

func countOptionOccurrence(options []string) map[string]int {
	dict := make(map[string]int)
	for _, o := range options {
		dict[o]++
	}

	return dict
}

func TestCheckForKernelReader(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		options  []string
		expected bool
	}{
		{
			name:     "empty options",
			options:  []string{},
			expected: false,
		},
		{
			name:     "unrelated options",
			options:  []string{"ro", "implicit-dirs", "node_fuse_max_request_limit_kb=8192"},
			expected: false,
		},
		{
			name:     "enable-kernel-reader flag only",
			options:  []string{"enable-kernel-reader"},
			expected: true,
		},
		{
			name:     "enable-kernel-reader=true flag",
			options:  []string{"enable-kernel-reader=true"},
			expected: true,
		},
		{
			name:     "enable-kernel-reader=false flag",
			options:  []string{"enable-kernel-reader=false"},
			expected: false,
		},
		{
			name:     "file-system:enable-kernel-reader:true config",
			options:  []string{"file-system:enable-kernel-reader:true"},
			expected: true,
		},
		{
			name:     "file-system:enable-kernel-reader:false config",
			options:  []string{"file-system:enable-kernel-reader:false"},
			expected: false,
		},
		{
			name:     "multiple options with enable-kernel-reader",
			options:  []string{"ro", "implicit-dirs", "enable-kernel-reader=true", "node_fuse_max_request_limit_kb=8192"},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := checkForKernelReader(tc.options)
			if got != tc.expected {
				t.Errorf("checkForKernelReader() = %v, expected %v", got, tc.expected)
			}
		})
	}
}

func ptr[T any](v T) *T {
	return &v
}

func TestCleanupSocketSymlinkBypass(t *testing.T) {
	t.Parallel()

	t.Run("does not unlink host file when .volumes is swapped for symlink", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		fuseSocketDir := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "vhvol"

		victimVol := filepath.Join(base, "victim", volName)
		if err := os.MkdirAll(victimVol, 0o750); err != nil {
			t.Fatalf("mkdir victimVol: %v", err)
		}
		victimSocket := filepath.Join(victimVol, socketName)
		if err := os.WriteFile(victimSocket, []byte("host-socket"), 0o600); err != nil {
			t.Fatalf("write victim socket: %v", err)
		}

		emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			t.Fatalf("mkdir emptyDirRoot: %v", err)
		}
		if err := os.Symlink(filepath.Join(base, "victim"), filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir)); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}

		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")
		emptyDirVolPath := filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir, volName)
		socketBasePath := util.GetSocketBasePath(targetPath, fuseSocketDir)
		if err := os.Symlink(emptyDirVolPath, socketBasePath); err != nil {
			t.Fatalf("create driver socketBasePath symlink: %v", err)
		}

		m := &Mounter{fuseSocketDir: fuseSocketDir}
		m.cleanupSocket(targetPath)

		if _, err := os.Lstat(victimSocket); err != nil {
			t.Fatalf("CleanupSocket unlinked host file through symlinked .volumes: %v", err)
		}
		if _, err := os.Lstat(socketBasePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected driver socketBasePath symlink to be removed, stat err=%v", err)
		}
	})

	t.Run("cleans up legitimate socket and socketBasePath symlink", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		fuseSocketDir := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "vhvol"

		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")
		emptyDirVolPath, err := util.PrepareEmptyDir(targetPath, true)
		if err != nil {
			t.Fatalf("PrepareEmptyDir: %v", err)
		}
		sockFile := filepath.Join(emptyDirVolPath, socketName)
		if err := os.WriteFile(sockFile, []byte("sock"), 0o600); err != nil {
			t.Fatalf("write sockFile: %v", err)
		}
		socketBasePath := util.GetSocketBasePath(targetPath, fuseSocketDir)
		if err := os.Symlink(emptyDirVolPath, socketBasePath); err != nil {
			t.Fatalf("create socketBasePath symlink: %v", err)
		}

		m := &Mounter{fuseSocketDir: fuseSocketDir}
		m.cleanupSocket(targetPath)

		if _, err := os.Lstat(sockFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected legitimate socket file to be removed, stat err=%v", err)
		}
		if _, err := os.Lstat(socketBasePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected socketBasePath symlink to be removed, stat err=%v", err)
		}
	})
}

func TestCreateSocketSymlinkBypassAndHappyPath(t *testing.T) {
	// Override fchown/fchownat seams so tests work without CAP_CHOWN while
	// still asserting the exact fd-pinned bind and symlink protections.
	origFchown := fchownFunc
	origFchownat := fchownatFunc
	fchownFunc = func(fd int, uid, gid int) error { return nil }
	fchownatFunc = func(dirfd int, path string, uid, gid, flags int) error { return nil }
	t.Cleanup(func() {
		fchownFunc = origFchown
		fchownatFunc = origFchownat
	})

	t.Run("rejects symlinked .volumes before socket bind or chown", func(t *testing.T) {
		base := t.TempDir()
		fuseSocketDir := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "vhvol"

		hostVictim := filepath.Join(base, "host-victim")
		if err := os.MkdirAll(filepath.Join(hostVictim, volName), 0o750); err != nil {
			t.Fatalf("mkdir hostVictim: %v", err)
		}
		emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			t.Fatalf("mkdir emptyDirRoot: %v", err)
		}
		if err := os.Symlink(hostVictim, filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir)); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}

		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")
		m := &Mounter{fuseSocketDir: fuseSocketDir}
		l, err := m.createSocket(targetPath, "[test]")
		if l != nil {
			_ = l.Close()
		}
		if err == nil || !util.IsSymlinkError(err) {
			t.Fatalf("expected symlink error from createSocket, got: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(hostVictim, volName, socketName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("socket was planted inside host victim directory through symlink (statErr=%v)", statErr)
		}
	})

	t.Run("rejects symlinked volume directory before socket bind", func(t *testing.T) {
		base := t.TempDir()
		fuseSocketDir := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "vhvol"

		hostVictim := filepath.Join(base, "host-victim")
		if err := os.MkdirAll(hostVictim, 0o750); err != nil {
			t.Fatalf("mkdir hostVictim: %v", err)
		}
		volumesDir := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir)
		if err := os.MkdirAll(volumesDir, 0o750); err != nil {
			t.Fatalf("mkdir volumesDir: %v", err)
		}
		if err := os.Symlink(hostVictim, filepath.Join(volumesDir, volName)); err != nil {
			t.Fatalf("symlink volName: %v", err)
		}

		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")
		m := &Mounter{fuseSocketDir: fuseSocketDir}
		l, err := m.createSocket(targetPath, "[test]")
		if l != nil {
			_ = l.Close()
		}
		if err == nil || !util.IsSymlinkError(err) {
			t.Fatalf("expected symlink error from createSocket, got: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(hostVictim, socketName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("socket was planted inside host victim directory through volume symlink (statErr=%v)", statErr)
		}
	})

	t.Run("binds via /proc/self/fd and accepts client connection", func(t *testing.T) {
		base := t.TempDir()
		// Keep fuseSocketDir short so the test client's net.Dial path stays under
		// the 108-byte AF_UNIX sun_path limit (matching /sockets in production).
		fuseSocketDir, err := os.MkdirTemp("/tmp", "s-")
		if err != nil {
			t.Fatalf("MkdirTemp fuseSocketDir: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(fuseSocketDir) })
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "valid-vol"
		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")

		// Seed stale files to verify createSocket cleans them via pinned volDirFd.
		emptyDirVolPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir, volName)
		if err := os.MkdirAll(emptyDirVolPath, 0o750); err != nil {
			t.Fatalf("mkdir emptyDirVolPath: %v", err)
		}
		staleFiles := []string{util.ConfigFileName, util.ErrorFileName, util.GCSFuseKernelParamsFileName}
		for _, f := range staleFiles {
			if err := os.WriteFile(filepath.Join(emptyDirVolPath, f), []byte("stale"), 0o600); err != nil {
				t.Fatalf("write stale %q: %v", f, err)
			}
		}

		m := &Mounter{fuseSocketDir: fuseSocketDir}
		l, err := m.createSocket(targetPath, "[test]")
		if err != nil {
			t.Fatalf("createSocket failed on valid path: %v", err)
		}
		defer func() {
			_ = l.Close()
			m.cleanupSocket(targetPath)
		}()

		for _, f := range staleFiles {
			if _, statErr := os.Lstat(filepath.Join(emptyDirVolPath, f)); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("expected stale file %q to be deleted by createSocket, statErr=%v", f, statErr)
			}
		}

		socketBasePath := util.GetSocketBasePath(targetPath, fuseSocketDir)
		clientConn, err := net.Dial("unix", filepath.Join(socketBasePath, socketName))
		if err != nil {
			t.Fatalf("failed to connect to bound Unix socket: %v", err)
		}
		defer clientConn.Close()

		serverConn, err := l.Accept()
		if err != nil {
			t.Fatalf("listener Accept failed: %v", err)
		}
		_ = serverConn.Close()

		// Verify socket inode exists inside emptyDir and is a real Unix socket.
		emptyDirSocket := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir, volName, socketName)
		var st unix.Stat_t
		if err := unix.Lstat(emptyDirSocket, &st); err != nil {
			t.Fatalf("lstat socket: %v", err)
		}
		if (st.Mode & unix.S_IFMT) != unix.S_IFSOCK {
			t.Fatalf("expected S_IFSOCK at %q, got mode %#o", emptyDirSocket, st.Mode)
		}
	})
}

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
