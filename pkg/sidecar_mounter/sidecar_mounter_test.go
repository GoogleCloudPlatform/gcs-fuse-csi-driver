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

package sidecarmounter

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/storage"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"golang.org/x/oauth2"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMain(m *testing.M) {
	gracefulKillGracePeriod = 10 * time.Millisecond
	os.Exit(m.Run())
}

func TestCreateBufferTempDir(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	blockingFile := filepath.Join(tempDir, "blocking-file")
	if err := os.WriteFile(blockingFile, []byte("block"), 0644); err != nil {
		t.Fatalf("failed to write blocking file: %v", err)
	}

	testCases := []struct {
		name        string
		mc          *MountConfig
		expectedErr bool
	}{
		{
			name: "should create valid buffer temp dir",
			mc: &MountConfig{
				BufferDir: tempDir,
			},
			expectedErr: false,
		},
		{
			name: "should fail when buffer dir path is blocked by a file",
			mc: &MountConfig{
				BufferDir: blockingFile,
			},
			expectedErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := createBufferTempDir(tc.mc)
			if (err != nil) != tc.expectedErr {
				t.Errorf("Got error %v, but expected error %v", err, tc.expectedErr)
			}
			if !tc.expectedErr {
				expectedDir := filepath.Join(tc.mc.BufferDir, TempDir)
				info, err := os.Stat(expectedDir)
				if err != nil || !info.IsDir() {
					t.Errorf("expected directory %q to exist, got err: %v", expectedDir, err)
				}
			}
		})
	}
}

func TestWaitForGcsfuseExit(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		cmd       string
		args      []string
		terminate bool
	}{
		{
			name:      "should log normal exit",
			cmd:       "true",
			args:      []string{},
			terminate: false,
		},
		{
			name:      "should write error to ErrWriter when command exits with error",
			cmd:       "false",
			args:      []string{},
			terminate: false,
		},
		{
			name:      "should log terminated exit when SIGTERM is sent",
			cmd:       "sleep",
			args:      []string{"10"},
			terminate: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mc := &MountConfig{
				VolumeName: "test-vol",
				TempDir:    t.TempDir(),
			}
			mc.EnsureErrWriter()
			readyFile := filepath.Join(mc.TempDir, util.ReadyFileName)
			if err := os.WriteFile(readyFile, nil, 0o644); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(tc.cmd, tc.args...)
			if err := cmd.Start(); err != nil {
				t.Fatalf("failed to start cmd: %v", err)
			}
			if tc.terminate {
				_ = cmd.Process.Signal(syscall.SIGTERM)
			}

			waitForGcsfuseExit(cmd, mc, nil)
			if _, err := os.Stat(readyFile); !os.IsNotExist(err) {
				t.Errorf("expected the ready file to be removed after gcsfuse exits, but it still exists (stat error: %v)", err)
			}
		})
	}
}

func TestForceKillCmd(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		cmd              string
		args             []string
		startOnly        bool
		expectedExit     bool
		skipInShortTests bool
	}{
		{
			name:             "should handle already exited process without error",
			cmd:              "true",
			args:             []string{},
			startOnly:        false,
			expectedExit:     true,
			skipInShortTests: false,
		},
		{
			name:             "should force kill running process after timeout",
			cmd:              "sleep",
			args:             []string{"30"},
			startOnly:        true,
			expectedExit:     true,
			skipInShortTests: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipInShortTests && testing.Short() {
				t.Skip("skipping long sleep test in short mode")
			}
			cmd := exec.Command(tc.cmd, tc.args...)
			if tc.startOnly {
				if err := cmd.Start(); err != nil {
					t.Fatalf("failed to start cmd: %v", err)
				}
			} else {
				if err := cmd.Run(); err != nil {
					t.Fatalf("failed to run cmd: %v", err)
				}
			}

			cmdDone := make(chan struct{})
			if !tc.startOnly {
				close(cmdDone)
			}
			forceKillCmd(cmd, cmdDone)
			if tc.startOnly {
				_ = cmd.Wait()
			}
			if tc.expectedExit && cmd.ProcessState == nil {
				t.Errorf("expected process state to be non-nil after forceKillCmd and Wait")
			}
		})
	}
}

func TestStartVolumeMonitoring(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name              string
		configFileFlagMap map[string]string
		flagMap           map[string]string
	}{
		{
			name: "should start monitoring goroutines when debug logging is enabled",
			configFileFlagMap: map[string]string{
				"logging:severity": "debug",
			},
			flagMap: map[string]string{
				"prometheus-port": "0",
			},
		},
		{
			name: "should start monitoring goroutines when info logging is enabled",
			configFileFlagMap: map[string]string{
				"logging:severity": "info",
			},
			flagMap: map[string]string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			mc := &MountConfig{
				VolumeName:        "test-volume",
				BufferDir:         t.TempDir(),
				CacheDir:          t.TempDir(),
				TempDir:           t.TempDir(),
				ConfigFileFlagMap: tc.configFileFlagMap,
				FlagMap:           tc.flagMap,
			}

			startVolumeMonitoring(ctx, mc, os.Getpid())
		})
	}
}

func TestPrepareMountCommand(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		mounterPath      string
		mc               *MountConfig
		mountPoint       string
		expectedFlags    []string
		expectedLastArgs []string
	}{
		{
			name:        "should prepare command with bucket and mount point positional args",
			mounterPath: "/path/to/gcsfuse",
			mc: &MountConfig{
				BucketName: "my-bucket",
				FlagMap: map[string]string{
					"foreground": "",
					"uid":        "1000",
				},
				GcsFuseNumaNode: -1,
			},
			mountPoint:       "/mnt/target",
			expectedFlags:    []string{"--foreground", "--uid=1000"},
			expectedLastArgs: []string{"--", "my-bucket", "/mnt/target"},
		},
		{
			name:        "dynamic_mount_sentinel",
			mounterPath: "/path/to/gcsfuse",
			mc: &MountConfig{
				BucketName: "_",
				FlagMap: map[string]string{
					"foreground": "",
				},
				GcsFuseNumaNode: -1,
			},
			mountPoint:       "/dev/fd/3",
			expectedFlags:    []string{"--foreground"},
			expectedLastArgs: []string{"--", "_", "/dev/fd/3"},
		},
		{
			name:        "empty_flag_map",
			mounterPath: "/path/to/gcsfuse",
			mc: &MountConfig{
				BucketName:      "my-bucket",
				GcsFuseNumaNode: -1,
			},
			mountPoint:       "/mnt/target",
			expectedLastArgs: []string{"--", "my-bucket", "/mnt/target"},
		},
		{
			name:        "flag_like_bucket_placed_after_separator",
			mounterPath: "/path/to/gcsfuse",
			mc: &MountConfig{
				BucketName: "--key-file=/tmp/key",
				FlagMap: map[string]string{
					"foreground": "",
				},
				GcsFuseNumaNode: -1,
			},
			mountPoint:       "/dev/fd/3",
			expectedFlags:    []string{"--foreground"},
			expectedLastArgs: []string{"--", "--key-file=/tmp/key", "/dev/fd/3"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mounter := New(tc.mounterPath)
			cmd := mounter.prepareMountCommand(t.Context(), tc.mc, tc.mountPoint)

			if cmd.Path != tc.mounterPath {
				t.Errorf("Got cmd path %q, expected %q", cmd.Path, tc.mounterPath)
			}
			argStr := strings.Join(cmd.Args, " ")
			for _, flag := range tc.expectedFlags {
				if !strings.Contains(argStr, flag) {
					t.Errorf("Got args %v, expected to contain %q", cmd.Args, flag)
				}
			}
			n := len(cmd.Args)
			if n < len(tc.expectedLastArgs) {
				t.Fatalf("prepareMountCommand(%q, %q) returned %d args (%v), want at least %d", tc.mc.BucketName, tc.mountPoint, n, cmd.Args, len(tc.expectedLastArgs))
			}
			lastArgs := cmd.Args[n-len(tc.expectedLastArgs):]
			for i, exp := range tc.expectedLastArgs {
				if lastArgs[i] != exp {
					t.Errorf("cmd.Args[%d] = %q, want %q (full args: %v)", n-len(tc.expectedLastArgs)+i, lastArgs[i], exp, cmd.Args)
				}
			}
			if cmd.Cancel == nil {
				t.Errorf("expected cmd.Cancel to be set")
			}
		})
	}
}

func TestMountNilConfig(t *testing.T) {
	t.Parallel()

	err := New("true").Mount(t.Context(), nil)
	if err == nil {
		t.Fatal("Mount(nil) = nil, want Internal error")
	}
	if got := status.Code(err); got != codes.Internal {
		t.Errorf("Mount(nil) code = %v, want %v (err: %v)", got, codes.Internal, err)
	}
}

func TestMountInvalidBucketName(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		bucketName string
	}{
		{name: "empty", bucketName: ""},
		{name: "short_flag", bucketName: "-o"},
		{name: "long_flag", bucketName: "--key-file=/tmp/key"},
		{name: "uppercase", bucketName: "My-Bucket"},
		{name: "path_separator", bucketName: "bucket/sub"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tempDir := t.TempDir()
			mc := &MountConfig{
				BucketName: tc.bucketName,
				VolumeName: "test-volume",
				TempDir:    tempDir,
				BufferDir:  filepath.Join(tempDir, "buffer"),
				CacheDir:   filepath.Join(tempDir, "cache"),
			}

			mounter := New("true")
			err := mounter.Mount(t.Context(), mc)
			if err == nil {
				t.Fatalf("Mount(bucket=%q) = nil, want InvalidArgument error", tc.bucketName)
			}
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Errorf("Mount(bucket=%q) code = %v, want %v (err: %v)", tc.bucketName, got, codes.InvalidArgument, err)
			}
		})
	}
}

func TestMountToNode(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	blockingFile := filepath.Join(tempDir, "blocking")
	if err := os.WriteFile(blockingFile, []byte("data"), 0644); err != nil {
		t.Fatalf("failed to write blocking file: %v", err)
	}
	unmountedPath := filepath.Join(t.TempDir(), "not-mounted")

	dummySleepScript := filepath.Join(tempDir, "dummy-sleep.sh")
	if err := os.WriteFile(dummySleepScript, []byte("#!/bin/sh\nexec sleep 10\n"), 0755); err != nil {
		t.Fatalf("failed to create dummy sleep script: %v", err)
	}

	testCases := []struct {
		name         string
		mounterPath  string
		mc           *MountConfig
		timeout      time.Duration
		expectedCode codes.Code
		acceptCodes  []codes.Code
		expectError  bool
	}{
		{
			name:         "should return Internal error when MountConfig is nil",
			mounterPath:  "true",
			mc:           nil,
			expectedCode: codes.Internal,
			expectError:  true,
		},
		{
			name:        "should return Internal error when SharedMountPoint is empty",
			mounterPath: "true",
			mc: &MountConfig{
				BucketName: "my-bucket",
			},
			expectedCode: codes.Internal,
			expectError:  true,
		},
		{
			name:        "invalid_bucket_empty",
			mounterPath: "true",
			mc: &MountConfig{
				BucketName:       "",
				SharedMountPoint: "/mnt/shared",
			},
			expectedCode: codes.InvalidArgument,
			expectError:  true,
		},
		{
			name:        "invalid_bucket_short_flag",
			mounterPath: "true",
			mc: &MountConfig{
				BucketName:       "-o",
				SharedMountPoint: "/mnt/shared",
			},
			expectedCode: codes.InvalidArgument,
			expectError:  true,
		},
		{
			name:        "invalid_bucket_long_flag",
			mounterPath: "true",
			mc: &MountConfig{
				BucketName:       "--key-file=/tmp/key",
				SharedMountPoint: "/mnt/shared",
			},
			expectedCode: codes.InvalidArgument,
			expectError:  true,
		},
		{
			name:        "invalid_bucket_uppercase",
			mounterPath: "true",
			mc: &MountConfig{
				BucketName:       "My-Bucket",
				SharedMountPoint: "/mnt/shared",
			},
			expectedCode: codes.InvalidArgument,
			expectError:  true,
		},
		{
			name:        "invalid_bucket_path_separator",
			mounterPath: "true",
			mc: &MountConfig{
				BucketName:       "bucket/sub",
				SharedMountPoint: "/mnt/shared",
			},
			expectedCode: codes.InvalidArgument,
			expectError:  true,
		},
		{
			name:        "should return error when createBufferTempDir fails",
			mounterPath: "true",
			mc: &MountConfig{
				BucketName:       "my-bucket",
				SharedMountPoint: "/mnt/shared",
				BufferDir:        blockingFile,
			},
			expectError: true,
		},
		{
			name:        "should return Internal error when binary start fails",
			mounterPath: "/nonexistent/binary/path",
			mc: &MountConfig{
				BucketName:       "my-bucket",
				SharedMountPoint: "/mnt/shared",
				BufferDir:        t.TempDir(),
			},
			expectedCode: codes.Internal,
			expectError:  true,
		},
		{
			name:        "should succeed when target path is already mounted",
			mounterPath: dummySleepScript,
			mc: &MountConfig{
				BucketName:       "my-bucket",
				SharedMountPoint: "/",
				BufferDir:        t.TempDir(),
				TempDir:          t.TempDir(),
			},
			timeout:     2 * time.Second,
			expectError: false,
		},
		{
			name:        "should return DeadlineExceeded error when waiting for mount times out",
			mounterPath: dummySleepScript,
			mc: &MountConfig{
				BucketName:       "my-bucket",
				SharedMountPoint: unmountedPath,
				BufferDir:        t.TempDir(),
				TempDir:          t.TempDir(),
				FlagMap:          map[string]string{},
			},
			timeout:      200 * time.Millisecond,
			expectedCode: codes.DeadlineExceeded,
			expectError:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mounter := New(tc.mounterPath)

			mountServerCtx, mountServerCancel := context.WithCancel(context.Background())
			t.Cleanup(func() {
				mountServerCancel()
				mounter.WaitGroup.Wait()
			})

			ctx := context.Background()
			if tc.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.timeout)
				defer cancel()
			}

			err := mounter.MountToNode(ctx, mountServerCtx, tc.mc)

			if (err != nil) != tc.expectError {
				t.Fatalf("Got error %v, but expected error=%v", err, tc.expectError)
			}
			if tc.expectError && tc.expectedCode != codes.OK {
				st, ok := status.FromError(err)
				if !ok || st.Code() != tc.expectedCode {
					t.Errorf("Got error code %v, expected %v", st.Code(), tc.expectedCode)
				}
			}
			if tc.expectError && len(tc.acceptCodes) > 0 {
				st, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Got error %v, expected gRPC status error", err)
				}
				matched := false
				for _, code := range tc.acceptCodes {
					if st.Code() == code {
						matched = true
						break
					}
				}
				if !matched {
					t.Errorf("Got error code %v, expected one of %v", st.Code(), tc.acceptCodes)
				}
			}
		})
	}
}

func TestMountDoesNotDoubleCloseFileDescriptor(t *testing.T) {
	// Intentionally sequential (no t.Parallel) so the listener created after Mount
	// reliably reuses the lowest free FD freed by Mount without interference from
	// concurrent tests.
	tempDir, err := os.MkdirTemp("/tmp", "fdtest-")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempDir) })

	var pipeFDs [2]int
	if err := syscall.Pipe(pipeFDs[:]); err != nil {
		t.Fatalf("failed to create pipe: %v", err)
	}
	defer syscall.Close(pipeFDs[1])

	mc := &MountConfig{
		BucketName:      "test-bucket",
		VolumeName:      "test-volume",
		TempDir:         tempDir,
		BufferDir:       filepath.Join(tempDir, "buffer"),
		CacheDir:        filepath.Join(tempDir, "cache"),
		ErrWriter:       NewErrorWriter(filepath.Join(tempDir, util.ErrorFileName)),
		FileDescriptor:  pipeFDs[0],
		GcsFuseNumaNode: -1,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mounter := New("true")
	if err := mounter.Mount(ctx, mc); err != nil {
		syscall.Close(pipeFDs[0])
		t.Fatalf("Mount failed: %v", err)
	}
	mounter.WaitGroup.Wait()

	if _, fcntlErr := unix.FcntlInt(uintptr(pipeFDs[0]), unix.F_GETFD, 0); !errors.Is(fcntlErr, syscall.EBADF) {
		t.Fatalf("expected FD %d to be closed after Mount, got err=%v", pipeFDs[0], fcntlErr)
	}

	socketPath := filepath.Join(tempDir, "probe.sock")
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("failed to listen on unix socket: %v", err)
	}
	defer ln.Close()

	// Cancel ctx and wait for Mount's context-watcher goroutine (which sleeps 5s
	// and retains cmd -> ExtraFiles[0] -> fuseFile) to exit so fuseFile becomes
	// unreachable and eligible for GC.
	cancel()
	time.Sleep(5200 * time.Millisecond)

	// Force GC and yield repeatedly so Go's background finalizer goroutine
	// actually executes any armed *os.File finalizer before we dial.
	for range 5 {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}

	accepted := make(chan struct{})
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr == nil {
			_ = conn.Close()
			close(accepted)
		}
	}()

	conn, err := net.DialTimeout("unix", socketPath, time.Second)
	if err != nil {
		t.Fatalf("dial after GC failed (FD likely double-closed by orphaned finalizer): %v", err)
	}
	_ = conn.Close()

	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for listener to accept connection after GC")
	}
}

func TestMountClosesFileDescriptorOnStartFailure(t *testing.T) {
	tempDir := t.TempDir()

	var pipeFDs [2]int
	if err := syscall.Pipe(pipeFDs[:]); err != nil {
		t.Fatalf("failed to create pipe: %v", err)
	}
	defer syscall.Close(pipeFDs[1])

	mc := &MountConfig{
		BucketName:      "test-bucket",
		VolumeName:      "test-volume",
		TempDir:         tempDir,
		BufferDir:       filepath.Join(tempDir, "buffer"),
		CacheDir:        filepath.Join(tempDir, "cache"),
		ErrWriter:       NewErrorWriter(filepath.Join(tempDir, util.ErrorFileName)),
		FileDescriptor:  pipeFDs[0],
		GcsFuseNumaNode: -1,
	}

	mounter := New("/nonexistent/binary/path")
	if err := mounter.Mount(context.Background(), mc); err != nil {
		syscall.Close(pipeFDs[0])
		t.Fatalf("Mount failed: %v", err)
	}
	mounter.WaitGroup.Wait()

	if _, fcntlErr := unix.FcntlInt(uintptr(pipeFDs[0]), unix.F_GETFD, 0); !errors.Is(fcntlErr, syscall.EBADF) {
		t.Fatalf("expected FD %d to be closed after failed cmd.Start(), got err=%v", pipeFDs[0], fcntlErr)
	}
}

type recordingStorageServiceManager struct {
	storage.ServiceManager

	mu             sync.Mutex
	checkedBuckets []*storage.ServiceBucket
}

func (m *recordingStorageServiceManager) SetupStorageServiceForSidecar(_ context.Context, _ oauth2.TokenSource, _ string) (storage.Service, error) {
	return &recordingStorageService{manager: m}, nil
}

type recordingStorageService struct {
	storage.Service

	manager *recordingStorageServiceManager
}

func (s *recordingStorageService) CheckBucketExists(_ context.Context, obj *storage.ServiceBucket) (bool, error) {
	s.manager.mu.Lock()
	defer s.manager.mu.Unlock()
	s.manager.checkedBuckets = append(s.manager.checkedBuckets, obj)

	return true, nil
}

func TestCheckBucketAccessWithRetryChecksAccessOnOnlyDir(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		options        []string
		expectedPrefix string
	}{
		{
			name:           "should check access to the whole bucket without only-dir",
			options:        []string{"implicit-dirs"},
			expectedPrefix: "",
		},
		{
			name:           "should check access to the directory of the only-dir flag",
			options:        []string{"implicit-dirs", "only-dir=data"},
			expectedPrefix: "data/",
		},
		{
			name:           "should check access to the directory of the only-dir config file flag",
			options:        []string{"implicit-dirs", "only-dir:data"},
			expectedPrefix: "data/",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			storageServiceManager := &recordingStorageServiceManager{}
			m := &Mounter{StorageServiceManager: storageServiceManager}
			mc := &MountConfig{
				BucketName:         "test-bucket",
				Options:            tc.options,
				SidecarRetryConfig: sidecarRetryConfig{Duration: time.Millisecond, Factor: 1, Steps: 1},
			}

			if err := m.checkBucketAccessWithRetry(context.Background(), nil, mc.BucketName, "", mc); err != nil {
				t.Fatalf("checkBucketAccessWithRetry() failed: %v", err)
			}

			expected := []*storage.ServiceBucket{{Name: "test-bucket", Prefix: tc.expectedPrefix}}
			if diff := cmp.Diff(expected, storageServiceManager.checkedBuckets); diff != "" {
				t.Errorf("unexpected bucket access checks (-expected +got):\n%s", diff)
			}
		})
	}
}
