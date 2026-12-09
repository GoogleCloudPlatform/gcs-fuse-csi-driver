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

package csimounter

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"golang.org/x/sys/unix"
)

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
		socketBasePath := util.GetSocketBasePath(podUID, volName, fuseSocketDir)
		if err := os.Symlink(emptyDirVolPath, socketBasePath); err != nil {
			t.Fatalf("create driver socketBasePath symlink: %v", err)
		}

		m := &Mounter{fuseSocketDir: fuseSocketDir}
		m.CleanupSocket(targetPath)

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
		socketBasePath := util.GetSocketBasePath(podUID, volName, fuseSocketDir)
		if err := os.Symlink(emptyDirVolPath, socketBasePath); err != nil {
			t.Fatalf("create socketBasePath symlink: %v", err)
		}

		m := &Mounter{fuseSocketDir: fuseSocketDir}
		m.CleanupSocket(targetPath)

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
		staleFiles := []string{util.ConfigFileName, util.ErrorFileName, util.ReadyFileName, util.GCSFuseKernelParamsFileName}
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
			m.CleanupSocket(targetPath)
		}()

		for _, f := range staleFiles {
			if _, statErr := os.Lstat(filepath.Join(emptyDirVolPath, f)); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("expected stale file %q to be deleted by createSocket, statErr=%v", f, statErr)
			}
		}

		socketBasePath := util.GetSocketBasePath(podUID, volName, fuseSocketDir)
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

func TestMountWithContextCancelsHangingMount(t *testing.T) {
	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "mount.pid")
	fakeMount := filepath.Join(tmpDir, "fake-mount.sh")
	script := fmt.Sprintf("#!/bin/sh\necho $$ > %q\nexec sleep 60\n", pidFile)
	if err := os.WriteFile(fakeMount, []byte(script), 0o755); err != nil {
		t.Fatalf("failed to write fake mount script: %v", err)
	}

	origMountCmd := mountCommand
	mountCommand = fakeMount
	t.Cleanup(func() { mountCommand = origMountCmd })

	m := &Mounter{}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := m.mountWithContext(ctx, "test-bucket", filepath.Join(tmpDir, "target"), "fuse", []string{"fd=3"}, []string{"--internal-only"})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error when context times out, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expected error wrapping context.DeadlineExceeded, got: %v", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("mountWithContext took too long after timeout: %v", elapsed)
	}

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("expected fake mount script to start and record PID: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("invalid PID %q: %v", string(pidBytes), err)
	}
	if killErr := syscall.Kill(pid, 0); !errors.Is(killErr, syscall.ESRCH) {
		t.Errorf("expected hanging mount process (pid %d) to be terminated, kill(0) returned: %v", pid, killErr)
	}
}

func TestMountContextReleasesMutexOnTimeout(t *testing.T) {
	fd, err := syscall.Open("/dev/fuse", syscall.O_RDWR, 0o644)
	if err != nil {
		t.Skipf("skipping /dev/fuse end-to-end test: %v", err)
	}
	_ = syscall.Close(fd)

	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "mount.pid")
	fakeMount := filepath.Join(tmpDir, "fake-mount.sh")
	script := fmt.Sprintf("#!/bin/sh\necho $$ > %q\nexec sleep 60\n", pidFile)
	if err := os.WriteFile(fakeMount, []byte(script), 0o755); err != nil {
		t.Fatalf("failed to write fake mount script: %v", err)
	}

	origMountCmd := mountCommand
	mountCommand = fakeMount
	t.Cleanup(func() { mountCommand = origMountCmd })

	m := &Mounter{fuseSocketDir: tmpDir}
	target := filepath.Join(tmpDir, "var/lib/kubelet/pods/test-pod/volumes/kubernetes.io~csi/test-vol/mount")
	fdsBefore, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("failed to read /proc/self/fd: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	err = m.MountContext(ctx, "test-bucket", target, "fuse", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got: %v", err)
	}

	fdsAfter, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("failed to read /proc/self/fd after timeout: %v", err)
	}
	if len(fdsAfter) != len(fdsBefore) {
		t.Errorf("expected /dev/fuse fd to be closed on timeout: open fds before=%d after=%d", len(fdsBefore), len(fdsAfter))
	}

	if !m.mux.TryLock() {
		t.Fatal("expected m.mux to be released after MountContext timeout")
	}
	m.mux.Unlock()

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("expected fake mount script to record PID: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("invalid PID %q: %v", string(pidBytes), err)
	}
	if killErr := syscall.Kill(pid, 0); !errors.Is(killErr, syscall.ESRCH) {
		t.Errorf("expected hanging mount process (pid %d) to be terminated, kill(0) returned: %v", pid, killErr)
	}
}
