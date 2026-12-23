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

package sidecarmounter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"gopkg.in/yaml.v3"
)

var (
	defaultFlagMap = map[string]string{
		"app-name":    GCSFuseAppName,
		"temp-dir":    "test-buffer-dir/temp-dir",
		"config-file": "test-config-file",
		"foreground":  "",
		"uid":         "0",
		"gid":         "0",
	}

	defaultConfigFileFlagMap = map[string]string{
		"logging:file-path": "/dev/fd/1",
		"logging:format":    "json",
		"cache-dir":         "",
	}

	invalidArgs = []string{
		"temp-dir",
		"config-file",
		"foreground",
		"log-file",
		"log-format",
		"key-file",
		"token-url",
		"reuse-token-from-url",
		"o",
		"cache-dir",
		"kernel-params-file",
	}
)

func TestPrepareMountArgs(t *testing.T) {
	// Do not parallelize [e.g t.Parallel()] because all testcases share testPrometheusPort.

	testCases := []struct {
		name                                   string
		mc                                     *MountConfig
		expectedArgs                           map[string]string
		expectedConfigMapArgs                  map[string]string
		expectNumaNode                         bool
		expectedNumaNode                       int
		expectedStorageEndpoint                string
		expectedEnableSidecarBucketAccessCheck bool
	}{
		{
			name: "should return valid args correctly",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
			},
			expectedArgs:          defaultFlagMap,
			expectedConfigMapArgs: defaultConfigFileFlagMap,
		},
		{
			name: "should return valid args with options correctly",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"uid=100", "gid=200", "token-server-identity-provider=https://fakeresource", "debug_gcs", "max-conns-per-host=10", "implicit-dirs", "write:create-empty-file:false", "logging:severity:error", "write:create-empty-file:true"},
			},
			expectedArgs: map[string]string{
				"implicit-dirs":      "",
				"app-name":           GCSFuseAppName,
				"temp-dir":           "test-buffer-dir/temp-dir",
				"config-file":        "test-config-file",
				"foreground":         "",
				"uid":                "100",
				"gid":                "200",
				"debug_gcs":          "",
				"max-conns-per-host": "10",
			},
			expectedConfigMapArgs: map[string]string{
				"logging:file-path":       "/dev/fd/1",
				"logging:format":          "json",
				"logging:severity":        "error",
				"write:create-empty-file": "true",
				"cache-dir":               "",
			},
		},
		{
			name: "should return valid args with bool options correctly",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"uid=100", "gid=200", "debug_gcs", "max-conns-per-host=10", "implicit-dirs=true"},
			},
			expectedArgs: map[string]string{
				"implicit-dirs":      "true",
				"app-name":           GCSFuseAppName,
				"temp-dir":           "test-buffer-dir/temp-dir",
				"config-file":        "test-config-file",
				"foreground":         "",
				"uid":                "100",
				"gid":                "200",
				"debug_gcs":          "",
				"max-conns-per-host": "10",
			},
			expectedConfigMapArgs: defaultConfigFileFlagMap,
		},
		{
			name: "should return valid args with error correctly",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    invalidArgs,
			},
			expectedArgs:          defaultFlagMap,
			expectedConfigMapArgs: defaultConfigFileFlagMap,
		},
		{
			name: "should return valid args with custom app-name",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"app-name=Vertex"},
			},
			expectedArgs: map[string]string{
				"app-name":    GCSFuseAppName + "-Vertex",
				"temp-dir":    "test-buffer-dir/temp-dir",
				"config-file": "test-config-file",
				"foreground":  "",
				"uid":         "0",
				"gid":         "0",
			},
			expectedConfigMapArgs: defaultConfigFileFlagMap,
		},
		{
			name: "should concatenate multiple o= flags for shared node mount",
			mc: &MountConfig{
				BucketName:       "test-bucket",
				BufferDir:        "test-buffer-dir",
				CacheDir:         "test-cache-dir",
				ConfigFile:       "test-config-file",
				SharedMountPoint: "/shared-mount",
				Options:          []string{"o=allow_other,default_permissions", "o=ro", "o=noexec"},
			},
			expectedArgs: map[string]string{
				"app-name":    GCSFuseAppName,
				"temp-dir":    "test-buffer-dir/temp-dir",
				"config-file": "test-config-file",
				"foreground":  "",
				"uid":         "0",
				"gid":         "0",
				"o":           "allow_other,default_permissions,ro,noexec",
			},
			expectedConfigMapArgs: defaultConfigFileFlagMap,
		},
		{
			name: "should return valid args when file cache is disabled",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"file-cache:max-size-mb:0"},
			},
			expectedArgs: defaultFlagMap,
			expectedConfigMapArgs: map[string]string{
				"logging:file-path":      "/dev/fd/1",
				"logging:format":         "json",
				"cache-dir":              "",
				"file-cache:max-size-mb": "0",
			},
		},
		{
			name: "should return valid args when file cache is enabled with unlimited size",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"file-cache:max-size-mb:-1"},
			},
			expectedArgs: defaultFlagMap,
			expectedConfigMapArgs: map[string]string{
				"logging:file-path":      "/dev/fd/1",
				"logging:format":         "json",
				"cache-dir":              "test-cache-dir",
				"file-cache:max-size-mb": "-1",
			},
		},
		{
			name: "should return valid args when file cache is enabled with a max size",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"file-cache:max-size-mb:100"},
			},
			expectedArgs: defaultFlagMap,
			expectedConfigMapArgs: map[string]string{
				"logging:file-path":      "/dev/fd/1",
				"logging:format":         "json",
				"cache-dir":              "test-cache-dir",
				"file-cache:max-size-mb": "100",
			},
		},
		{
			name: "should return valid args when metrics is disabled",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{util.DisableMetricsForGKE + ":true"},
			},
			expectedArgs: map[string]string{
				"app-name":        GCSFuseAppName,
				"temp-dir":        "test-buffer-dir/temp-dir",
				"config-file":     "test-config-file",
				"foreground":      "",
				"uid":             "0",
				"gid":             "0",
				"prometheus-port": "0",
			},
			expectedConfigMapArgs: defaultConfigFileFlagMap,
		},
		{
			name: "should return valid args when metrics is enabled",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{util.DisableMetricsForGKE + ":false"},
			},
			expectedArgs: map[string]string{
				"app-name":    GCSFuseAppName,
				"temp-dir":    "test-buffer-dir/temp-dir",
				"config-file": "test-config-file",
				"foreground":  "",
				"uid":         "0",
				"gid":         "0",
			},
			expectedConfigMapArgs: defaultConfigFileFlagMap,
		},
		{
			name: "should override cache-dir when file cache medium is ram",
			mc: &MountConfig{
				BucketName:      "test-bucket",
				BufferDir:       "test-buffer-dir",
				CacheDir:        "test-cache-dir",
				ConfigFile:      "test-config-file",
				FileCacheMedium: "ram",
				VolumeName:      "volume-name",
			},
			expectedArgs: map[string]string{
				"app-name":    GCSFuseAppName,
				"temp-dir":    "test-buffer-dir/temp-dir",
				"config-file": "test-config-file",
				"foreground":  "",
				"uid":         "0",
				"gid":         "0",
			},
			expectedConfigMapArgs: map[string]string{
				"logging:file-path": "/dev/fd/1",
				"logging:format":    "json",
				"cache-dir":         "/gcsfuse-file-cache-ram-disk/.volumes/volume-name",
			},
		},
		{
			name: "should override cache-dir without .volumes subdirectory when SharedMountPoint is set",
			mc: &MountConfig{
				BucketName:       "test-bucket",
				BufferDir:        "test-buffer-dir",
				CacheDir:         "test-cache-dir",
				ConfigFile:       "test-config-file",
				FileCacheMedium:  "ram",
				VolumeName:       "volume-name",
				SharedMountPoint: "/mnt/shared",
			},
			expectedArgs: map[string]string{
				"app-name":    GCSFuseAppName,
				"temp-dir":    "test-buffer-dir/temp-dir",
				"config-file": "test-config-file",
				"foreground":  "",
				"uid":         "0",
				"gid":         "0",
			},
			expectedConfigMapArgs: map[string]string{
				"logging:file-path": "/dev/fd/1",
				"logging:format":    "json",
				"cache-dir":         "/gcsfuse-file-cache-ram-disk",
			},
		},
		{
			name: "should override cache-dir when file cache medium is lssd",
			mc: &MountConfig{
				BucketName:      "test-bucket",
				BufferDir:       "test-buffer-dir",
				CacheDir:        "test-cache-dir",
				ConfigFile:      "test-config-file",
				FileCacheMedium: "lssd",
				VolumeName:      "volume-name",
			},
			expectedArgs: map[string]string{
				"app-name":    GCSFuseAppName,
				"temp-dir":    "test-buffer-dir/temp-dir",
				"config-file": "test-config-file",
				"foreground":  "",
				"uid":         "0",
				"gid":         "0",
			},
			expectedConfigMapArgs: map[string]string{
				"logging:file-path": "/dev/fd/1",
				"logging:format":    "json",
				"cache-dir":         "/gcsfuse-file-cache-ephemeral-disk/.volumes/volume-name",
			},
		},
		{
			name: "should correctly parse storage-endpoint-internal with a port",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"storage-endpoint-internal=custom-service.my-system.svc.cluster.local:8080"},
			},
			expectedArgs: map[string]string{
				"app-name":    GCSFuseAppName,
				"temp-dir":    "test-buffer-dir/temp-dir",
				"config-file": "test-config-file",
				"foreground":  "",
				"uid":         "0",
				"gid":         "0",
			},
			expectedConfigMapArgs:   defaultConfigFileFlagMap,
			expectedStorageEndpoint: "custom-service.my-system.svc.cluster.local:8080",
		},
		{
			name: "should correctly parse storage-endpoint-internal with a port, even if custom-endpoint is also specified",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"storage-endpoint-internal=custom-service.my-system.svc.cluster.local:8080", "custom-endpoint=storage.fakeapis.goog:443"},
			},
			expectedArgs: map[string]string{
				"app-name":        GCSFuseAppName,
				"temp-dir":        "test-buffer-dir/temp-dir",
				"config-file":     "test-config-file",
				"foreground":      "",
				"uid":             "0",
				"gid":             "0",
				"custom-endpoint": "storage.fakeapis.goog:443",
			},
			expectedConfigMapArgs: defaultConfigFileFlagMap,
			// The storage endpoint should ignore custom-endpoint.
			expectedStorageEndpoint: "custom-service.my-system.svc.cluster.local:8080",
		},
		{
			name: "should return valid args with newly allowed flags",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"experimental-local-file-cache", "logging:log-rotate:max-file-size-mb:100", "logging:log-rotate:backup-file-count:3", "logging:log-rotate:compress:true"},
			},
			expectedArgs: map[string]string{
				"app-name":                      GCSFuseAppName,
				"temp-dir":                      "test-buffer-dir/temp-dir",
				"config-file":                   "test-config-file",
				"foreground":                    "",
				"uid":                           "0",
				"gid":                           "0",
				"experimental-local-file-cache": "",
			},
			expectedConfigMapArgs: map[string]string{
				"logging:file-path":                    "/dev/fd/1",
				"logging:format":                       "json",
				"cache-dir":                            "",
				"logging:log-rotate:max-file-size-mb":  "100",
				"logging:log-rotate:backup-file-count": "3",
				"logging:log-rotate:compress":          "true",
			},
		},
		{
			name: "should process multi nic configuration correctly",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"experimental-local-socket-address=128.0.0.1", "gcs-fuse-numa-node=2"},
			},
			expectedArgs: map[string]string{
				"app-name":                          GCSFuseAppName,
				"temp-dir":                          "test-buffer-dir/temp-dir",
				"config-file":                       "test-config-file",
				"foreground":                        "",
				"uid":                               "0",
				"gid":                               "0",
				"experimental-local-socket-address": "128.0.0.1",
			},
			expectedConfigMapArgs: map[string]string{
				"logging:file-path": "/dev/fd/1",
				"logging:format":    "json",
				"cache-dir":         "",
			},
			expectNumaNode:   true,
			expectedNumaNode: 2,
		},
		{
			name: "should ignore invalid numa node",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"experimental-local-socket-address=128.0.0.1", "gcs-fuse-numa-node=excitement"},
			},
			expectedArgs: map[string]string{
				"app-name":                          GCSFuseAppName,
				"temp-dir":                          "test-buffer-dir/temp-dir",
				"config-file":                       "test-config-file",
				"foreground":                        "",
				"uid":                               "0",
				"gid":                               "0",
				"experimental-local-socket-address": "128.0.0.1",
			},
			expectedConfigMapArgs: map[string]string{
				"logging:file-path": "/dev/fd/1",
				"logging:format":    "json",
				"cache-dir":         "",
			},
		},
		{
			name: "should return valid args when kernel params flag is enabled",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				TempDir:    "test-temp-dir",
				Options:    []string{util.EnableGCSFuseKernelParams + "=true", "kernel-params-file=foo", "file-system:kernel-params-file:bar"},
			},
			expectedArgs: map[string]string{
				"app-name":    GCSFuseAppName,
				"temp-dir":    "test-buffer-dir/temp-dir",
				"config-file": "test-config-file",
				"foreground":  "",
				"uid":         "0",
				"gid":         "0",
			},
			expectedConfigMapArgs: map[string]string{
				"logging:file-path":        "/dev/fd/1",
				"logging:format":           "json",
				"cache-dir":                "",
				KernelParamsFileConfigFlag: filepath.Join("test-temp-dir", util.GCSFuseKernelParamsFileName),
			},
		},
		{
			name: "should return valid args when kernel params flag is disabled",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				TempDir:    "test-temp-dir",
				Options:    []string{"kernel-params-file=foo", "file-system:kernel-params-file:bar"},
			},
			expectedArgs: map[string]string{
				"app-name":    GCSFuseAppName,
				"temp-dir":    "test-buffer-dir/temp-dir",
				"config-file": "test-config-file",
				"foreground":  "",
				"uid":         "0",
				"gid":         "0",
			},
			expectedConfigMapArgs: map[string]string{
				"logging:file-path": "/dev/fd/1",
				"logging:format":    "json",
				"cache-dir":         "",
			},
		},
		{
			name: "should parse pod name and pod uid when cloud profiler is enabled",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				TempDir:    "test-temp-dir",
				Options:    []string{util.EnableCloudProfilerForSidecarConst + "=true", util.PodNameConst + "=my-pod", util.PodUIDConst + "=my-uid"},
			},
			expectedArgs: map[string]string{
				"app-name":                    GCSFuseAppName,
				"temp-dir":                    "test-buffer-dir/temp-dir",
				"config-file":                 "test-config-file",
				"foreground":                  "",
				"uid":                         "0",
				"gid":                         "0",
				util.EnableCloudProfilerConst: "",
				"cloud-profiler-label":        "my-pod_my-uid",
			},
			expectedConfigMapArgs: map[string]string{
				"logging:file-path": "/dev/fd/1",
				"logging:format":    "json",
				"cache-dir":         "",
			},
		},
		{
			name: "should not enable cloud profiler when enable-cloud-profiler=false is explicitly passed",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				TempDir:    "test-temp-dir",
				Options:    []string{util.EnableCloudProfilerForSidecarConst + "=true", util.PodNameConst + "=my-pod", util.PodUIDConst + "=my-uid", util.EnableCloudProfilerConst + "=false"},
			},
			expectedArgs: map[string]string{
				"app-name":                    GCSFuseAppName,
				"temp-dir":                    "test-buffer-dir/temp-dir",
				"config-file":                 "test-config-file",
				"foreground":                  "",
				"uid":                         "0",
				"gid":                         "0",
				util.EnableCloudProfilerConst: "false",
			},
			expectedConfigMapArgs: map[string]string{
				"logging:file-path": "/dev/fd/1",
				"logging:format":    "json",
				"cache-dir":         "",
			},
		},
		{
			name: "should respect enable-sidecar-bucket-access-check=true",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"enable-sidecar-bucket-access-check=true"},
			},
			expectedArgs:                           defaultFlagMap,
			expectedConfigMapArgs:                  defaultConfigFileFlagMap,
			expectedEnableSidecarBucketAccessCheck: true,
		},
		{
			name: "should respect enable-sidecar-bucket-access-check=false",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"enable-sidecar-bucket-access-check=false"},
			},
			expectedArgs:                           defaultFlagMap,
			expectedConfigMapArgs:                  defaultConfigFileFlagMap,
			expectedEnableSidecarBucketAccessCheck: false,
		},
		{
			name: "should respect first enable-sidecar-bucket-access-check=false when followed by true (due to alphabetical order)",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"enable-sidecar-bucket-access-check=false", "enable-sidecar-bucket-access-check=true"},
			},
			expectedArgs:                           defaultFlagMap,
			expectedConfigMapArgs:                  defaultConfigFileFlagMap,
			expectedEnableSidecarBucketAccessCheck: false,
		},
		{
			name: "should respect first enable-sidecar-bucket-access-check=true when followed by false",
			mc: &MountConfig{
				BucketName: "test-bucket",
				BufferDir:  "test-buffer-dir",
				CacheDir:   "test-cache-dir",
				ConfigFile: "test-config-file",
				Options:    []string{"enable-sidecar-bucket-access-check=true", "enable-sidecar-bucket-access-check=false"},
			},
			expectedArgs:                           defaultFlagMap,
			expectedConfigMapArgs:                  defaultConfigFileFlagMap,
			expectedEnableSidecarBucketAccessCheck: true,
		},
	}

	testPrometheusPort := prometheusPort
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			found := slices.Contains(tc.mc.Options, util.DisableMetricsForGKE+":true")
			if !found {
				tc.expectedArgs["prometheus-port"] = strconv.Itoa(testPrometheusPort)
			}
			// Increase port value to match behavior of prepareMountArgs()
			testPrometheusPort++

			tc.mc.prepareMountArgs()
			if !reflect.DeepEqual(tc.mc.FlagMap, tc.expectedArgs) {
				t.Errorf("Got args %v, but expected %v", tc.mc.FlagMap, tc.expectedArgs)
			}

			if !reflect.DeepEqual(tc.mc.ConfigFileFlagMap, tc.expectedConfigMapArgs) {
				t.Errorf("Got config file args %v, but expected %v", tc.mc.ConfigFileFlagMap, tc.expectedConfigMapArgs)
			}

			if tc.expectNumaNode {
				if tc.mc.GcsFuseNumaNode != tc.expectedNumaNode {
					t.Errorf("Got numa node %d, but expected %d", tc.mc.GcsFuseNumaNode, tc.expectedNumaNode)
				}
			} else {
				if tc.mc.GcsFuseNumaNode != -1 {
					t.Errorf("Got numa node %d, but expected none (-1)", tc.mc.GcsFuseNumaNode)
				}
			}
			if tc.expectedStorageEndpoint != "" && tc.expectedStorageEndpoint != tc.mc.StorageEndpoint {
				t.Errorf("Got storage endpoint %s, but expected %s", tc.mc.StorageEndpoint, tc.expectedStorageEndpoint)
			}
			if tc.mc.EnableSidecarBucketAccessCheck != tc.expectedEnableSidecarBucketAccessCheck {
				t.Errorf("Got EnableSidecarBucketAccessCheck %t, but expected %t", tc.mc.EnableSidecarBucketAccessCheck, tc.expectedEnableSidecarBucketAccessCheck)
			}
		})
	}
}

func TestMountErrorFileCleanup(t *testing.T) {
	t.Parallel()

	tempDir, err := os.MkdirTemp("", "sidecar-mounter-test")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tempDir)

	errFilePath := filepath.Join(tempDir, util.ErrorFileName)
	if err := os.WriteFile(errFilePath, []byte("fake error"), 0644); err != nil {
		t.Fatalf("failed to write error file: %v", err)
	}

	// Use syscall.Pipe so the read FD has no *os.File owner with a GC finalizer,
	// matching util.RecvMsg in production.
	var pipeFDs [2]int
	if err := syscall.Pipe(pipeFDs[:]); err != nil {
		t.Fatalf("failed to create pipe: %v", err)
	}
	defer syscall.Close(pipeFDs[1])

	mc := &MountConfig{
		BucketName:     "test-bucket",
		VolumeName:     "test-volume",
		TempDir:        tempDir,
		BufferDir:      filepath.Join(tempDir, "buffer"),
		CacheDir:       filepath.Join(tempDir, "cache"),
		ErrWriter:      NewErrorWriter(errFilePath),
		FileDescriptor: pipeFDs[0],
	}

	mounter := New("true")
	if err := mounter.Mount(context.Background(), mc); err != nil {
		syscall.Close(pipeFDs[0])
		t.Fatalf("Mount failed: %v", err)
	}
	mounter.WaitGroup.Wait()

	if _, err := os.Stat(errFilePath); !os.IsNotExist(err) {
		t.Fatalf("expected error file to be deleted, but it still exists (or another error occurred: %v)", err)
	}
}

func TestPrepareConfigFile(t *testing.T) {
	testCases := []struct {
		name           string
		mc             *MountConfig
		configMapArgs  map[string]string
		expectedConfig map[string]interface{}
		expectedErr    bool
	}{
		{
			name: "should create valid config file correctly",
			mc: &MountConfig{
				ConfigFile: "./test-config-file.yaml",
				ConfigFileFlagMap: map[string]string{
					"logging:file-path":                     "/dev/fd/1",
					"logging:format":                        "json",
					"logging:severity":                      "error",
					"write:create-empty-file":               "true",
					"file-cache:max-size-mb":                "10000",
					"file-cache:cache-file-for-range-read":  "true",
					"metadata-cache:stat-cache-max-size-mb": "1000",
					"metadata-cache:type-cache-max-size-mb": "-1",
					"cache-dir":                             "/gcsfuse-cache/.volumes/volume-name",
				},
			},
			expectedConfig: map[string]interface{}{
				"logging": map[string]interface{}{
					"file-path": "/dev/fd/1",
					"format":    "json",
					"severity":  "error",
				},
				"write": map[string]interface{}{
					"create-empty-file": true,
				},
				"file-cache": map[string]interface{}{
					"max-size-mb":               10000,
					"cache-file-for-range-read": true,
				},
				"metadata-cache": map[string]interface{}{
					"stat-cache-max-size-mb": 1000,
					"type-cache-max-size-mb": -1,
				},
				"cache-dir": "/gcsfuse-cache/.volumes/volume-name",
			},
		},
		{
			name: "should create valid config file when hostnetwork is enabled and token server feature is supported",
			mc: &MountConfig{
				ConfigFile: "./test-config-file.yaml",
				TempDir:    "/gcsfuse-tmp/.volumes/vol1",
				ConfigFileFlagMap: map[string]string{
					"logging:file-path":                     "/dev/fd/1",
					"logging:format":                        "json",
					"logging:severity":                      "error",
					"write:create-empty-file":               "true",
					"file-cache:max-size-mb":                "10000",
					"file-cache:cache-file-for-range-read":  "true",
					"metadata-cache:stat-cache-max-size-mb": "1000",
					"metadata-cache:type-cache-max-size-mb": "-1",
					"cache-dir":                             "/gcsfuse-cache/.volumes/volume-name",
				},
				HostNetworkKSAOptIn:         true,
				TokenServerIdentityProvider: "https://container.googleapis.com/v1/projects/fake-project/locations/us-central1/clusters/fake-cluster",
			},
			expectedConfig: map[string]interface{}{
				"logging": map[string]interface{}{
					"file-path": "/dev/fd/1",
					"format":    "json",
					"severity":  "error",
				},
				"write": map[string]interface{}{
					"create-empty-file": true,
				},
				"file-cache": map[string]interface{}{
					"max-size-mb":               10000,
					"cache-file-for-range-read": true,
				},
				"metadata-cache": map[string]interface{}{
					"stat-cache-max-size-mb": 1000,
					"type-cache-max-size-mb": -1,
				},
				"cache-dir": "/gcsfuse-cache/.volumes/volume-name",
				"gcs-auth":  map[string]interface{}{"token-url": "unix:///gcsfuse-tmp/.volumes/vol1/token.sock"},
			},
		},
		{
			name: "should create valid config file when file cache medium is ram",
			mc: &MountConfig{
				ConfigFile: "./test-config-file.yaml",
				TempDir:    "/gcsfuse-tmp/.volumes/vol1",
				ConfigFileFlagMap: map[string]string{
					"logging:file-path":                     "/dev/fd/1",
					"logging:format":                        "json",
					"logging:severity":                      "error",
					"write:create-empty-file":               "true",
					"file-cache:max-size-mb":                "10000",
					"file-cache:cache-file-for-range-read":  "true",
					"metadata-cache:stat-cache-max-size-mb": "1000",
					"metadata-cache:type-cache-max-size-mb": "-1",
					"cache-dir":                             "/gcsfuse-file-cache-ram-disk/.volumes/volume-name",
				},
				FileCacheMedium:             "ram",
				TokenServerIdentityProvider: "https://container.googleapis.com/v1/projects/fake-project/locations/us-central1/clusters/fake-cluster",
			},
			expectedConfig: map[string]interface{}{
				"logging": map[string]interface{}{
					"file-path": "/dev/fd/1",
					"format":    "json",
					"severity":  "error",
				},
				"write": map[string]interface{}{
					"create-empty-file": true,
				},
				"file-cache": map[string]interface{}{
					"max-size-mb":               10000,
					"cache-file-for-range-read": true,
				},
				"metadata-cache": map[string]interface{}{
					"stat-cache-max-size-mb": 1000,
					"type-cache-max-size-mb": -1,
				},
				"cache-dir": "/gcsfuse-file-cache-ram-disk/.volumes/volume-name",
			},
		},
		{
			name: "should create valid config file when file cache medium is lssd",
			mc: &MountConfig{
				ConfigFile: "./test-config-file.yaml",
				TempDir:    "/gcsfuse-tmp/.volumes/vol1",
				ConfigFileFlagMap: map[string]string{
					"logging:file-path":                     "/dev/fd/1",
					"logging:format":                        "json",
					"logging:severity":                      "error",
					"write:create-empty-file":               "true",
					"file-cache:max-size-mb":                "10000",
					"file-cache:cache-file-for-range-read":  "true",
					"metadata-cache:stat-cache-max-size-mb": "1000",
					"metadata-cache:type-cache-max-size-mb": "-1",
					"cache-dir":                             "/gcsfuse-file-cache-ephemeral-disk/.volumes/volume-name",
				},
				FileCacheMedium:             "lssd",
				TokenServerIdentityProvider: "https://container.googleapis.com/v1/projects/fake-project/locations/us-central1/clusters/fake-cluster",
			},
			expectedConfig: map[string]interface{}{
				"logging": map[string]interface{}{
					"file-path": "/dev/fd/1",
					"format":    "json",
					"severity":  "error",
				},
				"write": map[string]interface{}{
					"create-empty-file": true,
				},
				"file-cache": map[string]interface{}{
					"max-size-mb":               10000,
					"cache-file-for-range-read": true,
				},
				"metadata-cache": map[string]interface{}{
					"stat-cache-max-size-mb": 1000,
					"type-cache-max-size-mb": -1,
				},
				"cache-dir": "/gcsfuse-file-cache-ephemeral-disk/.volumes/volume-name",
			},
		},
		{
			name: "should create valid config file without .volumes subdirectory when SharedMountPoint is set",
			mc: &MountConfig{
				ConfigFile: "./test-config-file.yaml",
				TempDir:    "test-temp-dir",
				ConfigFileFlagMap: map[string]string{
					"logging:file-path":                     "/dev/fd/1",
					"logging:format":                        "json",
					"logging:severity":                      "error",
					"write:create-empty-file":               "true",
					"file-cache:max-size-mb":                "10000",
					"file-cache:cache-file-for-range-read":  "true",
					"metadata-cache:stat-cache-max-size-mb": "1000",
					"metadata-cache:type-cache-max-size-mb": "-1",
					"cache-dir":                             "/gcsfuse-file-cache-ram-disk",
				},
				VolumeName:       "volume-name",
				FileCacheMedium:  "ram",
				SharedMountPoint: "/mnt/shared",
			},
			expectedConfig: map[string]interface{}{
				"logging": map[string]interface{}{
					"file-path": "/dev/fd/1",
					"format":    "json",
					"severity":  "error",
				},
				"write": map[string]interface{}{
					"create-empty-file": true,
				},
				"file-cache": map[string]interface{}{
					"max-size-mb":               10000,
					"cache-file-for-range-read": true,
				},
				"metadata-cache": map[string]interface{}{
					"stat-cache-max-size-mb": 1000,
					"type-cache-max-size-mb": -1,
				},
				"cache-dir": "/gcsfuse-file-cache-ram-disk",
			},
		},
		{
			name: "should throw error when incorrect flag is passed",
			mc: &MountConfig{
				ConfigFile: "./test-config-file.yaml",
				ConfigFileFlagMap: map[string]string{
					"logging:file-path": "/dev/fd/1",
					"logging:format":    "json",
					"logging":           "invalid",
				},
			},
			expectedErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Move the config file, if used, to a temp dir, so tests can run in parallel.
			if tc.mc.ConfigFile != "" {
				tmp, err := os.MkdirTemp("/tmp/", "prepare-config-file-")
				if err != nil {
					t.Fatalf("failed to setup tmp dir: %v", err)
				}
				defer os.RemoveAll(tmp)
				tc.mc.ConfigFile = filepath.Join(tmp, tc.mc.ConfigFile)
			}

			err := tc.mc.prepareConfigFile()

			if (err != nil) != tc.expectedErr {
				t.Errorf("Got error %v, but expected error %v", err, tc.expectedErr)
			}

			if tc.expectedErr {
				return
			}

			data, err := os.ReadFile(tc.mc.ConfigFile)
			if err != nil {
				t.Errorf("failed to read generated config file %q", tc.mc.ConfigFile)
			}

			var config map[string]interface{}

			err = yaml.Unmarshal(data, &config)
			if err != nil {
				t.Errorf("failed to parse generated config file %q", tc.mc.ConfigFile)
			}

			if !reflect.DeepEqual(config, tc.expectedConfig) {
				t.Errorf("Got config %v, but expected %v", config, tc.expectedConfig)
			}

			os.Remove(tc.mc.ConfigFile)
		})
	}
}

func TestPrepareMountArgs_AutoGoMemLimit(t *testing.T) {
	// Do not parallelize because prepareMountArgs modifies shared prometheusPort.

	testCases := []struct {
		name           string
		options        []string
		expectedEnable bool
		expectedRatio  float64
	}{
		{
			name:           "enable and ratio flags provided, expect both fields parsed correctly",
			options:        []string{"enable-auto-gomemlimit=true", "auto-gomemlimit-ratio=0.85"},
			expectedEnable: true,
			expectedRatio:  0.85,
		},
		{
			name:           "enable flag set to false, expect enable field false and ratio parsed correctly",
			options:        []string{"enable-auto-gomemlimit=false", "auto-gomemlimit-ratio=0.9"},
			expectedEnable: false,
			expectedRatio:  0.9,
		},
		{
			name:           "no gomemlimit flags provided, expect default ratio retained",
			options:        []string{"some-other-flag=true"},
			expectedEnable: false,
			expectedRatio:  0.95, // 0.95 is the default we set prior to calling prepareMountArgs
		},
		{
			name:           "invalid ratio string provided, expect default ratio retained",
			options:        []string{"enable-auto-gomemlimit=true", "auto-gomemlimit-ratio=not-a-number"},
			expectedEnable: true,
			expectedRatio:  0.95,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mc := &MountConfig{
				Options: tc.options,
				// Simulate the default value set by NewMountConfig
				AutoGoMemLimitRatio: 0.95,
			}

			// Execute the parsing logic
			mc.prepareMountArgs()

			if mc.EnableAutoGoMemLimit != tc.expectedEnable {
				t.Errorf("Got EnableAutoGoMemLimit %v, expected %v", mc.EnableAutoGoMemLimit, tc.expectedEnable)
			}

			if mc.AutoGoMemLimitRatio != tc.expectedRatio {
				t.Errorf("Got AutoGoMemLimitRatio %v, expected %v", mc.AutoGoMemLimitRatio, tc.expectedRatio)
			}
		})
	}
}

func TestPrepareMountArgs_EnableGrpcByDefault(t *testing.T) {
	// Do not parallelize because prepareMountArgs modifies shared prometheusPort.

	testCases := []struct {
		name                   string
		options                []string
		expectedFlagVal        string
		expectedClientProtocol string
	}{
		{
			name:                   "enable-grpc-by-default true passes flag through, does not set client-protocol",
			options:                []string{"enable-grpc-by-default=true"},
			expectedFlagVal:        "true",
			expectedClientProtocol: "",
		},
		{
			name:                   "enable-grpc-by-default false passes flag through",
			options:                []string{"enable-grpc-by-default=false"},
			expectedFlagVal:        "false",
			expectedClientProtocol: "",
		},
		{
			name:                   "no enable-grpc-by-default provided",
			options:                []string{"some-other-flag=true"},
			expectedFlagVal:        "",
			expectedClientProtocol: "",
		},
		{
			name:                   "enable-grpc-by-default true with user-specified client-protocol=http1 passes both through",
			options:                []string{"enable-grpc-by-default=true", "client-protocol=http1"},
			expectedFlagVal:        "true",
			expectedClientProtocol: "http1",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mc := &MountConfig{
				Options: tc.options,
			}

			mc.prepareMountArgs()

			if got := mc.FlagMap[util.EnableGrpcByDefaultConst]; got != tc.expectedFlagVal {
				t.Errorf("Got FlagMap[%q] %q, expected %q", util.EnableGrpcByDefaultConst, got, tc.expectedFlagVal)
			}

			if got := mc.FlagMap["client-protocol"]; got != tc.expectedClientProtocol {
				t.Errorf("Got FlagMap[%q] %q, expected %q", "client-protocol", got, tc.expectedClientProtocol)
			}
		})
	}
}

func TestReadDriverFlagsForDefaulting(t *testing.T) {
	t.Parallel()

	testcases := []struct {
		name          string
		fileExists    bool
		unreadable    bool
		fileContent   string
		expectedFlags map[string]string
		expectErr     bool
	}{
		{
			name:          "File does not exist",
			fileExists:    false,
			expectedFlags: map[string]string{},
			expectErr:     false,
		},
		{
			name:        "File exists and contains flags",
			fileExists:  true,
			fileContent: "machine-type:e2-standard-4\ndisable-autoconfig:false\n",
			expectedFlags: map[string]string{
				"machine-type":       "e2-standard-4",
				"disable-autoconfig": "false",
			},
			expectErr: false,
		},
		{
			name:       "File exists but is unreadable",
			unreadable: true,
			expectErr:  true,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			flagFilePath := filepath.Join(t.TempDir(), "flags-for-defaulting")

			if tc.unreadable {
				// Create a directory to fail os.ReadFile with EISDIR.
				// This simulates an unreadable file consistently across root and non-root environments.
				if err := os.MkdirAll(flagFilePath, 0755); err != nil {
					t.Fatalf("Failed to create dir: %v", err)
				}
			} else if tc.fileExists {
				if err := os.WriteFile(flagFilePath, []byte(tc.fileContent), 0644); err != nil {
					t.Fatalf("Failed to write mock flag file: %v", err)
				}
			}

			flagMap, err := ReadDriverFlagsForDefaulting(flagFilePath)

			if tc.expectErr {
				if err == nil {
					t.Errorf("Expected error reading %s, got nil", flagFilePath)
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error reading %s: %v", flagFilePath, err)
				}
				if !reflect.DeepEqual(flagMap, tc.expectedFlags) {
					t.Errorf("Expected flags %v, got: %v", tc.expectedFlags, flagMap)
				}
			}
		})
	}
}

func TestNewMountConfigRejectsInvalidPayloadAndClosesFD(t *testing.T) {
	// Not parallel: prepareConfigFile cases reach prepareMountArgs(), which mutates
	// package-level prometheusPort.

	marshalConfig := func(t *testing.T, mc MountConfig) []byte {
		t.Helper()
		b, err := json.Marshal(mc)
		if err != nil {
			t.Fatalf("json.Marshal(%+v) error = %v", mc, err)
		}
		return b
	}

	testCases := []struct {
		name          string
		payload       []byte
		wantErrSubstr string
	}{
		{
			name:          "empty_bucket_name",
			payload:       marshalConfig(t, MountConfig{BucketName: ""}),
			wantErrSubstr: "failed to fetch bucket name from CSI driver",
		},
		{
			name:          "short_flag_bucket",
			payload:       marshalConfig(t, MountConfig{BucketName: "-o"}),
			wantErrSubstr: "invalid bucket name",
		},
		{
			name:          "long_flag_bucket",
			payload:       marshalConfig(t, MountConfig{BucketName: "--key-file=/tmp/key"}),
			wantErrSubstr: "invalid bucket name",
		},
		{
			name:          "uppercase_bucket",
			payload:       marshalConfig(t, MountConfig{BucketName: "My-Bucket"}),
			wantErrSubstr: "invalid bucket name",
		},
		{
			name:          "path_separator_bucket",
			payload:       marshalConfig(t, MountConfig{BucketName: "bucket/sub"}),
			wantErrSubstr: "invalid bucket name",
		},
		{
			name:          "malformed_json",
			payload:       []byte("{invalid"),
			wantErrSubstr: "failed to unmarshal the mount config",
		},
		{
			name: "valid_bucket_prepare_config_error_closes_fd",
			payload: marshalConfig(t, MountConfig{
				BucketName: "my-bucket",
				Options:    []string{"logging:format:nested:bad"},
			}),
			wantErrSubstr: "invalid config file flag",
		},
		{
			name: "dynamic_mount_prepare_config_error_closes_fd",
			payload: marshalConfig(t, MountConfig{
				BucketName: "_",
				Options:    []string{"logging:format:nested:bad"},
			}),
			wantErrSubstr: "invalid config file flag",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Keep socket directory path short so AF_UNIX sun_path stays under 108 bytes.
			baseDir, err := os.MkdirTemp("/tmp", "nmc-")
			if err != nil {
				t.Fatalf("os.MkdirTemp() error = %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(baseDir) })

			volDir := filepath.Join(baseDir, "vol")
			if err := os.MkdirAll(volDir, 0o755); err != nil {
				t.Fatalf("os.MkdirAll(%q) error = %v", volDir, err)
			}
			sockPath := filepath.Join(volDir, "socket")
			ln, err := net.Listen("unix", sockPath)
			if err != nil {
				t.Fatalf("net.Listen(%q) error = %v", sockPath, err)
			}
			t.Cleanup(func() { _ = ln.Close() })

			pipeR, pipeW, err := os.Pipe()
			if err != nil {
				t.Fatalf("os.Pipe() error = %v", err)
			}
			t.Cleanup(func() { _ = pipeR.Close() })

			sendErrCh := make(chan error, 1)
			go func() {
				defer pipeW.Close()
				conn, acceptErr := ln.Accept()
				if acceptErr != nil {
					sendErrCh <- acceptErr
					return
				}
				defer conn.Close()
				sendErrCh <- util.SendMsg(conn, int(pipeW.Fd()), tc.payload)
			}()

			mc := NewMountConfig(sockPath, nil)
			// Close the listener before waiting on sendErrCh so Accept cannot hang if Dial failed.
			_ = ln.Close()
			if sendErr := <-sendErrCh; sendErr != nil {
				t.Fatalf("SendMsg() error = %v", sendErr)
			}
			if mc != nil {
				t.Fatalf("NewMountConfig(%q) = %+v, want nil", sockPath, mc)
			}

			errBytes, err := os.ReadFile(filepath.Join(volDir, util.ErrorFileName))
			if err != nil {
				t.Fatalf("os.ReadFile(error) error = %v", err)
			}
			if !strings.Contains(string(errBytes), tc.wantErrSubstr) {
				t.Errorf("error file = %q, want substring %q", string(errBytes), tc.wantErrSubstr)
			}

			// The sender closed pipeW; if NewMountConfig closed its received copy of the FD,
			// reading from pipeR returns io.EOF immediately instead of timing out.
			if err := pipeR.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatalf("pipeR.SetReadDeadline() error = %v", err)
			}
			var buf [1]byte
			n, readErr := pipeR.Read(buf[:])
			if n != 0 || !errors.Is(readErr, io.EOF) {
				t.Errorf("pipeR.Read() = (%d, %v), want (0, io.EOF); received FD likely leaked", n, readErr)
			}
		})
	}
}
