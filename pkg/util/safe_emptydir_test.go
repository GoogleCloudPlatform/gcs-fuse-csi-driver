/*
Copyright 2026 The Kubernetes Authors.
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

package util

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSplitDirAtEmptyDirAnchor(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		dirPath     string
		wantAnchor  string
		wantRel     []string
		expectError bool
	}{
		{
			name:       "production emptyDir volume path",
			dirPath:    "/var/lib/kubelet/pods/uid-1/volumes/kubernetes.io~empty-dir/gke-gcsfuse-tmp/.volumes/vol-1",
			wantAnchor: "/var/lib/kubelet/pods/uid-1/volumes/kubernetes.io~empty-dir/gke-gcsfuse-tmp",
			wantRel:    []string{".volumes", "vol-1"},
		},
		{
			name:       "static PV named gke-gcsfuse-tmp anchors at first gke-gcsfuse-tmp",
			dirPath:    "/var/lib/kubelet/pods/uid-1/volumes/kubernetes.io~empty-dir/gke-gcsfuse-tmp/.volumes/gke-gcsfuse-tmp",
			wantAnchor: "/var/lib/kubelet/pods/uid-1/volumes/kubernetes.io~empty-dir/gke-gcsfuse-tmp",
			wantRel:    []string{".volumes", "gke-gcsfuse-tmp"},
		},
		{
			name:       "production emptyDir .volumes path",
			dirPath:    "/var/lib/kubelet/pods/uid-1/volumes/kubernetes.io~empty-dir/gke-gcsfuse-tmp/.volumes",
			wantAnchor: "/var/lib/kubelet/pods/uid-1/volumes/kubernetes.io~empty-dir/gke-gcsfuse-tmp",
			wantRel:    []string{".volumes"},
		},
		{
			name:       "production shared mount emptyDir root",
			dirPath:    "/var/lib/kubelet/pods/uid-1/volumes/kubernetes.io~empty-dir/gke-gcsfuse-tmp",
			wantAnchor: "/var/lib/kubelet/pods/uid-1/volumes/kubernetes.io~empty-dir/gke-gcsfuse-tmp",
			wantRel:    []string{},
		},
		{
			name:       "synthetic .volumes path without gke-gcsfuse-tmp",
			dirPath:    "/tmp/test-root/.volumes/vol-1",
			wantAnchor: "/tmp/test-root",
			wantRel:    []string{".volumes", "vol-1"},
		},
		{
			name:       "synthetic .volumes path with volume also named .volumes",
			dirPath:    "/tmp/test-root/.volumes/.volumes",
			wantAnchor: "/tmp/test-root",
			wantRel:    []string{".volumes", ".volumes"},
		},
		{
			name:       "plain unit test temp path",
			dirPath:    "/tmp/test-plain/001",
			wantAnchor: "/tmp/test-plain/001",
			wantRel:    nil,
		},
		{
			name:        "empty path",
			dirPath:     "",
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			anchor, rel, err := SplitDirAtEmptyDirAnchor(tc.dirPath)
			if tc.expectError {
				if err == nil {
					t.Fatalf("expected error for %q, got nil", tc.dirPath)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if anchor != tc.wantAnchor {
				t.Errorf("anchor = %q, want %q", anchor, tc.wantAnchor)
			}
			if !reflect.DeepEqual(rel, tc.wantRel) {
				t.Errorf("rel = %#v, want %#v", rel, tc.wantRel)
			}
		})
	}
}

func TestPrepareEmptyDirSymlinkAttack(t *testing.T) {
	t.Parallel()

	t.Run("rejects symlinked .volumes middle component on create", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "vhvol"

		hostVictim := filepath.Join(base, "host-etc")
		if err := os.MkdirAll(hostVictim, 0o750); err != nil {
			t.Fatalf("failed to create host victim dir: %v", err)
		}

		emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			t.Fatalf("failed to create emptyDirRoot: %v", err)
		}
		if err := os.Symlink(hostVictim, filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir)); err != nil {
			t.Fatalf("failed to plant .volumes symlink: %v", err)
		}

		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")
		_, err := PrepareEmptyDir(targetPath, true)
		if err == nil {
			t.Fatalf("PrepareEmptyDir succeeded despite symlinked .volumes")
		}
		if !IsSymlinkError(err) {
			t.Errorf("expected symlink error, got: %v", err)
		}

		escapedDir := filepath.Join(hostVictim, volName)
		if _, statErr := os.Lstat(escapedDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("mkdir escaped emptyDir through .volumes symlink: %q exists (statErr=%v)", escapedDir, statErr)
		}
	})

	t.Run("rejects symlinked .volumes even when createEmptyDir is false", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "vhvol"

		hostVictim := filepath.Join(base, "host-etc")
		if err := os.MkdirAll(filepath.Join(hostVictim, volName), 0o750); err != nil {
			t.Fatalf("failed to create host victim dir: %v", err)
		}
		emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			t.Fatalf("failed to create emptyDirRoot: %v", err)
		}
		if err := os.Symlink(hostVictim, filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir)); err != nil {
			t.Fatalf("failed to plant .volumes symlink: %v", err)
		}

		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")
		_, err := PrepareEmptyDir(targetPath, false)
		if err == nil || !IsSymlinkError(err) {
			t.Fatalf("expected symlink error with createEmptyDir=false, got: %v", err)
		}
	})

	t.Run("rejects symlinked volume directory", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "vhvol"

		hostVictim := filepath.Join(base, "host-etc")
		if err := os.MkdirAll(hostVictim, 0o750); err != nil {
			t.Fatalf("failed to create host victim dir: %v", err)
		}
		volumesDir := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", SidecarContainerTmpVolumeName, EmptyDirVolumesSubdir)
		if err := os.MkdirAll(volumesDir, 0o750); err != nil {
			t.Fatalf("failed to create .volumes dir: %v", err)
		}
		if err := os.Symlink(hostVictim, filepath.Join(volumesDir, volName)); err != nil {
			t.Fatalf("failed to plant volume symlink: %v", err)
		}

		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")
		_, err := PrepareEmptyDir(targetPath, true)
		if err == nil || !IsSymlinkError(err) {
			t.Fatalf("expected symlink error for symlinked volume dir, got: %v", err)
		}
	})

	t.Run("creates legitimate volume directory cleanly", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "valid-vol"
		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")

		got, err := PrepareEmptyDir(targetPath, true)
		if err != nil {
			t.Fatalf("PrepareEmptyDir failed on valid path: %v", err)
		}
		fi, err := os.Lstat(got)
		if err != nil {
			t.Fatalf("expected created directory at %q: %v", got, err)
		}
		if !fi.IsDir() {
			t.Fatalf("expected %q to be a directory", got)
		}
	})
}

func TestSafeReadFileNoFollow(t *testing.T) {
	t.Parallel()

	t.Run("rejects symlinked .volumes middle component", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		hostSecretDir := filepath.Join(base, "host-etc", "vhvol")
		if err := os.MkdirAll(hostSecretDir, 0o750); err != nil {
			t.Fatalf("mkdir host secret dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(hostSecretDir, ErrorFileName), []byte("SECRET_HOST_BYTES_12345"), 0o600); err != nil {
			t.Fatalf("write secret: %v", err)
		}

		emptyDirRoot := filepath.Join(base, "pods/uid/volumes/kubernetes.io~empty-dir", SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			t.Fatalf("mkdir emptyDirRoot: %v", err)
		}
		if err := os.Symlink(filepath.Join(base, "host-etc"), filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir)); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}

		targetFile := filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir, "vhvol", ErrorFileName)
		data, err := SafeReadFileNoFollow(targetFile, MaxEmptyDirReadBytes)
		if err == nil || !IsSymlinkError(err) {
			t.Fatalf("expected symlink error, got data=%q err=%v", string(data), err)
		}
		if len(data) != 0 {
			t.Fatalf("expected zero bytes leaked, got %q", string(data))
		}
	})

	t.Run("rejects leaf symlink", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		secretFile := filepath.Join(base, "secret")
		if err := os.WriteFile(secretFile, []byte("TOP_SECRET"), 0o600); err != nil {
			t.Fatalf("write secret: %v", err)
		}
		volDir := filepath.Join(base, SidecarContainerTmpVolumeName, EmptyDirVolumesSubdir, "vhvol")
		if err := os.MkdirAll(volDir, 0o750); err != nil {
			t.Fatalf("mkdir volDir: %v", err)
		}
		linkFile := filepath.Join(volDir, ErrorFileName)
		if err := os.Symlink(secretFile, linkFile); err != nil {
			t.Fatalf("symlink leaf: %v", err)
		}

		_, err := SafeReadFileNoFollow(linkFile, MaxEmptyDirReadBytes)
		if err == nil || !IsSymlinkError(err) {
			t.Fatalf("expected symlink error on leaf symlink, got: %v", err)
		}
	})

	t.Run("rejects FIFO without blocking", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		volDir := filepath.Join(base, SidecarContainerTmpVolumeName, EmptyDirVolumesSubdir, "vhvol")
		if err := os.MkdirAll(volDir, 0o750); err != nil {
			t.Fatalf("mkdir volDir: %v", err)
		}
		fifoPath := filepath.Join(volDir, ErrorFileName)
		if err := unix.Mkfifo(fifoPath, 0o644); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}

		_, err := SafeReadFileNoFollow(fifoPath, MaxEmptyDirReadBytes)
		if err == nil {
			t.Fatalf("expected error reading FIFO, got nil")
		}
	})

	t.Run("rejects oversized file", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		volDir := filepath.Join(base, SidecarContainerTmpVolumeName, EmptyDirVolumesSubdir, "vhvol")
		if err := os.MkdirAll(volDir, 0o750); err != nil {
			t.Fatalf("mkdir volDir: %v", err)
		}
		bigFile := filepath.Join(volDir, ErrorFileName)
		if err := os.WriteFile(bigFile, bytes.Repeat([]byte("A"), 128), 0o600); err != nil {
			t.Fatalf("write big file: %v", err)
		}

		_, err := SafeReadFileNoFollow(bigFile, 64)
		if err == nil {
			t.Fatalf("expected size limit error, got nil")
		}
	})

	t.Run("missing file returns os.ErrNotExist and not symlink error", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		volDir := filepath.Join(base, SidecarContainerTmpVolumeName, EmptyDirVolumesSubdir, "vhvol")
		if err := os.MkdirAll(volDir, 0o750); err != nil {
			t.Fatalf("mkdir volDir: %v", err)
		}

		_, err := SafeReadFileNoFollow(filepath.Join(volDir, ErrorFileName), MaxEmptyDirReadBytes)
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected os.ErrNotExist, got: %v", err)
		}
		if IsSymlinkError(err) {
			t.Fatalf("missing file must not be classified as symlink error: %v", err)
		}
	})

	t.Run("rejects symlinked .volumes when volume name is also gke-gcsfuse-tmp", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		hostDir := filepath.Join(base, "host-secret")
		if err := os.MkdirAll(filepath.Join(hostDir, SidecarContainerTmpVolumeName), 0o750); err != nil {
			t.Fatalf("mkdir hostDir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(hostDir, SidecarContainerTmpVolumeName, ErrorFileName), []byte("secret"), 0o600); err != nil {
			t.Fatalf("write secret: %v", err)
		}

		emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods/uid/volumes/kubernetes.io~empty-dir", SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			t.Fatalf("mkdir emptyDirRoot: %v", err)
		}
		if err := os.Symlink(hostDir, filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir)); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}

		// Volume name matches SidecarContainerTmpVolumeName ("gke-gcsfuse-tmp").
		targetFile := filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir, SidecarContainerTmpVolumeName, ErrorFileName)
		if _, err := SafeReadFileNoFollow(targetFile, MaxEmptyDirReadBytes); err == nil || !IsSymlinkError(err) {
			t.Fatalf("expected symlink error for volume named %q, got: %v", SidecarContainerTmpVolumeName, err)
		}
	})
}

func TestSafeUnlinkFileNoFollow(t *testing.T) {
	t.Parallel()

	t.Run("refuses unlink through symlinked .volumes", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		victimDir := filepath.Join(base, "victim", "vhvol")
		if err := os.MkdirAll(victimDir, 0o750); err != nil {
			t.Fatalf("mkdir victim: %v", err)
		}
		victimFile := filepath.Join(victimDir, "socket")
		if err := os.WriteFile(victimFile, []byte("precious"), 0o600); err != nil {
			t.Fatalf("write victim file: %v", err)
		}

		emptyDirRoot := filepath.Join(base, "pods/uid/volumes/kubernetes.io~empty-dir", SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			t.Fatalf("mkdir emptyDirRoot: %v", err)
		}
		if err := os.Symlink(filepath.Join(base, "victim"), filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir)); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}

		err := SafeUnlinkFileNoFollow(filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir, "vhvol", "socket"))
		if err == nil || !IsSymlinkError(err) {
			t.Fatalf("expected symlink error, got: %v", err)
		}
		if _, statErr := os.Lstat(victimFile); statErr != nil {
			t.Fatalf("victim file was unlinked through symlink: %v", statErr)
		}
	})

	t.Run("unlinks legitimate file cleanly", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		volDir := filepath.Join(base, SidecarContainerTmpVolumeName, EmptyDirVolumesSubdir, "vhvol")
		if err := os.MkdirAll(volDir, 0o750); err != nil {
			t.Fatalf("mkdir volDir: %v", err)
		}
		sockFile := filepath.Join(volDir, "socket")
		if err := os.WriteFile(sockFile, []byte("stale"), 0o600); err != nil {
			t.Fatalf("write stale file: %v", err)
		}

		if err := SafeUnlinkFileNoFollow(sockFile); err != nil {
			t.Fatalf("SafeUnlinkFileNoFollow failed: %v", err)
		}
		if _, err := os.Lstat(sockFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected file to be deleted, stat err=%v", err)
		}
	})
}

func TestKernelParamsSymlinkMiddleComponentBypass(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	hostVictim := filepath.Join(base, "host-etc")
	victimVol := filepath.Join(hostVictim, "vhvol")
	if err := os.MkdirAll(victimVol, 0o750); err != nil {
		t.Fatalf("mkdir victimVol: %v", err)
	}
	payload := `{"request_id":"evil","timestamp":"2026-02-02T12:00:00Z","parameters":[{"name":"max-read-ahead-kb","value":"2048"}]}`
	if err := os.WriteFile(filepath.Join(victimVol, GCSFuseKernelParamsFileName), []byte(payload), 0o600); err != nil {
		t.Fatalf("write victim kernel params: %v", err)
	}

	emptyDirRoot := filepath.Join(base, "pods/uid/volumes/kubernetes.io~empty-dir", SidecarContainerTmpVolumeName)
	if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
		t.Fatalf("mkdir emptyDirRoot: %v", err)
	}
	if err := os.Symlink(hostVictim, filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir)); err != nil {
		t.Fatalf("symlink .volumes: %v", err)
	}

	paramsPath := filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir, "vhvol", GCSFuseKernelParamsFileName)
	if _, err := parseKernelParamsConfig(paramsPath); err == nil || !IsSymlinkError(err) {
		t.Fatalf("parseKernelParamsConfig expected symlink error, got: %v", err)
	}

	sysfsFile := filepath.Join(base, "read_ahead_kb")
	if err := os.WriteFile(sysfsFile, []byte("128"), 0o600); err != nil {
		t.Fatalf("write sysfs file: %v", err)
	}
	err := checkAndApplyKernelParams(paramsPath, map[ParamName]string{MaxReadAheadKb: sysfsFile}, "test")
	if err == nil || !IsSymlinkError(err) {
		t.Fatalf("checkAndApplyKernelParams expected symlink error (not swallowed), got: %v", err)
	}
	gotSysfs, _ := os.ReadFile(sysfsFile)
	if string(gotSysfs) != "128" {
		t.Fatalf("sysfs value modified through symlinked .volumes: got %q, want 128", string(gotSysfs))
	}
}

func TestOpenDirNoFollowConcurrentTOCTOU(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	victim := filepath.Join(base, "victim")
	if err := os.MkdirAll(victim, 0o750); err != nil {
		t.Fatalf("mkdir victim: %v", err)
	}
	emptyDirRoot := filepath.Join(base, SidecarContainerTmpVolumeName)
	if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
		t.Fatalf("mkdir emptyDirRoot: %v", err)
	}
	volumesPath := filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = os.RemoveAll(volumesPath)
				_ = os.Symlink(victim, volumesPath)
				_ = os.Remove(volumesPath)
				_ = os.Mkdir(volumesPath, 0o750)
			}
		}
	}()

	for range 200 {
		fd, err := OpenDirNoFollow(emptyDirRoot, []string{EmptyDirVolumesSubdir, "vhvol"}, true, 0o750)
		if err == nil {
			_ = unix.Close(fd)
		}
	}
	close(stop)
	wg.Wait()

	if _, err := os.Lstat(filepath.Join(victim, "vhvol")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("TOCTOU escape: victim/vhvol was created despite O_NOFOLLOW traversal (err=%v)", err)
	}
}

func TestCheckAndDeleteStaleFileSymlinkBypass(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	victimVol := filepath.Join(base, "victim", "vhvol")
	if err := os.MkdirAll(victimVol, 0o750); err != nil {
		t.Fatalf("mkdir victimVol: %v", err)
	}
	staleNames := []string{ErrorFileName, ReadyFileName, GCSFuseKernelParamsFileName, "socket", "config.yaml"}
	for _, name := range staleNames {
		if err := os.WriteFile(filepath.Join(victimVol, name), []byte("precious"), 0o600); err != nil {
			t.Fatalf("write victim file %q: %v", name, err)
		}
	}

	podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
	emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", SidecarContainerTmpVolumeName)
	if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
		t.Fatalf("mkdir emptyDirRoot: %v", err)
	}
	if err := os.Symlink(filepath.Join(base, "victim"), filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir)); err != nil {
		t.Fatalf("symlink .volumes: %v", err)
	}

	untrustedDir := filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir, "vhvol")
	for _, name := range staleNames {
		err := CheckAndDeleteStaleFile(untrustedDir, name)
		if err == nil || !IsSymlinkError(err) {
			t.Fatalf("CheckAndDeleteStaleFile(%q) expected symlink error, got: %v", name, err)
		}
		if _, statErr := os.Lstat(filepath.Join(victimVol, name)); statErr != nil {
			t.Fatalf("victim file %q was deleted through symlinked .volumes: %v", name, statErr)
		}
	}

	// Regression: static PV named "gke-gcsfuse-tmp" must still reject symlinked ".volumes"
	// in both OpenEmptyDirVolume and CheckAndDeleteStaleFile.
	staticTargetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", SidecarContainerTmpVolumeName, "mount")
	if vFd, dFd, _, err := OpenEmptyDirVolume(staticTargetPath, true); err == nil || !IsSymlinkError(err) {
		if vFd >= 0 {
			_ = unix.Close(vFd)
		}
		if dFd >= 0 {
			_ = unix.Close(dFd)
		}
		t.Fatalf("OpenEmptyDirVolume(static PV %q) expected symlink error, got: %v", SidecarContainerTmpVolumeName, err)
	}
	staticUntrustedDir := filepath.Join(emptyDirRoot, EmptyDirVolumesSubdir, SidecarContainerTmpVolumeName)
	if err := CheckAndDeleteStaleFile(staticUntrustedDir, ErrorFileName); err == nil || !IsSymlinkError(err) {
		t.Fatalf("CheckAndDeleteStaleFile(static PV %q) expected symlink error, got: %v", SidecarContainerTmpVolumeName, err)
	}
}
