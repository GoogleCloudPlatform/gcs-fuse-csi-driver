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

package driver

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/clientset"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/storage"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/metrics"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"golang.org/x/net/context"
	"golang.org/x/time/rate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	mount "k8s.io/mount-utils"
)

var testVolumeCapability = &csi.VolumeCapability{
	AccessType: &csi.VolumeCapability_Mount{
		Mount: &csi.VolumeCapability_MountVolume{},
	},
	AccessMode: &csi.VolumeCapability_AccessMode{
		Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
	},
}

type nodeServerTestEnv struct {
	ns    csi.NodeServer
	fm    *mount.FakeMounter
	nwMgr *fakeNetworkManager
}

func initTestNodeServer(t *testing.T) *nodeServerTestEnv {
	return initTestNodeServerWithMounter(t, mount.NewFakeMounter([]mount.MountPoint{}))
}

func initTestNodeServerWithCustomClientset(t *testing.T, clientSet *clientset.FakeClientset, wiNodeLabelCheck bool) *nodeServerTestEnv {
	t.Helper()
	mounter := mount.NewFakeMounter([]mount.MountPoint{})
	driver := initTestDriverWithCustomNodeServer(t, mounter, clientSet, wiNodeLabelCheck)
	s, _ := driver.config.StorageServiceManager.SetupService(context.TODO(), nil, "")
	if _, err := s.CreateBucket(context.Background(), &storage.ServiceBucket{Name: testVolumeID}); err != nil {
		t.Fatalf("failed to create the fake bucket: %v", err)
	}

	return &nodeServerTestEnv{
		ns:    newNodeServer(driver, mounter),
		fm:    mounter,
		nwMgr: driver.config.NetworkManager.(*fakeNetworkManager),
	}
}

type fakeForceUnmounter struct {
	*mount.FakeMounter
	unmountWithForceFunc func(target string, umountTimeout time.Duration) error
}

func (f *fakeForceUnmounter) UnmountWithForce(target string, umountTimeout time.Duration) error {
	if f.unmountWithForceFunc != nil {
		return f.unmountWithForceFunc(target, umountTimeout)
	}
	return f.FakeMounter.Unmount(target)
}

func initTestNodeServerWithForceMounter(t *testing.T) (*nodeServerTestEnv, *fakeForceUnmounter) {
	fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})
	mounter := &fakeForceUnmounter{
		FakeMounter: fakeMounter,
	}
	return initTestNodeServerWithMounter(t, mounter), mounter
}

func initTestNodeServerWithMounter(t *testing.T, mounter mount.Interface) *nodeServerTestEnv {
	t.Helper()
	var fakeMounter *mount.FakeMounter
	if fm, ok := mounter.(*mount.FakeMounter); ok {
		fakeMounter = fm
	} else if ffm, ok := mounter.(*fakeForceUnmounter); ok {
		fakeMounter = ffm.FakeMounter
	}

	driver := initTestDriver(t, fakeMounter)
	s, _ := driver.config.StorageServiceManager.SetupService(context.TODO(), nil, "")
	if _, err := s.CreateBucket(context.Background(), &storage.ServiceBucket{Name: testVolumeID}); err != nil {
		t.Fatalf("failed to create the fake bucket: %v", err)
	}

	return &nodeServerTestEnv{
		ns:    newNodeServer(driver, mounter),
		fm:    fakeMounter,
		nwMgr: driver.config.NetworkManager.(*fakeNetworkManager),
	}
}

func setupMountTarget(t *testing.T) (string, func()) {
	t.Helper()
	defaultPerm := os.FileMode(0o750) + os.ModeDir
	// Setup mount target path
	tmpDir := "/tmp/var/lib/kubelet/pods/test-pod-id/volumes/kubernetes.io~csi/"
	if err := os.MkdirAll(tmpDir, defaultPerm); err != nil {
		t.Fatalf("failed to setup tmp dir path: %v", err)
	}
	base, err := os.MkdirTemp(tmpDir, "node-publish-")
	if err != nil {
		t.Fatalf("failed to setup testdir: %v", err)
	}
	testTargetPath := filepath.Join(base, "mount")
	if err = os.MkdirAll(testTargetPath, defaultPerm); err != nil {
		t.Fatalf("failed to setup target path: %v", err)
	}
	return testTargetPath, func() { defer os.RemoveAll(base) }
}

func TestNodePublishVolume(t *testing.T) {
	testTargetPath, cleanup := setupMountTarget(t)
	defer cleanup()

	cases := []struct {
		name          string
		mounts        []mount.MountPoint // already existing mounts
		req           *csi.NodePublishVolumeRequest
		expectedMount *mount.MountPoint
		expectErr     error
	}{
		{
			name:      "empty request",
			req:       &csi.NodePublishVolumeRequest{},
			expectErr: status.Error(codes.InvalidArgument, "NodePublishVolume target path must be provided"),
		},
		{
			name: "valid request not already mounted",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
			},
			expectedMount: &mount.MountPoint{Device: testVolumeID, Path: testTargetPath, Type: "fuse", Opts: []string{}},
		},
		{
			name:   "valid request already mounted",
			mounts: []mount.MountPoint{{Device: "/test-device", Path: testTargetPath}},
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
			},
			expectedMount: &mount.MountPoint{Device: "/test-device", Path: testTargetPath},
		},
		{
			name: "valid request with user mount options",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: testTargetPath,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{
							MountFlags: []string{"foo", "bar"},
						},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
			},
			expectedMount: &mount.MountPoint{Device: testVolumeID, Path: testTargetPath, Type: "fuse", Opts: []string{"foo", "bar"}},
		},
		{
			name: "valid request read only",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
				Readonly:         true,
			},
			expectedMount: &mount.MountPoint{Device: testVolumeID, Path: testTargetPath, Type: "fuse", Opts: []string{"ro"}},
		},
		{
			name: "empty target path",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				VolumeCapability: testVolumeCapability,
			},
			expectErr: status.Error(codes.InvalidArgument, "NodePublishVolume target path must be provided"),
		},
		{
			name: "invalid volume capability",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: testTargetPath,
			},
			expectErr: status.Error(codes.InvalidArgument, "volume capability must be provided"),
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			testEnv := initTestNodeServer(t)
			if test.mounts != nil {
				testEnv.fm.MountPoints = test.mounts
			}
			_, err := testEnv.ns.NodePublishVolume(context.TODO(), test.req)
			if test.expectErr == nil && err != nil {
				t.Errorf("got error %q, expected error nil", err)
			}
			if test.expectErr != nil && !errors.Is(err, test.expectErr) {
				t.Errorf("got error %q, expected error %q", err, test.expectErr)
			}
			validateMountPoint(t, testEnv.fm, test.expectedMount, nil)
		})
	}
}

func TestNodePublishVolumeWIDisabledOnNode(t *testing.T) {
	t.Parallel()
	testTargetPath, cleanup := setupMountTarget(t)
	defer cleanup()

	req := &csi.NodePublishVolumeRequest{
		VolumeId:         testVolumeID,
		TargetPath:       testTargetPath,
		VolumeCapability: testVolumeCapability,
	}

	cases := []struct {
		name                          string
		hostNetworkEnabledOnPod       bool
		workloadIdentityEnabledOnNode bool
		expectErr                     error
	}{
		{
			name:                          "workload identity is enabled on node + pod using hostnetwork",
			hostNetworkEnabledOnPod:       true,
			workloadIdentityEnabledOnNode: true,
		},
		{
			name:                          "workload identity is not enabled on node + pod is not using hostnetwork, expecting error",
			hostNetworkEnabledOnPod:       false,
			workloadIdentityEnabledOnNode: false,
			expectErr:                     status.Errorf(codes.FailedPrecondition, "Workload Identity Federation is not enabled on node. Please make sure this is enabled on both cluster and node pool level (https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity)"),
		},
		{
			name:                          "testcase3",
			hostNetworkEnabledOnPod:       false,
			workloadIdentityEnabledOnNode: true,
		},
		{
			name:                          "testcase4",
			hostNetworkEnabledOnPod:       true,
			workloadIdentityEnabledOnNode: false,
			// TODO: confirm if this case needs to throw an error (if hostnetwork requires node to have GKE Metadata server enabled) once hostnetwork feature is available for testing
		},
	}
	for _, test := range cases {
		fakeClientSet := &clientset.FakeClientset{}
		fakeClientSet.CreateNode( /* workloadIdentityEnabled */ clientset.FakeNodeConfig{IsWorkloadIdentityEnabled: test.workloadIdentityEnabledOnNode})
		fakeClientSet.CreatePod(clientset.FakePodConfig{HostNetworkEnabled: test.hostNetworkEnabledOnPod})
		testEnv := initTestNodeServerWithCustomClientset(t, fakeClientSet, true)

		_, err := testEnv.ns.NodePublishVolume(context.TODO(), req)
		if test.expectErr == nil && err != nil {
			t.Errorf("test %q failed:\ngot error %q,\nexpected error nil", test.name, err)
		}
		if test.expectErr != nil && !errors.Is(err, test.expectErr) {
			t.Errorf("test %q failed:\ngot error %q,\nexpected error %q", test.name, err, test.expectErr)
		}
	}

}

func TestNodePublishVolumeMultiNIC(t *testing.T) {
	testTargetPath, cleanup := setupMountTarget(t)
	defer cleanup()

	for _, tc := range []struct {
		name              string
		poisonedIP        string
		rules             []Rule
		routes            []Route
		rtTables          string
		req               *csi.NodePublishVolumeRequest
		expectedNewRules  []Rule
		expectedNewRoutes []Route
		expectedOpts      []string
	}{
		{
			name: "use nic 1",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext: map[string]string{
					VolumeContextKeyMultiNICIndex: "1",
				},
			},
			expectedNewRules:  []Rule{{Source: "10.144.0.8/32", Table: 50}},
			expectedNewRoutes: []Route{{Device: "eth1", Gateway: "10.144.0.1", Table: 50}},
			expectedOpts:      []string{"gcs-fuse-numa-node=1", "experimental-local-socket-address=10.144.0.8"},
		},
		{
			name: "existing network",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext: map[string]string{
					VolumeContextKeyMultiNICIndex: "1",
				},
			},
			rtTables:     "45 gcsfusecsi_eth1",
			rules:        []Rule{{Source: "10.144.0.8/32", Table: 45}},
			routes:       []Route{{Device: "eth1", Gateway: "10.144.0.1", Table: 45}},
			expectedOpts: []string{"gcs-fuse-numa-node=1", "experimental-local-socket-address=10.144.0.8"},
		},
		{
			name: "partial network",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: testTargetPath,
				VolumeContext: map[string]string{
					VolumeContextKeyMultiNICIndex: "1",
				},
			},
			rules:             []Rule{{Source: "10.144.0.8/32", Table: 50}},
			expectedNewRoutes: []Route{{Device: "eth1", Gateway: "10.144.0.1", Table: 50}},
			expectedOpts:      []string{"gcs-fuse-numa-node=1", "experimental-local-socket-address=10.144.0.8"},
		},
		{
			name: "invalid node",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext: map[string]string{
					VolumeContextKeyMultiNICIndex: "3",
				},
			},
			expectedOpts: []string{},
		},
		{
			name:       "failed route",
			poisonedIP: "10.128.0.6",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext: map[string]string{
					VolumeContextKeyMultiNICIndex: "0",
				},
			},
			expectedOpts: []string{},
		},
		{
			name: "source address override",
			req: &csi.NodePublishVolumeRequest{
				VolumeContext: map[string]string{
					VolumeContextKeyMultiNICIndex: "1",
					VolumeContextKeyMountOptions:  "experimental-local-socket-address=151.101.129.164",
				},
			},
			expectedNewRules:  []Rule{{Source: "10.144.0.8/32", Table: 50}},
			expectedNewRoutes: []Route{{Device: "eth1", Gateway: "10.144.0.1", Table: 50}},
			expectedOpts:      []string{"gcs-fuse-numa-node=1", "experimental-local-socket-address=151.101.129.164"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fakeClientSet := &clientset.FakeClientset{}
			fakeClientSet.CreateNode(clientset.FakeNodeConfig{})
			fakeClientSet.CreatePod(clientset.FakePodConfig{})
			testEnv := initTestNodeServerWithCustomClientset(t, fakeClientSet, false /*wiNodeLabelCheck*/)
			testEnv.nwMgr.poisonedIP = tc.poisonedIP
			testEnv.nwMgr.devices = []LinkDevice{
				{Name: "eth0", Driver: "gve", NumaNode: 0},
				{Name: "eth1", Driver: "gve", NumaNode: 1},
			}
			testEnv.nwMgr.rules = append([]Rule{}, tc.rules...)
			testEnv.nwMgr.routes = append([]Route{
				{Device: "eth0", Gateway: "10.128.0.1", Source: "10.128.0.6", Table: 254},
				{Device: "eth1", Gateway: "10.144.0.1", Source: "10.144.0.8", Table: 254},
			}, tc.routes...)
			testEnv.nwMgr.rtTables = tc.rtTables
			expectedRules := append([]Rule{}, testEnv.nwMgr.rules...)
			expectedRules = append(expectedRules, tc.expectedNewRules...)
			expectedRoutes := append([]Route{}, testEnv.nwMgr.routes...)
			expectedRoutes = append(expectedRoutes, tc.expectedNewRoutes...)

			tc.req.VolumeId = testVolumeID
			tc.req.TargetPath = testTargetPath
			tc.req.VolumeCapability = &csi.VolumeCapability{
				AccessType: &csi.VolumeCapability_Mount{
					Mount: &csi.VolumeCapability_MountVolume{},
				},
				AccessMode: &csi.VolumeCapability_AccessMode{
					Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
				},
			}
			_, err := testEnv.ns.NodePublishVolume(context.TODO(), tc.req)
			if err != nil {
				t.Errorf("Expected no error but got %v", err)
			}
			if !reflect.DeepEqual(testEnv.nwMgr.routes, expectedRoutes) {
				t.Errorf("Bad routes, expected %+v, got %+v", expectedRoutes, testEnv.nwMgr.routes)
			}
			if !reflect.DeepEqual(testEnv.nwMgr.rules, expectedRules) {
				t.Errorf("Bad rules, expected %+v, got %+v", expectedRules, testEnv.nwMgr.rules)
			}
			validateMountPoint(t, testEnv.fm, &mount.MountPoint{
				Device: testVolumeID,
				Path:   testTargetPath,
				Type:   "fuse",
				Opts:   tc.expectedOpts,
			}, nil)
		})
	}
}
func TestNodePublishVolumeEnableAutoGoMemLimit(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                     string
		enableAutoGoMemLimit     bool
		autoGoMemLimitRatio      float64
		assumeGoodSidecarVersion bool
		userMountOptions         string
		expectedOptions          []string
	}{
		{
			name:                     "feature flag enabled, sidecar version supported, no user overrides, expect all driver defaults",
			enableAutoGoMemLimit:     true,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			expectedOptions:          []string{"enable-auto-gomemlimit=true", "auto-gomemlimit-ratio=0.95"},
		},
		{
			name:                     "feature flag disabled, sidecar version supported, no user overrides, expect no driver defaults injected",
			enableAutoGoMemLimit:     false,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			expectedOptions:          []string{},
		},
		{
			name:                     "feature flag enabled, sidecar version not supported, no user overrides, expect no driver defaults injected",
			enableAutoGoMemLimit:     true,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: false,
			expectedOptions:          []string{},
		},
		{
			name:                     "feature flag enabled, sidecar version supported, user overrides enable flag, expect user enable flag and driver default ratio",
			enableAutoGoMemLimit:     true,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "enable-auto-gomemlimit=false",
			expectedOptions:          []string{"enable-auto-gomemlimit=false", "auto-gomemlimit-ratio=0.95"},
		},
		{
			name:                     "feature flag enabled, sidecar version supported, user overrides ratio flag, expect driver default enable flag and user ratio",
			enableAutoGoMemLimit:     true,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "auto-gomemlimit-ratio=0.8",
			expectedOptions:          []string{"auto-gomemlimit-ratio=0.8", "enable-auto-gomemlimit=true"},
		},
		{
			name:                     "feature flag enabled, sidecar version supported, user overrides both flags, expect no driver defaults injected",
			enableAutoGoMemLimit:     true,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "enable-auto-gomemlimit=false,auto-gomemlimit-ratio=0.8",
			expectedOptions:          []string{"enable-auto-gomemlimit=false", "auto-gomemlimit-ratio=0.8"},
		},
		{
			// In this case, the sidecar will pass the flag to the gcsfuse binary, which will crash because it doesn't recognize it.
			// This is the correct behavior and how it works with all other flags today.
			name:                     "feature flag enabled, sidecar version not supported, user overrides enable flag, expect user enable flag and no driver defaults",
			enableAutoGoMemLimit:     true,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: false,
			userMountOptions:         "enable-auto-gomemlimit=false",
			expectedOptions:          []string{"enable-auto-gomemlimit=false"},
		},
		{
			// In this case, the sidecar will pass the flag to the gcsfuse binary, which will crash because it doesn't recognize it.
			// This is the correct behavior and how it works with all other flags today.
			name:                     "feature flag enabled, sidecar version not supported, user overrides ratio flag, expect user ratio flag and no driver defaults",
			enableAutoGoMemLimit:     true,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: false,
			userMountOptions:         "auto-gomemlimit-ratio=0.8",
			expectedOptions:          []string{"auto-gomemlimit-ratio=0.8"},
		},
		{
			name:                     "feature flag disabled, sidecar version supported, user overrides enable flag, expect user enable flag and driver default ratio",
			enableAutoGoMemLimit:     false,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "enable-auto-gomemlimit=true",
			expectedOptions:          []string{"enable-auto-gomemlimit=true", "auto-gomemlimit-ratio=0.95"},
		},
		{
			name:                     "feature flag disabled, sidecar version supported, user overrides ratio flag, expect user ratio flag and no driver enable flag",
			enableAutoGoMemLimit:     false,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "auto-gomemlimit-ratio=0.8",
			expectedOptions:          []string{"auto-gomemlimit-ratio=0.8"},
		},
		{
			name:                     "feature flag disabled, sidecar version supported, user overrides both flags, expect user flags and no driver defaults",
			enableAutoGoMemLimit:     false,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "enable-auto-gomemlimit=true,auto-gomemlimit-ratio=0.8",
			expectedOptions:          []string{"enable-auto-gomemlimit=true", "auto-gomemlimit-ratio=0.8"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			testTargetPath, cleanup := setupMountTarget(t)
			defer cleanup()

			volumeContext := map[string]string{
				VolumeContextKeyPodName:      "test-pod",
				VolumeContextKeyPodNamespace: "test-ns",
			}
			if tc.userMountOptions != "" {
				volumeContext[VolumeContextKeyMountOptions] = tc.userMountOptions
			}

			req := &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    volumeContext,
			}
			fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})

			driver := initTestDriver(t, fakeMounter)
			s, _ := driver.config.StorageServiceManager.SetupService(context.TODO(), nil, "")
			if _, err := s.CreateBucket(context.Background(), &storage.ServiceBucket{Name: testVolumeID}); err != nil {
				t.Fatalf("failed to create the fake bucket: %v", err)
			}

			driver.config.FeatureOptions.GoMemLimitOptions = &GoMemLimitOptions{
				EnableAutoGoMemLimit: tc.enableAutoGoMemLimit,
				AutoGoMemLimitRatio:  tc.autoGoMemLimitRatio,
			}
			driver.config.AssumeGoodSidecarVersion = tc.assumeGoodSidecarVersion
			ns := newNodeServer(driver, fakeMounter)

			_, err := ns.NodePublishVolume(context.Background(), req)

			if err != nil {
				t.Fatalf("failed to publish volume: %v", err)
			}

			// 1. Use the existing helper to ensure all expected options are present
			validateMountPoint(t, fakeMounter, &mount.MountPoint{
				Device: testVolumeID,
				Path:   testTargetPath,
				Type:   "fuse",
				Opts:   tc.expectedOptions,
			}, nil)

			// 2. Exact match check: ensure no extra options were injected
			if len(fakeMounter.MountPoints) == 1 {
				actualOpts := fakeMounter.MountPoints[0].Opts
				actualSet := make(map[string]bool)
				for _, opt := range actualOpts {
					actualSet[opt] = true
				}

				var missingOpts []string
				for _, expectedOpt := range tc.expectedOptions {
					if !actualSet[expectedOpt] {
						missingOpts = append(missingOpts, expectedOpt)
					}
				}

				if len(missingOpts) > 0 {
					t.Errorf("Expected options %v to be present, but options %v are missing from actual options %v",
						tc.expectedOptions, missingOpts, actualOpts)
				}
			}
		})
	}
}

func TestNodeUnpublishVolume(t *testing.T) {
	t.Parallel()
	testTargetPath, cleanup := setupMountTarget(t)
	defer cleanup()

	cases := []struct {
		name          string
		mounts        []mount.MountPoint // already existing mounts
		req           *csi.NodeUnpublishVolumeRequest
		actions       []mount.FakeAction
		unmountFunc   func(path string) error
		expectedMount *mount.MountPoint
		ctx           context.Context
		expectErr     error
	}{
		{
			name:   "successful unmount",
			mounts: []mount.MountPoint{{Device: testVolumeID, Path: testTargetPath}},
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: testTargetPath,
			},
		},
		{
			name: "empty target path",
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId: testVolumeID,
			},
			expectErr: status.Error(codes.InvalidArgument, "NodeUnpublishVolume target path must be provided"),
		},
		{
			name: "dir doesn't exist",
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: "/node-unpublish-dir-not-exists",
			},
		},
		{
			name: "dir not mounted",
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: testTargetPath,
			},
		},
		{
			name:   "retry unmount succeeds eventually",
			mounts: []mount.MountPoint{{Device: testVolumeID, Path: testTargetPath}},
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: testTargetPath,
			},
			unmountFunc: func() func(path string) error {
				calls := 0
				return func(path string) error {
					calls++
					if calls < 3 {
						return fmt.Errorf("umount: %s: target is busy", path)
					}
					return nil
				}
			}(),
		},
		{
			name:   "retry unmount fails after max retries",
			mounts: []mount.MountPoint{{Device: testVolumeID, Path: testTargetPath}},
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: testTargetPath,
			},
			unmountFunc: func(path string) error {
				return fmt.Errorf("umount: %s: target is busy", path)
			},
			expectedMount: &mount.MountPoint{Device: testVolumeID, Path: testTargetPath},
			ctx: func() context.Context {
				ctx, _ := context.WithTimeout(context.Background(), 500*time.Millisecond)
				return ctx
			}(),
			expectErr: status.Errorf(codes.Internal, "failed to unmount target path %q: umount: %s: target is busy", testTargetPath, testTargetPath),
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			testEnv := initTestNodeServer(t)
			if test.mounts != nil {
				testEnv.fm.MountPoints = test.mounts
			}
			if test.unmountFunc != nil {
				testEnv.fm.UnmountFunc = test.unmountFunc
			}

			ctx := context.TODO()
			if test.ctx != nil {
				ctx = test.ctx
			}

			_, err := testEnv.ns.NodeUnpublishVolume(ctx, test.req)
			if test.expectErr == nil && err != nil {
				t.Errorf("got error %q, expected error nil", err)
			}
			if test.expectErr != nil && !errors.Is(err, test.expectErr) {
				t.Errorf("got error %q, expected error %q", err, test.expectErr)
			}

			validateMountPoint(t, testEnv.fm, test.expectedMount, nil)
		})
	}
}

func TestNodeUnpublishVolumeForceUnmount(t *testing.T) {
	t.Parallel()
	testTargetPath, cleanup := setupMountTarget(t)
	defer cleanup()

	cases := []struct {
		name                 string
		mounts               []mount.MountPoint
		req                  *csi.NodeUnpublishVolumeRequest
		unmountWithForceFunc func(target string, umountTimeout time.Duration) error
		expectedMount        *mount.MountPoint
		ctx                  context.Context
		expectErr            error
	}{
		{
			name:   "retry force unmount succeeds eventually",
			mounts: []mount.MountPoint{{Device: testVolumeID, Path: testTargetPath}},
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: testTargetPath,
			},
			unmountWithForceFunc: func() func(target string, umountTimeout time.Duration) error {
				calls := 0
				return func(target string, umountTimeout time.Duration) error {
					calls++
					if calls < 3 {
						return fmt.Errorf("umount: %s: target is busy", target)
					}
					return nil
				}
			}(),
		},
		{
			name:   "retry force unmount fails after max retries",
			mounts: []mount.MountPoint{{Device: testVolumeID, Path: testTargetPath}},
			req: &csi.NodeUnpublishVolumeRequest{
				VolumeId:   testVolumeID,
				TargetPath: testTargetPath,
			},
			unmountWithForceFunc: func(target string, umountTimeout time.Duration) error {
				return fmt.Errorf("umount: %s: target is busy", target)
			},
			expectedMount: &mount.MountPoint{Device: testVolumeID, Path: testTargetPath},
			ctx: func() context.Context {
				ctx, _ := context.WithTimeout(context.Background(), 500*time.Millisecond)
				return ctx
			}(),
			expectErr: status.Errorf(codes.Internal, "failed to force unmount target path %q: umount: %s: target is busy", testTargetPath, testTargetPath),
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			testEnv, forceMounter := initTestNodeServerWithForceMounter(t)
			if test.mounts != nil {
				testEnv.fm.MountPoints = test.mounts
			}
			if test.unmountWithForceFunc != nil {
				forceMounter.unmountWithForceFunc = test.unmountWithForceFunc
			}

			ctx := context.TODO()
			if test.ctx != nil {
				ctx = test.ctx
			}

			_, err := testEnv.ns.NodeUnpublishVolume(ctx, test.req)
			if test.expectErr == nil && err != nil {
				t.Errorf("got error %q, expected error nil", err)
			}
			if test.expectErr != nil && !errors.Is(err, test.expectErr) {
				t.Errorf("got error %q, expected error %q", err, test.expectErr)
			}

			validateMountPoint(t, testEnv.fm, test.expectedMount, nil)
		})
	}
}

func validateMountPoint(t *testing.T, fm *mount.FakeMounter, e *mount.MountPoint, unexpectedOpts []string) {
	t.Helper()
	if e == nil {
		if len(fm.MountPoints) != 0 {
			t.Errorf("got mounts %+v, expected none", fm.MountPoints)
		}

		return
	}

	if mLen := len(fm.MountPoints); mLen != 1 {
		t.Errorf("got %v mounts(%+v), expected %v", mLen, fm.MountPoints, 1)

		return
	}

	a := &fm.MountPoints[0]
	if a.Device != e.Device {
		t.Errorf("got device %q, expected %q", a.Device, e.Device)
	}
	if a.Path != e.Path {
		t.Errorf("got path %q, expected %q", a.Path, e.Path)
	}
	if a.Type != e.Type {
		t.Errorf("got type %q, expected %q", a.Type, e.Type)
	}

	// Validate expected options are present in actual options.
	actualOpts := make(map[string]bool)
	for _, opt := range a.Opts {
		actualOpts[opt] = true
	}
	for _, expectedOpt := range e.Opts {
		if !actualOpts[expectedOpt] {
			t.Errorf("expected option %q not found in actual options %v", expectedOpt, a.Opts)
		}
	}

	// Validate unexpected options are not present in actual options.
	for _, unexpectedOpt := range unexpectedOpts {
		if actualOpts[unexpectedOpt] {
			t.Errorf("unexpected option %q found in actual options %v", unexpectedOpt, a.Opts)
		}
	}
}

func TestConcurrentMapWrites(t *testing.T) {
	t.Parallel()
	// Create a shared map for the test
	sharedVSS := util.NewVolumeStateStore()
	// Number of concurrent writes we want to simulate
	numWrites := 2000

	// Use a WaitGroup to wait for all goroutines to finish
	var wg sync.WaitGroup

	// Run concurrent tests manually using goroutines
	for i := range numWrites {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Simulate concurrent writes to the shared map
			sharedVSS.Store(string(rune(i)), &util.VolumeState{})
		}()
	}

	// Wait for all goroutines to finish
	wg.Wait()

	// validate correct number of writes occurred
	if int(sharedVSS.Size()) != numWrites {
		t.Errorf("expected %d entries in the map, got %d", numWrites, sharedVSS.Size())
	}
}

func TestNodePublishVolumeWILabelCheck(t *testing.T) {
	t.Parallel()

	testTargetPath, cleanup := setupMountTarget(t)
	defer cleanup()

	req := &csi.NodePublishVolumeRequest{
		VolumeId:         testVolumeID,
		TargetPath:       testTargetPath,
		VolumeCapability: testVolumeCapability,
	}

	cases := []struct {
		name                          string
		wiNodeLabelCheck              bool
		workloadIdentityEnabledOnNode bool
		expectErr                     error
	}{
		{
			name:                          "WI node label check is disabled, WI is disabled on node, should succeed",
			wiNodeLabelCheck:              false,
			workloadIdentityEnabledOnNode: false,
		},
		{
			name:                          "WI node label check is enabled, WI is disabled on node, should fail",
			wiNodeLabelCheck:              true,
			workloadIdentityEnabledOnNode: false,
			expectErr:                     status.Errorf(codes.FailedPrecondition, "Workload Identity Federation is not enabled on node. Please make sure this is enabled on both cluster and node pool level (https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity)"),
		},
		{
			name:                          "WI node label check is enabled, WI is enabled on node, should succeed",
			wiNodeLabelCheck:              true,
			workloadIdentityEnabledOnNode: true,
		},
	}
	for _, test := range cases {
		fakeClientSet := &clientset.FakeClientset{}
		fakeClientSet.CreateNode(clientset.FakeNodeConfig{IsWorkloadIdentityEnabled: test.workloadIdentityEnabledOnNode})
		fakeClientSet.CreatePod(clientset.FakePodConfig{HostNetworkEnabled: false})
		testEnv := initTestNodeServerWithCustomClientset(t, fakeClientSet, test.wiNodeLabelCheck)

		_, err := testEnv.ns.NodePublishVolume(context.TODO(), req)
		if test.expectErr == nil && err != nil {
			t.Errorf("test %q failed:got error %q, expected error nil", test.name, err)
		}
		if test.expectErr != nil && !errors.Is(err, test.expectErr) {
			t.Errorf("test %q failed:got error %q, expected error %q", test.name, err, test.expectErr)
		}
	}
}

func TestNodePublishVolumeEnableGCSFuseKernelParams(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                       string
		enableKernelParamsFileFlag bool
		assumeGoodSidecarVersion   bool
		expectedOptions            []string
		unexpectedOptions          []string
	}{
		{
			name:                       "feature enabled, sidecar supported",
			enableKernelParamsFileFlag: true,
			assumeGoodSidecarVersion:   true,
			expectedOptions:            []string{"enable-gcsfuse-kernel-params=true"},
		},
		{
			name:                       "feature enabled, sidecar not supported",
			enableKernelParamsFileFlag: true,
			assumeGoodSidecarVersion:   false,
			unexpectedOptions:          []string{"enable-gcsfuse-kernel-params=true"},
		},
		{
			name:                       "feature disabled, sidecar supported",
			enableKernelParamsFileFlag: false,
			assumeGoodSidecarVersion:   true,
			unexpectedOptions:          []string{"enable-gcsfuse-kernel-params=true"},
		},
		{
			name:                       "feature disabled, sidecar not supported",
			enableKernelParamsFileFlag: false,
			assumeGoodSidecarVersion:   false,
			unexpectedOptions:          []string{"enable-gcsfuse-kernel-params=true"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			testTargetPath, cleanup := setupMountTarget(t)
			defer cleanup()

			req := &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
			}
			fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})

			driver := initTestDriver(t, fakeMounter)
			s, _ := driver.config.StorageServiceManager.SetupService(context.TODO(), nil, "")
			if _, err := s.CreateBucket(context.Background(), &storage.ServiceBucket{Name: testVolumeID}); err != nil {
				t.Fatalf("failed to create the fake bucket: %v", err)
			}
			driver.config.FeatureOptions.EnableGCSFuseKernelParams = tc.enableKernelParamsFileFlag
			driver.config.AssumeGoodSidecarVersion = tc.assumeGoodSidecarVersion
			ns := newNodeServer(driver, fakeMounter)

			_, err := ns.NodePublishVolume(context.TODO(), req)

			if err != nil {
				t.Fatalf("failed to publish volume: %v", err)
			}
			validateMountPoint(t, fakeMounter, &mount.MountPoint{
				Device: testVolumeID,
				Path:   testTargetPath,
				Type:   "fuse",
				Opts:   tc.expectedOptions,
			},
				tc.unexpectedOptions)
		})
	}
}

func TestNodePublishVolumeRespectEnableSidecarBucketAccessCheck(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                           string
		enableSidecarBucketAccessCheck bool
		userMountOptions               string
		assumeGoodSidecarVersion       bool
		expectedOptions                []string
		unexpectedOptions              []string
	}{
		{
			name:                           "sidecar check enabled globally, user does not specify option, sidecar check should be enabled",
			enableSidecarBucketAccessCheck: true,
			userMountOptions:               "",
			assumeGoodSidecarVersion:       true,
			expectedOptions:                []string{"enable-sidecar-bucket-access-check=true"},
		},
		{
			name:                           "sidecar check enabled globally, user specifies false, sidecar check should be disabled",
			enableSidecarBucketAccessCheck: true,
			userMountOptions:               "enable-sidecar-bucket-access-check=false",
			assumeGoodSidecarVersion:       true,
			expectedOptions:                []string{"enable-sidecar-bucket-access-check=false"},
			unexpectedOptions:              []string{"enable-sidecar-bucket-access-check=true"},
		},
		{
			name:                           "sidecar check enabled globally, user specifies true, sidecar check should be enabled",
			enableSidecarBucketAccessCheck: true,
			userMountOptions:               "enable-sidecar-bucket-access-check=true",
			assumeGoodSidecarVersion:       true,
			expectedOptions:                []string{"enable-sidecar-bucket-access-check=true"},
		},
		{
			name:                           "sidecar check disabled globally, user does not specify option, sidecar check should be disabled (absent)",
			enableSidecarBucketAccessCheck: false,
			userMountOptions:               "",
			assumeGoodSidecarVersion:       true,
			unexpectedOptions:              []string{"enable-sidecar-bucket-access-check=true", "enable-sidecar-bucket-access-check=false"},
		},
		{
			name:                           "sidecar check disabled globally, user specifies true, sidecar check should be enabled",
			enableSidecarBucketAccessCheck: false,
			userMountOptions:               "enable-sidecar-bucket-access-check=true",
			assumeGoodSidecarVersion:       true,
			expectedOptions:                []string{"enable-sidecar-bucket-access-check=true"},
		},
		{
			name:                           "sidecar check disabled globally, user specifies false, sidecar check should be disabled",
			enableSidecarBucketAccessCheck: false,
			userMountOptions:               "enable-sidecar-bucket-access-check=false",
			assumeGoodSidecarVersion:       true,
			expectedOptions:                []string{"enable-sidecar-bucket-access-check=false"},
			unexpectedOptions:              []string{"enable-sidecar-bucket-access-check=true"},
		},
		{
			name:                           "sidecar check enabled globally, unsupported sidecar version, user does not specify, sidecar check should be absent",
			enableSidecarBucketAccessCheck: true,
			userMountOptions:               "",
			assumeGoodSidecarVersion:       false,
			unexpectedOptions:              []string{"enable-sidecar-bucket-access-check=true", "enable-sidecar-bucket-access-check=false"},
		},
		{
			name:                           "sidecar check enabled globally, unsupported sidecar version, user specifies true, sidecar check should be enabled",
			enableSidecarBucketAccessCheck: true,
			userMountOptions:               "enable-sidecar-bucket-access-check=true",
			assumeGoodSidecarVersion:       false,
			expectedOptions:                []string{"enable-sidecar-bucket-access-check=true"},
		},
		{
			name:                           "sidecar check enabled globally, unsupported sidecar version, user specifies false, sidecar check should be disabled",
			enableSidecarBucketAccessCheck: true,
			userMountOptions:               "enable-sidecar-bucket-access-check=false",
			assumeGoodSidecarVersion:       false,
			expectedOptions:                []string{"enable-sidecar-bucket-access-check=false"},
			unexpectedOptions:              []string{"enable-sidecar-bucket-access-check=true"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			testTargetPath, cleanup := setupMountTarget(t)
			defer cleanup()

			volumeContext := map[string]string{
				VolumeContextKeyPodName:            "test-pod",
				VolumeContextKeyPodNamespace:       "test-ns",
				VolumeContextKeyServiceAccountName: "test-sa",
			}
			if tc.userMountOptions != "" {
				volumeContext[VolumeContextKeyMountOptions] = tc.userMountOptions
			}

			req := &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    volumeContext,
			}
			fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})

			driver := initTestDriver(t, fakeMounter)
			s, _ := driver.config.StorageServiceManager.SetupService(context.TODO(), nil, "")
			if _, err := s.CreateBucket(context.Background(), &storage.ServiceBucket{Name: testVolumeID}); err != nil {
				t.Fatalf("failed to create the fake bucket: %v", err)
			}
			driver.config.EnableSidecarBucketAccessCheck = tc.enableSidecarBucketAccessCheck
			driver.config.AssumeGoodSidecarVersion = tc.assumeGoodSidecarVersion
			ns := newNodeServer(driver, fakeMounter)

			_, err := ns.NodePublishVolume(context.TODO(), req)
			if err != nil {
				t.Fatalf("failed to publish volume: %v", err)
			}
			validateMountPoint(t, fakeMounter, &mount.MountPoint{
				Device: testVolumeID,
				Path:   testTargetPath,
				Type:   "fuse",
				Opts:   tc.expectedOptions,
			},
				tc.unexpectedOptions)
		})
	}
}

type volumeTestCase struct {
	name                         string
	totalEphemeralVolumeCount    int
	totalPersistentVolumeCount   int
	gcsFuseEphemeralVolumeCount  int
	gcsFusePersistentVolumeCount int
	expectCollectorRegistered    bool
}

const csiDriverName string = "gcs-fuse-csi.storage.gke.io"
const otherDriverName string = "other.csi.driver"

func createVolumesTestCase(fakeClientSet *clientset.FakeClientset, tc volumeTestCase) []corev1.Volume {
	volumes := []corev1.Volume{}

	// Add GCS Fuse ephemeral volumes.
	for i := 0; i < tc.gcsFuseEphemeralVolumeCount; i++ {
		volumes = append(volumes, corev1.Volume{
			Name: "gcs-fuse-csi-ephemeral-volume-" + strconv.Itoa(i),
			VolumeSource: corev1.VolumeSource{
				CSI: &corev1.CSIVolumeSource{
					Driver: csiDriverName,
				},
			},
		})
	}

	// Add non GCS Fuse ephemeral volumes.
	for i := 0; i < tc.totalEphemeralVolumeCount-tc.gcsFuseEphemeralVolumeCount; i++ {
		volumes = append(volumes, corev1.Volume{
			Name: "other-csi-ephemeral-volume-" + strconv.Itoa(i),
			VolumeSource: corev1.VolumeSource{
				CSI: &corev1.CSIVolumeSource{
					Driver: otherDriverName,
				},
			},
		})
	}

	// Add GCS Fuse persistent volumes.
	for i := 0; i < tc.gcsFusePersistentVolumeCount; i++ {
		pvcName := "gcs-fuse-csi-pvc-" + strconv.Itoa(i)
		pvName := "gcs-fuse-csi-pv-" + strconv.Itoa(i)
		volumes = append(volumes, corev1.Volume{
			Name: pvcName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvcName,
				},
			},
		})
		fakeClientSet.CreatePV(clientset.FakePVConfig{
			Name:       pvName,
			DriverName: csiDriverName,
		})
		fakeClientSet.CreatePVC(clientset.FakePVCConfig{
			Name:       pvcName,
			VolumeName: pvName,
		})
	}

	// Add non GCS Fuse persistent volumes.
	for i := 0; i < tc.totalPersistentVolumeCount-tc.gcsFusePersistentVolumeCount; i++ {
		pvcName := "other-csi-pvc-" + strconv.Itoa(i)
		pvName := "other-csi-pv-" + strconv.Itoa(i)
		volumes = append(volumes, corev1.Volume{
			Name: pvcName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvcName,
				},
			},
		})
		fakeClientSet.CreatePV(clientset.FakePVConfig{
			Name:       pvName,
			DriverName: otherDriverName,
			SCName:     "test-sc",
		})
		fakeClientSet.CreatePVC(clientset.FakePVCConfig{
			Name:       pvcName,
			VolumeName: pvName,
		})
	}

	return volumes
}

func TestCountGcsFuseVolumes(t *testing.T) {
	testCases := []struct {
		name          string
		tcVolumes     volumeTestCase
		expectedCount int
	}{
		{
			name:          "no volumes",
			tcVolumes:     volumeTestCase{},
			expectedCount: 0,
		},
		{
			name: "one gcsfuse ephemeral volume",
			tcVolumes: volumeTestCase{
				totalEphemeralVolumeCount:   1,
				gcsFuseEphemeralVolumeCount: 1,
			},
			expectedCount: 1,
		},
		{
			name: "one gcsfuse persistent volume",
			tcVolumes: volumeTestCase{
				totalPersistentVolumeCount:   1,
				gcsFusePersistentVolumeCount: 1,
			},
			expectedCount: 1,
		},
		{
			name: "multiple gcsfuse ephemeral volumes",
			tcVolumes: volumeTestCase{
				totalEphemeralVolumeCount:   2,
				gcsFuseEphemeralVolumeCount: 2,
			},
			expectedCount: 2,
		},
		{
			name: "multiple gcsfuse persistent volumes",
			tcVolumes: volumeTestCase{
				totalPersistentVolumeCount:   2,
				gcsFusePersistentVolumeCount: 2,
			},
			expectedCount: 2,
		},
		{
			name: "one ephemeral and one persistent gcsfuse volumes",
			tcVolumes: volumeTestCase{
				totalEphemeralVolumeCount:    1,
				totalPersistentVolumeCount:   1,
				gcsFuseEphemeralVolumeCount:  1,
				gcsFusePersistentVolumeCount: 1,
			},
			expectedCount: 2,
		},
		{
			name: "multiple ephemeral and multiple persistent gcsfuse volumes",
			tcVolumes: volumeTestCase{
				totalEphemeralVolumeCount:    2,
				totalPersistentVolumeCount:   3,
				gcsFuseEphemeralVolumeCount:  2,
				gcsFusePersistentVolumeCount: 3,
			},
			expectedCount: 5,
		},
		{
			name: "mixed csi drivers with some gcsfuse volumes",
			tcVolumes: volumeTestCase{
				totalEphemeralVolumeCount:    5,
				totalPersistentVolumeCount:   5,
				gcsFuseEphemeralVolumeCount:  2,
				gcsFusePersistentVolumeCount: 3,
			},
			expectedCount: 7,
		},
		{
			name: "mixed csi drivers with no gcsfuse volumes",
			tcVolumes: volumeTestCase{
				totalEphemeralVolumeCount:  5,
				totalPersistentVolumeCount: 5,
			},
			expectedCount: 5,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fakeClientSet := clientset.NewFakeClientset()
			testEnv := initTestNodeServerWithCustomClientset(t, fakeClientSet, false)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.driver.config.Name = csiDriverName
			volumes := createVolumesTestCase(fakeClientSet, tc.tcVolumes)
			pod := &corev1.Pod{
				Spec: corev1.PodSpec{
					Volumes: volumes,
				},
			}
			count, _ := ns.countGcsFuseVolumes(pod)
			if count != tc.expectedCount {
				t.Errorf("got %d, want %d", count, tc.expectedCount)
			}
		})
	}
}

func TestNodePublishVolumeAssertMetricsCollectorRegistration(t *testing.T) {
	t.Parallel()
	testTargetPath, cleanup := setupMountTarget(t)
	defer cleanup()

	baseReq := &csi.NodePublishVolumeRequest{
		VolumeId:         testVolumeID,
		TargetPath:       testTargetPath,
		VolumeCapability: testVolumeCapability,
		VolumeContext: map[string]string{
			VolumeContextKeyPodName:      "test-pod",
			VolumeContextKeyPodNamespace: "test-ns",
			"bucketName":                 testVolumeID,
		},
	}

	testCases := []volumeTestCase{
		{
			name:                        "should register collector for 1 gcsfuse ephemeral volume",
			totalEphemeralVolumeCount:   1,
			gcsFuseEphemeralVolumeCount: 1,
			expectCollectorRegistered:   true,
		},
		{
			name:                         "should register collector for 1 gcsfuse persistent volume",
			totalPersistentVolumeCount:   1,
			gcsFusePersistentVolumeCount: 1,
			expectCollectorRegistered:    true,
		},
		{
			name:                         "should register collector for a mix of gcsfuse volumes",
			totalEphemeralVolumeCount:    2,
			totalPersistentVolumeCount:   2,
			gcsFuseEphemeralVolumeCount:  1,
			gcsFusePersistentVolumeCount: 1,
			expectCollectorRegistered:    true,
		},
		{
			name:                        "should register collector for 10 gcsfuse ephemeral volumes",
			totalEphemeralVolumeCount:   10,
			gcsFuseEphemeralVolumeCount: 10,
			expectCollectorRegistered:   true,
		},
		{
			name:                         "should register collector for 10 gcsfuse persistent volumes",
			totalPersistentVolumeCount:   10,
			gcsFusePersistentVolumeCount: 10,
			expectCollectorRegistered:    true,
		},
		{
			name:                         "should register collector for a mix of 10 gcsfuse volumes",
			totalEphemeralVolumeCount:    5,
			totalPersistentVolumeCount:   5,
			gcsFuseEphemeralVolumeCount:  5,
			gcsFusePersistentVolumeCount: 5,
			expectCollectorRegistered:    true,
		},
		{
			name:                        "should not register collector for 11 gcsfuse ephemeral volumes",
			totalEphemeralVolumeCount:   11,
			gcsFuseEphemeralVolumeCount: 11,
			expectCollectorRegistered:   false,
		},
		{
			name:                         "should not register collector for 11 gcsfuse persistent volumes",
			totalPersistentVolumeCount:   11,
			gcsFusePersistentVolumeCount: 11,
			expectCollectorRegistered:    false,
		},
		{
			name:                         "should not register collector for a mix of 11 gcsfuse volumes",
			totalEphemeralVolumeCount:    6,
			totalPersistentVolumeCount:   5,
			gcsFuseEphemeralVolumeCount:  6,
			gcsFusePersistentVolumeCount: 5,
			expectCollectorRegistered:    false,
		},
		{
			name:                         "should register collector with other non gcsfuse volumes",
			totalEphemeralVolumeCount:    5,
			totalPersistentVolumeCount:   5,
			gcsFuseEphemeralVolumeCount:  2,
			gcsFusePersistentVolumeCount: 2,
			expectCollectorRegistered:    true,
		},
		{
			name:                         "should not register collector with other non gcsfuse volumes when gcsfuse volumes exceeds limit",
			totalEphemeralVolumeCount:    15,
			totalPersistentVolumeCount:   15,
			gcsFuseEphemeralVolumeCount:  6,
			gcsFusePersistentVolumeCount: 5,
			expectCollectorRegistered:    false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup mock clientset
			fakeClientSet := clientset.NewFakeClientset()
			volumes := createVolumesTestCase(fakeClientSet, tc)

			fakeClientSet.AddPodVolumes(volumes)
			// Setup node server
			testEnv := initTestNodeServerWithCustomClientset(t, fakeClientSet, false)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.driver.config.Name = csiDriverName

			// Setup metrics manager
			mm := metrics.NewFakeMetricsManager()
			ns.driver.config.MetricsManager = mm

			// Update request
			req := proto.Clone(baseReq).(*csi.NodePublishVolumeRequest)

			// Call NodePublishVolume
			_, err := ns.NodePublishVolume(context.Background(), req)
			if err != nil {
				// The fake clientset does not have the pod annotations,
				// which will cause the sidecar check to fail.
				if !strings.Contains(err.Error(), "failed to find the sidecar container in Pod spec") {
					t.Fatalf("NodePublishVolume() failed: %v", err)
				}
			}

			// Assertions
			collectors := mm.GetCollectors()
			_, collectorRegistered := collectors[testTargetPath]
			if tc.expectCollectorRegistered && !collectorRegistered {
				t.Error("expected metrics collector to be registered, but it was not")
			}
			if !tc.expectCollectorRegistered && collectorRegistered {
				t.Error("expected metrics collector not to be registered, but it was")
			}
		})
	}
}

func TestNodePublishVolumeStorageEndpointInternal(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                     string
		universeDomain           string
		assumeGoodSidecarVersion bool
		expectedOptions          []string
		unexpectedOptions        []string
	}{
		{
			name:                     "sidecar version supported, universe domain set, injects internal storage endpoint override",
			universeDomain:           "my-custom-universe",
			assumeGoodSidecarVersion: true,
			expectedOptions:          []string{"storage-endpoint-internal=storage.my-custom-universe:443"},
		},
		{
			name:                     "sidecar version supported, empty universe domain, injects default internal storage endpoint override",
			universeDomain:           "",
			assumeGoodSidecarVersion: true,
			expectedOptions:          []string{"storage-endpoint-internal=storage.googleapis.com:443"},
		},
		{
			name:                     "sidecar version not supported, universe domain set, should not inject flag",
			universeDomain:           "my-custom-universe.com",
			assumeGoodSidecarVersion: false,
			unexpectedOptions:        []string{"storage-endpoint-internal="},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			testTargetPath, cleanup := setupMountTarget(t)
			defer cleanup()

			req := &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextKeyPodName:      "test-pod",
					VolumeContextKeyPodNamespace: "test-ns",
				},
			}
			fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})

			driver := initTestDriver(t, fakeMounter)
			s, _ := driver.config.StorageServiceManager.SetupService(context.TODO(), nil, "")
			if _, err := s.CreateBucket(context.Background(), &storage.ServiceBucket{Name: testVolumeID}); err != nil {
				t.Fatalf("failed to create the fake bucket: %v", err)
			}

			driver.config.UniverseDomain = tc.universeDomain
			driver.config.AssumeGoodSidecarVersion = tc.assumeGoodSidecarVersion
			ns := newNodeServer(driver, fakeMounter)

			_, err := ns.NodePublishVolume(context.Background(), req)
			if err != nil {
				t.Fatalf("failed to publish volume: %v", err)
			}

			validateMountPoint(t, fakeMounter, &mount.MountPoint{
				Device: testVolumeID,
				Path:   testTargetPath,
				Type:   "fuse",
				Opts:   tc.expectedOptions,
			}, tc.unexpectedOptions)

			// Double check if unexpected options were completely avoided from the list prefix
			if !tc.assumeGoodSidecarVersion && len(fakeMounter.MountPoints) == 1 {
				for _, opt := range fakeMounter.MountPoints[0].Opts {
					if strings.HasPrefix(opt, "storage-endpoint-internal=") {
						t.Errorf("found unexpected storage-endpoint-internal flag option: %s", opt)
					}
				}
			}
		})
	}
}

func TestNodePublishVolumeRateLimiterNotConsumedOnEarlyFailures(t *testing.T) {
	t.Parallel()

	fakeClient := clientset.NewFakeClientset()
	testEnv := initTestNodeServerWithCustomClientset(t, fakeClient, false)
	ns, ok := testEnv.ns.(*nodeServer)
	if !ok {
		t.Fatalf("expected *nodeServer, got %T", testEnv.ns)
	}

	const burst = 5
	// Configure a burst of 5 with effectively zero refill during the test so any token
	// leaked by early failures deterministically causes Round 3 to fail with codes.Aborted.
	ns.limiter = rate.NewLimiter(rate.Every(time.Hour), burst)

	baseDir := t.TempDir()
	targetPaths := make([]string, burst+1)
	for i := range targetPaths {
		p := filepath.Join(baseDir, fmt.Sprintf("var/lib/kubelet/pods/test-pod-id/volumes/kubernetes.io~csi/vol-%d/mount", i))
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatalf("failed to create target path %q: %v", p, err)
		}
		targetPaths[i] = p
	}

	newReq := func(targetPath string) *csi.NodePublishVolumeRequest {
		return &csi.NodePublishVolumeRequest{
			VolumeId:         testVolumeID,
			TargetPath:       targetPath,
			VolumeCapability: testVolumeCapability,
		}
	}

	// Rounds 1 & 2: 2 * burst GetPod NotFound failures must not consume any limiter tokens.
	fakeClient.GetPodErr = apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "lagged-pod")
	for round := range 2 {
		for i := range burst {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			_, err := ns.NodePublishVolume(ctx, newReq(targetPaths[i]))
			cancel()
			if status.Code(err) != codes.NotFound {
				t.Fatalf("round %d vol %d: got err %v (code %v), want NotFound", round, i, err, status.Code(err))
			}
		}
	}

	// Transient non-NotFound GetPodWithFallback errors must return codes.NotFound and consume 0 tokens.
	fakeClient.GetPodErr = errors.New("simulated api server timeout")
	ctxTransient, cancelTransient := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, err := ns.NodePublishVolume(ctxTransient, newReq(targetPaths[0]))
	cancelTransient()
	if status.Code(err) != codes.NotFound {
		t.Fatalf("transient GetPodWithFallback error: got err %v (code %v), want NotFound", err, status.Code(err))
	}

	// Early validation and duplicate target-path lock errors must also consume 0 tokens.
	fakeClient.GetPodErr = nil
	ctxInvalid, cancelInvalid := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, err = ns.NodePublishVolume(ctxInvalid, &csi.NodePublishVolumeRequest{
		VolumeId:   testVolumeID,
		TargetPath: targetPaths[0],
	})
	cancelInvalid()
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("missing volume capability: got err %v, want InvalidArgument", err)
	}

	if !ns.volumeLocks.TryAcquire(targetPaths[0]) {
		t.Fatalf("failed to pre-acquire volume lock for %q", targetPaths[0])
	}
	ctxLocked, cancelLocked := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, err = ns.NodePublishVolume(ctxLocked, newReq(targetPaths[0]))
	cancelLocked()
	ns.volumeLocks.Release(targetPaths[0])
	if status.Code(err) != codes.Aborted || strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("locked targetPath: got err %v, want Aborted volume lock error (not rate limit)", err)
	}

	// Round 3: All burst valid mounts must succeed immediately using the untouched burst tokens.
	for i := range burst {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_, err := ns.NodePublishVolume(ctx, newReq(targetPaths[i]))
		cancel()
		if err != nil {
			t.Fatalf("round 3 vol %d: unexpected error %v", i, err)
		}
	}

	// A (burst+1)th valid mount must still be throttled by the rate limiter.
	ctxExtra, cancelExtra := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, err = ns.NodePublishVolume(ctxExtra, newReq(targetPaths[burst]))
	cancelExtra()
	if status.Code(err) != codes.Aborted || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("extra valid mount: got err %v, want Aborted due to rate limit", err)
	}
}

func TestNodePublishVolumeSymlinkedEmptyDirReturnsPermissionDenied(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	hostVictim := filepath.Join(base, "host-victim")
	if err := os.MkdirAll(hostVictim, 0o750); err != nil {
		t.Fatalf("mkdir hostVictim: %v", err)
	}
	volumesPath := filepath.Join(base, "var/lib/kubelet/pods/test-pod/volumes")
	emptyDirRoot := filepath.Join(volumesPath, "kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
	if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
		t.Fatalf("mkdir emptyDirRoot: %v", err)
	}
	if err := os.Symlink(hostVictim, filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir)); err != nil {
		t.Fatalf("symlink .volumes: %v", err)
	}

	testEnv := initTestNodeServer(t)
	_, err := testEnv.ns.NodePublishVolume(t.Context(), &csi.NodePublishVolumeRequest{
		VolumeId:         testVolumeID,
		TargetPath:       filepath.Join(volumesPath, "kubernetes.io~csi/test-vol/mount"),
		VolumeCapability: testVolumeCapability,
	})
	if got := status.Code(err); got != codes.PermissionDenied {
		t.Errorf("NodePublishVolume() code = %v, want %v (err: %v)", got, codes.PermissionDenied, err)
	}
	if len(testEnv.fm.MountPoints) != 0 {
		t.Errorf("NodePublishVolume() created mounts %+v, want none", testEnv.fm.MountPoints)
	}
	entries, err := os.ReadDir(hostVictim)
	if err != nil {
		t.Fatalf("read hostVictim: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("NodePublishVolume() wrote through the symlink: %v", entries)
	}
}

func TestNodePublishVolumeInvalidBucketName(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		volumeID      string
		volumeContext map[string]string
	}{
		{
			name:     "pv_short_flag",
			volumeID: "-o",
		},
		{
			name:     "pv_long_flag",
			volumeID: "--target=/tmp",
		},
		{
			name:     "pv_long_flag_skip_bucket_access_check",
			volumeID: "--target=/tmp",
			volumeContext: map[string]string{
				VolumeContextKeySkipCSIBucketAccessCheck: util.TrueStr,
			},
		},
		{
			name:     "ephemeral_long_flag_skip_bucket_access_check",
			volumeID: "csi-ephemeral-vol",
			volumeContext: map[string]string{
				VolumeContextKeyEphemeral:                util.TrueStr,
				VolumeContextKeyBucketName:               "--target=/tmp",
				VolumeContextKeySkipCSIBucketAccessCheck: util.TrueStr,
			},
		},
		{
			name:     "ephemeral_short_flag_with_path",
			volumeID: "csi-ephemeral-vol",
			volumeContext: map[string]string{
				VolumeContextKeyEphemeral:                util.TrueStr,
				VolumeContextKeyBucketName:               "-T/tmp/custom",
				VolumeContextKeySkipCSIBucketAccessCheck: util.TrueStr,
			},
		},
		{
			name:     "ephemeral_uppercase",
			volumeID: "csi-ephemeral-vol",
			volumeContext: map[string]string{
				VolumeContextKeyEphemeral:                util.TrueStr,
				VolumeContextKeyBucketName:               "My-Bucket",
				VolumeContextKeySkipCSIBucketAccessCheck: util.TrueStr,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			targetPath := filepath.Join(t.TempDir(), "var/lib/kubelet/pods/test-pod/volumes/kubernetes.io~csi/test-vol/mount")

			testEnv := initTestNodeServer(t)
			_, err := testEnv.ns.NodePublishVolume(t.Context(), &csi.NodePublishVolumeRequest{
				VolumeId:         tc.volumeID,
				TargetPath:       targetPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    tc.volumeContext,
			})
			if err == nil {
				t.Fatalf("NodePublishVolume(%q) = nil, want InvalidArgument error", tc.volumeID)
			}
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Errorf("NodePublishVolume(%q) code = %v, want %v (err: %v)", tc.volumeID, got, codes.InvalidArgument, err)
			}
			if len(testEnv.fm.MountPoints) != 0 {
				t.Errorf("NodePublishVolume(%q) created mounts %+v, want none", tc.volumeID, testEnv.fm.MountPoints)
			}
		})
	}
}

func TestNodePublishInvalidBucketNameWithProfiles(t *testing.T) {
	t.Parallel()

	const badVolumeID = "--target=/tmp"

	// The fake PV has no scan annotations: BuildProfileConfig would fail with a
	// different code if bucket validation did not run first.
	fakeClient := clientset.NewFakeClientset()
	fakeClient.CreatePV(clientset.FakePVConfig{SCName: "profile-sc"})
	fakeClient.CreateSC(clientset.FakeSCConfig{Labels: map[string]string{"gke-gcsfuse/profile": util.TrueStr}, Parameters: map[string]string{}})
	testEnv := initTestNodeServerWithCustomClientset(t, fakeClient, false)
	ns, ok := testEnv.ns.(*nodeServer)
	if !ok {
		t.Fatalf("testEnv.ns type = %T, want *nodeServer", testEnv.ns)
	}
	ns.driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled = true

	_, err := ns.NodePublishVolume(t.Context(), &csi.NodePublishVolumeRequest{
		VolumeId:         badVolumeID,
		TargetPath:       filepath.Join(t.TempDir(), "var/lib/kubelet/pods/test-pod/volumes/kubernetes.io~csi/test-vol/mount"),
		VolumeCapability: testVolumeCapability,
	})
	if got := status.Code(err); got != codes.InvalidArgument {
		t.Errorf("NodePublishVolume(%q) code = %v, want %v (err: %v)", badVolumeID, got, codes.InvalidArgument, err)
	}
	if len(testEnv.fm.MountPoints) != 0 {
		t.Errorf("NodePublishVolume(%q) created mounts %+v, want none", badVolumeID, testEnv.fm.MountPoints)
	}
}
