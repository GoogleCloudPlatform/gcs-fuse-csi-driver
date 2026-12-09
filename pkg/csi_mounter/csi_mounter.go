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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	sidecarmounter "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/sidecar_mounter"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"
	"k8s.io/mount-utils"
)

const (
	socketName          = "socket"
	errNoChildProcesses = "wait: no child processes"
)

// Package-level seams allowing unit tests to exercise createSocket and
// context-aware mount execution without root/CAP_CHOWN.
var (
	fchownFunc   = unix.Fchown
	fchownatFunc = unix.Fchownat
	mountCommand = "mount"
)

// contextMounter matches the optional ContextMounter interface proposed for
// k8s.io/mount-utils so this driver can delegate directly once upgraded.
type contextMounter interface {
	MountSensitiveWithoutSystemdWithMountFlagsContext(ctx context.Context, source string, target string, fstype string, options []string, sensitiveOptions []string, mountFlags []string) error
}

// Mounter provides the Cloud Storage FUSE CSI implementation of mount.Interface
// for the linux platform.
type Mounter struct {
	mount.MounterForceUnmounter
	mux           sync.Mutex
	fuseSocketDir string
}

// New returns a mount.MounterForceUnmounter for the current system.
// It provides options to override the default mounter behavior.
// mounterPath allows using an alternative to `/bin/mount` for mounting.
func New(mounterPath, fuseSocketDir string) (mount.Interface, error) {
	m, ok := mount.New(mounterPath).(mount.MounterForceUnmounter)
	if !ok {
		return nil, errors.New("failed to cast mounter to MounterForceUnmounter")
	}

	return &Mounter{
		m,
		sync.Mutex{},
		fuseSocketDir,
	}, nil
}

func (m *Mounter) Mount(source string, target string, fstype string, options []string) error {
	return m.MountContext(context.Background(), source, target, fstype, options)
}

// MountContext is like Mount but honors ctx cancellation/deadline so a hanging
// mount command is terminated with SIGKILL and does not leak m.mux or volume locks.
func (m *Mounter) MountContext(ctx context.Context, source string, target string, fstype string, options []string) error {
	m.mux.Lock()
	defer m.mux.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	csiMountOptions, sidecarMountOptions, sysfsBDI, fuseMaxPagesLimit, err := util.PrepareSidecarMountOptions(options)
	if err != nil {
		return err
	}

	// Prepare sidecar mounter MountConfig
	mc := sidecarmounter.MountConfig{
		BucketName: source,
		Options:    sidecarMountOptions,
	}

	msg, err := json.Marshal(mc)
	if err != nil {
		return fmt.Errorf("failed to marshal sidecar mounter MountConfig %v: %w", mc, err)
	}

	podID, volumeName, _ := util.ParsePodIDVolumeFromTargetpath(target)
	logPrefix := fmt.Sprintf("[Pod %v, Volume %v, Bucket %v]", podID, volumeName, source)

	klog.V(4).Infof("%v opening the device /dev/fuse", logPrefix)
	fd, err := syscall.Open("/dev/fuse", syscall.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("failed to open the device /dev/fuse: %w", err)
	}
	csiMountOptions = append(csiMountOptions, fmt.Sprintf("fd=%v", fd))

	mountFn := func() error {
		klog.V(4).Infof("%v mounting the fuse filesystem", logPrefix)
		return m.mountWithContext(ctx, source, target, fstype, csiMountOptions, []string{"--internal-only"})
	}
	// TODO(mohitkyadav): Remove this check when kernel reader is enabled by default for Regional Buckets.
	isKernelReaderEnabled := util.CheckForKernelReader(options)
	shouldMountUsingElevatedFuseMaxPagesLimit := util.FuseMaxMaxPagesUpdateSupported() && fuseMaxPagesLimit > 0 && isKernelReaderEnabled
	if shouldMountUsingElevatedFuseMaxPagesLimit {
		err = util.MountUsingElevatedFuseMaxPagesLimit(fuseMaxPagesLimit, logPrefix, mountFn)
	} else {
		err = mountFn()
	}
	if err != nil {
		_ = syscall.Close(fd)
		klog.Errorf("MountSensitiveWithoutSystemdWithMountFlags failed with error %v", err)
		return fmt.Errorf("failed to mount the fuse filesystem: %w", err)
	}

	util.ApplySysfsConfig(target, sysfsBDI, sidecarMountOptions, logPrefix)

	listener, err := m.createSocket(target, logPrefix)
	if err != nil {
		// If mount failed at this step,
		// cleanup the mount point and allow the CSI driver NodePublishVolume to retry.
		klog.Warningf("%v failed to create socket, clean up the mount point", logPrefix)

		syscall.Close(fd)
		if m.UnmountWithForce(target, time.Second*5) != nil {
			klog.Warningf("%v failed to clean up the mount point", logPrefix)
		}

		return err
	}

	// Close the listener and fd after 1 hour timeout
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	// Since we close the fd, we don't support standalone sidecar restarts.
	// We support node restarts because a new fd is opened during first NodePublishVolme after restart.
	go func() {
		<-ctx.Done()
		klog.V(4).Infof("%v closing the socket and fd", logPrefix)
		listener.Close()
		syscall.Close(fd)
	}()

	// Asynchronously waiting for the sidecar container to connect to the listener
	go startAcceptConn(listener, logPrefix, msg, fd, cancel)

	return nil
}

func (m *Mounter) mountWithContext(ctx context.Context, source, target, fstype string, options, mountFlags []string) error {
	if cm, ok := m.MounterForceUnmounter.(contextMounter); ok {
		return cm.MountSensitiveWithoutSystemdWithMountFlagsContext(ctx, source, target, fstype, options, nil, mountFlags)
	}
	if ctx == nil || ctx.Done() == nil {
		return m.MountSensitiveWithoutSystemdWithMountFlags(source, target, fstype, options, nil, mountFlags)
	}

	mountArgs, mountArgsLogStr := mount.MakeMountArgsSensitiveWithMountFlags(source, target, fstype, options, nil, mountFlags)
	klog.V(4).Infof("Mounting cmd (%s) with arguments (%s)", mountCommand, mountArgsLogStr)
	cmd := exec.CommandContext(ctx, mountCommand, mountArgs...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			klog.Errorf("Mount failed: %v (%v)\nMounting command: %s\nMounting arguments: %s\nOutput: %s\n", err, ctxErr, mountCommand, mountArgsLogStr, string(output))
			return fmt.Errorf("mount failed: %w (%v)\nMounting command: %s\nMounting arguments: %s\nOutput: %s",
				ctxErr, err, mountCommand, mountArgsLogStr, string(output))
		}
		if err.Error() == errNoChildProcesses && cmd.ProcessState != nil {
			if cmd.ProcessState.Success() {
				return nil
			}
			err = &exec.ExitError{ProcessState: cmd.ProcessState}
		}
		klog.Errorf("Mount failed: %v\nMounting command: %s\nMounting arguments: %s\nOutput: %s\n", err, mountCommand, mountArgsLogStr, string(output))
		return fmt.Errorf("mount failed: %v\nMounting command: %s\nMounting arguments: %s\nOutput: %s",
			err, mountCommand, mountArgsLogStr, string(output))
	}
	return nil
}

func (m *Mounter) UnmountWithForce(target string, umountTimeout time.Duration) error {
	return m.MounterForceUnmounter.UnmountWithForce(target, umountTimeout)
}

func (m *Mounter) Unmount(target string) error {
	return m.MounterForceUnmounter.Unmount(target)
}

func (m *Mounter) createSocket(target string, logPrefix string) (net.Listener, error) {
	klog.V(4).Infof("%v passing the descriptor", logPrefix)

	// Open and pin ".volumes" and ".volumes/<vol>" beneath the trusted kubelet
	// gke-gcsfuse-tmp emptyDir root using component-wise O_NOFOLLOW traversal.
	// Holding these directory fds prevents TOCTOU symlink-swapping attacks for all
	// subsequent unlink, bind, and chown operations.
	volumesFd, volDirFd, emptyDirBasePath, err := util.OpenEmptyDirVolume(target, true)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare emptyDir path: %w", err)
	}
	defer unix.Close(volumesFd)
	defer unix.Close(volDirFd)

	// Step 1: Attempt to remove a stale mount socket file directly on the pinned
	// volume directory fd before binding the new listener.
	if err := util.SafeUnlinkAt(volDirFd, socketName); err != nil {
		return nil, fmt.Errorf("failed to check and delete stale fd mount socket file: %w", err)
	}

	// Step 2: Change ownership of ".volumes" and ".volumes/<vol>" directly on the
	// pinned directory descriptors (no path traversal, no TOCTOU window).
	if err := fchownFunc(volumesFd, webhook.NobodyUID, webhook.NobodyGID); err != nil {
		return nil, fmt.Errorf("failed to change ownership on base of emptyDirBasePath: %w", err)
	}
	klog.V(4).Infof("Chown on basedir %s done", filepath.Dir(emptyDirBasePath))

	if err := fchownFunc(volDirFd, webhook.NobodyUID, webhook.NobodyGID); err != nil {
		return nil, fmt.Errorf("failed to change ownership on emptyDirBasePath: %w", err)
	}
	klog.V(4).Infof("Chown on emptyDirBasePath %s success", emptyDirBasePath)

	// Step 3: Maintain the short symlink in fuseSocketDir for MetricsManager lookup
	// (metrics scraping uses GetSocketBasePath to stay within the 104-byte Unix
	// socket path limit). Binding the listener below uses /proc/self/fd/<volDirFd>
	// directly and never dereferences socketBasePath.
	podUID, volumeName, err := util.ParsePodIDVolumeFromTargetpath(target)
	if err != nil {
		klog.Warningf("Failed to parse pod ID and volume name from target path %q: %v.", target, err)
	} else if m.fuseSocketDir != "" {
		socketBasePath := util.GetSocketBasePath(podUID, volumeName, m.fuseSocketDir)
		if err := os.Symlink(emptyDirBasePath, socketBasePath); err != nil && !os.IsExist(err) {
			return nil, fmt.Errorf("failed to create symbolic link to path %q: %w", socketBasePath, err)
		}
	}

	// Step 4: Bind the Unix domain socket strictly inside the pinned volume directory
	// via /proc/self/fd/<volDirFd>/socket. This path is ~26 bytes (well under the
	// 108-byte sun_path limit) and resolves directly through the verified directory
	// inode, making bind(2) immune to concurrent ".volumes" or "<vol>" symlink swaps.
	klog.V(4).Infof("%v create a listener using the socket", logPrefix)
	procSocketPath := fmt.Sprintf("/proc/self/fd/%d/%s", volDirFd, socketName)
	l, err := net.Listen("unix", procSocketPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create a listener using the socket: %w", err)
	}
	// Disable Go's automatic unlink-on-close because procSocketPath references
	// volDirFd, which is closed when createSocket returns. CleanupSocket unlinks
	// the socket safely via SafeUnlinkFileNoFollow during NodeUnpublishVolume.
	if ul, ok := l.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}

	// Step 5: Verify the created entry inside volDirFd is a socket (not a symlink)
	// and change its ownership using fchownat(AT_SYMLINK_NOFOLLOW).
	var st unix.Stat_t
	if err := unix.Fstatat(volDirFd, socketName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("failed to verify socket in emptyDir: %w", err)
	}
	if (st.Mode & unix.S_IFMT) == unix.S_IFLNK {
		_ = l.Close()
		return nil, fmt.Errorf("%w: socket path %q", util.ErrSymlinkDetected, filepath.Join(emptyDirBasePath, socketName))
	}
	if (st.Mode & unix.S_IFMT) != unix.S_IFSOCK {
		_ = l.Close()
		return nil, fmt.Errorf("expected Unix socket at %q, found mode %#o", filepath.Join(emptyDirBasePath, socketName), st.Mode)
	}
	if err := fchownatFunc(volDirFd, socketName, webhook.NobodyUID, webhook.NobodyGID, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("failed to change ownership on targetSocketPath: %w", err)
	}
	klog.V(4).Infof("Chown on targetSocketPath %s success", filepath.Join(emptyDirBasePath, socketName))

	// Clean up stale config.yaml, error, ready, and kernel-params.json files directly on the
	// pinned volDirFd before returning the listener (so cleanup runs before the sidecar receives
	// the FUSE file descriptor and cannot race with a symlink swap):
	// 1. We can keep visibility into sidecar failures through subsequent NodePublishVolume calls.
	// 2. SLOs report sidecar failures.
	// 3. Stale error files are cleared before sidecar startup to prevent false-positive NPV failures.
	// 4. We avoid applying stale kernel parameter configurations to new mount points.
	// 5. A stale ready file would let the sidecar startup probe pass before gcsfuse mounts.
	for _, staleFile := range []string{util.ConfigFileName, util.ErrorFileName, util.ReadyFileName, util.GCSFuseKernelParamsFileName} {
		if err := util.SafeUnlinkAt(volDirFd, staleFile); err != nil {
			klog.Errorf("failed to delete stale %s file: %v", staleFile, err)
		}
	}

	return l, nil
}

func (m *Mounter) CleanupSocket(target string) {
	podUID, volumeName, err := util.ParsePodIDVolumeFromTargetpath(target)
	if err != nil {
		klog.Warningf("Failed to parse pod ID and volume name from target path %q: %v.", target, err)
		return
	}

	// Unlink the socket inside the pod's emptyDir by walking from the trusted
	// emptyDir root with O_NOFOLLOW on every intermediate component rather than
	// dereferencing socketBasePath, so a tenant-swapped ".volumes" or "<vol>"
	// symlink cannot redirect the privileged unlink onto a host path.
	emptyDirBasePath, err := util.PrepareEmptyDir(target, false)
	if err != nil {
		klog.Errorf("refusing to clean up socket for target %q: %v", target, err)
	} else {
		socketPath := filepath.Join(emptyDirBasePath, socketName)
		if err := util.SafeUnlinkFileNoFollow(socketPath); err != nil {
			klog.Errorf("failed to clean up socket %q: %v", socketPath, err)
		}
	}

	socketBasePath := util.GetSocketBasePath(podUID, volumeName, m.fuseSocketDir)
	if err := os.Remove(socketBasePath); err != nil {
		if !os.IsNotExist(err) {
			klog.Errorf("failed to clean up socket base path %q: %v", socketBasePath, err)
		}
	}
}

func startAcceptConn(l net.Listener, logPrefix string, msg []byte, fd int, cancel context.CancelFunc) {
	defer cancel()

	klog.V(4).Infof("%v start to accept connections to the listener.", logPrefix)
	a, err := l.Accept()
	if err != nil {
		klog.Errorf("%v failed to accept connections to the listener: %v", logPrefix, err)

		return
	}
	defer a.Close()

	klog.V(4).Infof("%v start to send file descriptor and mount options", logPrefix)
	if err = util.SendMsg(a, fd, msg); err != nil {
		klog.Errorf("%v failed to send file descriptor and mount options: %v", logPrefix, err)
	}

	klog.V(4).Infof("%v exiting the listener goroutine.", logPrefix)
}
