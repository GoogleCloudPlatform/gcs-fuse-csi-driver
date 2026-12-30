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
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/auth"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/clientset"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/storage"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/metrics"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles"
	putil "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	"golang.org/x/net/context"
	"golang.org/x/oauth2"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	mount "k8s.io/mount-utils"
	"k8s.io/utils/ptr"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/proto/mounter"
)

const (
	testIPv4PodCIDR = "10.88.0.0/24"
	testIPv6PodCIDR = "fd20::/112"
)

var testVolumeCapability = &csi.VolumeCapability{
	AccessType: &csi.VolumeCapability_Mount{
		Mount: &csi.VolumeCapability_MountVolume{},
	},
	AccessMode: &csi.VolumeCapability_AccessMode{
		Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
	},
}

type fakeMounterServer struct {
	mounter.UnimplementedMounterServer
	req       *mounter.MountRequest
	mountFunc func(req *mounter.MountRequest) error
}

func (f *fakeMounterServer) Mount(ctx context.Context, req *mounter.MountRequest) (*mounter.MountResponse, error) {
	f.req = req
	if f.mountFunc != nil {
		if err := f.mountFunc(req); err != nil {
			return nil, err
		}
	}
	return &mounter.MountResponse{}, nil
}

func startFakeMounterServer(t *testing.T, socketFile string) *fakeMounterServer {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(socketFile), 0755); err != nil {
		t.Fatalf("failed to create dir for socket: %v", err)
	}
	_ = os.Remove(socketFile)
	shortSock := filepath.Join(t.TempDir(), "s.sock")
	l, err := net.Listen("unix", shortSock)
	if err != nil {
		t.Fatalf("failed to listen on socket %q: %v", shortSock, err)
	}
	if err := os.Symlink(shortSock, socketFile); err != nil {
		t.Fatalf("failed to symlink %q to %q: %v", shortSock, socketFile, err)
	}
	srv := grpc.NewServer()
	fs := &fakeMounterServer{}
	mounter.RegisterMounterServer(srv, fs)
	go srv.Serve(l)
	t.Cleanup(func() {
		srv.Stop()
	})
	return fs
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

// initTestNodeServerWithProfilesV2 returns a node server with gcsfuse profiles V2 enabled.
// Its StorageClass skips the bucket access check, and its node makes the profile need the bucket location type.
func initTestNodeServerWithProfilesV2(t *testing.T) *nodeServerTestEnv {
	t.Helper()
	fakeClient := clientset.NewFakeClientset()
	fakeClient.CreateNode(clientset.FakeNodeConfig{
		Annotations: map[string]string{clientset.GkeAppliedNodeLabelsAnnotationKey: "cloud.google.com/gke-ephemeral-storage-local-ssd=true"},
		Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("100Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("100Mi"),
			corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
		}},
	})
	fakeClient.CreatePod(clientset.FakePodConfig{Name: "test-pod", Namespace: "test-ns"})
	fakeClient.CreatePV(clientset.FakePVConfig{Name: "node-publish", SCName: "gcsfusecsi-training"})
	fakeClient.CreateSC(clientset.FakeSCConfig{
		Name: "gcsfusecsi-training", Labels: map[string]string{"gke-gcsfuse/profile": util.TrueStr},
		Parameters: map[string]string{VolumeContextKeySkipCSIBucketAccessCheck: util.TrueStr, "fuseFileCacheMediumPriority": "gpu:lssd"},
	})

	testEnv := initTestNodeServerWithCustomClientset(t, fakeClient, false)
	featureOptions := testEnv.ns.(*nodeServer).driver.config.FeatureOptions.FeatureGCSFuseProfiles
	featureOptions.Enabled = true
	featureOptions.EnableProfilesV2 = true

	return testEnv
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
	fakeClient := clientset.NewFakeClientset()
	fakeClient.CreatePV(clientset.FakePVConfig{
		Name:         "test-pv",
		VolumeHandle: testVolumeID,
		ClaimRef: &corev1.ObjectReference{
			Namespace: "test-ns",
			Name:      "test-pvc",
		},
	})
	var fakeMounter *mount.FakeMounter
	if fm, ok := mounter.(*mount.FakeMounter); ok {
		fakeMounter = fm
	} else if ffm, ok := mounter.(*fakeForceUnmounter); ok {
		fakeMounter = ffm.FakeMounter
	}

	driver := initTestDriver(t, fakeMounter, fakeClient)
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

func setupTestDir(t *testing.T, path string) (string, func()) {
	t.Helper()
	// Create a temporary directory for the test
	tempDir := t.TempDir()
	// Append the full path
	fullPath := filepath.Join(tempDir, path)
	// Create the directory path (including any parent directories)
	err := os.MkdirAll(fullPath, 0755)
	if err != nil {
		t.Fatalf("failed to create path: %v", err)
	}
	t.Logf("Created test path %q", fullPath)
	return fullPath, func() { os.RemoveAll(tempDir) }
}

func setupTestTargetPath(t *testing.T) (string, func()) {
	return setupTestDir(t, "/var/lib/kubelet/pods/test-pod-id/volumes/kubernetes.io~csi/node-publish/mount")
}
func setupTestStagingPath(t *testing.T) (string, func()) {
	return setupTestDir(t, "/var/lib/kubelet/plugins/kubernetes.io/csi/gcsfuse.csi.storage.gke.io/fake-pv/globalmount")
}

func createErrorFile(t *testing.T, emptyDirPath, content string) {
	t.Helper()
	if err := os.MkdirAll(emptyDirPath, 0755); err != nil {
		t.Fatalf("failed to create emptyDir path: %v", err)
	}
	errorFilePath := filepath.Join(emptyDirPath, util.ErrorFileName)
	if err := os.WriteFile(errorFilePath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to create error file: %v", err)
	}
}

func setupSharedMountOptions(t *testing.T, podUID types.UID) (*SharedMountOptions, *fakeMounterServer) {
	t.Helper()
	tmpDir, err := os.MkdirTemp("/tmp", "s_nsv")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(tmpDir) })

	socketDir := filepath.Join(tmpDir, "s")
	emptyDirBasePath := filepath.Join(tmpDir, "e")
	sockFile := filepath.Join(emptyDirBasePath, string(podUID), MounterPodSocketFile)

	mounterServer := startFakeMounterServer(t, sockFile)

	return &SharedMountOptions{
		Enabled:       true,
		FuseSocketDir: socketDir,
		EmptyDirBasePath: func(podUID string) string {
			return filepath.Join(emptyDirBasePath, podUID)
		},
	}, mounterServer
}

func newTestNodeStageVolumeRequest(stagingPath, podName, podNamespace string, extraVolContext map[string]string) *csi.NodeStageVolumeRequest {
	volContext := map[string]string{
		VolumeContextSharedNodeMount: "true",
		util.VolumeContextKeyPVName:  testVolumeID,
	}
	for k, v := range extraVolContext {
		volContext[k] = v
	}
	return &csi.NodeStageVolumeRequest{
		VolumeId:          testVolumeID,
		StagingTargetPath: stagingPath,
		VolumeCapability:  testVolumeCapability,
		VolumeContext:     volContext,
		PublishContext: map[string]string{
			PublishContextKeyMounterPodName:      podName,
			PublishContextKeyMounterPodNamespace: podNamespace,
		},
	}
}

func TestNodePublishVolume(t *testing.T) {
	testTargetPath, cleanup := setupTestTargetPath(t)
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

func TestNodePublishVolumeRateLimiter(t *testing.T) {
	testTargetPath, cleanup := setupTestTargetPath(t)
	defer cleanup()

	cases := []struct {
		name string
		// drainLimiter empties the limiter before the first publish. The limiter holds one token and refills once an hour.
		drainLimiter bool
		req          *csi.NodePublishVolumeRequest
		publishes    int
		// forgetVolumeState drops the in-memory volume state before the last publish, as a node driver restart does.
		forgetVolumeState bool
		// profilesV2 publishes a volume that skips the bucket access check and needs the bucket location type for gcsfuse profiles V2.
		profilesV2 bool
		// keptLocationType is stored in the volume state before the first publish, as an earlier publish on the target path does.
		keptLocationType string
		expectErr        codes.Code
		expectMounts     int
		// expectLocationLookup is true if a publish calls the storage service for the bucket location type.
		expectLocationLookup bool
	}{
		{
			name:         "first publish with bucket access check waits on the limiter",
			drainLimiter: true,
			req:          &csi.NodePublishVolumeRequest{VolumeId: testVolumeID, TargetPath: testTargetPath, VolumeCapability: testVolumeCapability},
			publishes:    1,
			expectErr:    codes.Aborted,
			expectMounts: 0,
		},
		{
			name:         "first publish with skipped bucket access check does not wait on the limiter",
			drainLimiter: true,
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    map[string]string{VolumeContextKeySkipCSIBucketAccessCheck: util.TrueStr},
			},
			publishes:    1,
			expectErr:    codes.OK,
			expectMounts: 1,
		},
		{
			name:         "dynamic mount does not wait on the limiter",
			drainLimiter: true,
			req:          &csi.NodePublishVolumeRequest{VolumeId: "_", TargetPath: testTargetPath, VolumeCapability: testVolumeCapability},
			publishes:    1,
			expectErr:    codes.OK,
			expectMounts: 1,
		},
		{
			name:         "first publish with a bucket location lookup waits on the limiter",
			drainLimiter: true,
			profilesV2:   true,
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    map[string]string{VolumeContextKeyPodName: "test-pod", VolumeContextKeyPodNamespace: "test-ns"},
			},
			publishes:    1,
			expectErr:    codes.Aborted,
			expectMounts: 0,
		},
		{
			name:             "publish with a kept bucket location type does not wait on the limiter",
			drainLimiter:     true,
			profilesV2:       true,
			keptLocationType: "region",
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    map[string]string{VolumeContextKeyPodName: "test-pod", VolumeContextKeyPodNamespace: "test-ns"},
			},
			publishes:    1,
			expectErr:    codes.OK,
			expectMounts: 1,
		},
		{
			name:         "republish after a passed bucket access check does not wait on the limiter",
			req:          &csi.NodePublishVolumeRequest{VolumeId: testVolumeID, TargetPath: testTargetPath, VolumeCapability: testVolumeCapability},
			publishes:    3,
			expectErr:    codes.OK,
			expectMounts: 1,
		},
		{
			name:       "republish after a failed bucket location lookup does not wait on the limiter",
			profilesV2: true,
			req: &csi.NodePublishVolumeRequest{
				VolumeId:         "test-volume-id-without-bucket",
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    map[string]string{VolumeContextKeyPodName: "test-pod", VolumeContextKeyPodNamespace: "test-ns"},
			},
			publishes:            3,
			expectErr:            codes.OK,
			expectMounts:         1,
			expectLocationLookup: true,
		},
		{
			name:              "republish after the volume state is lost waits on the limiter again",
			req:               &csi.NodePublishVolumeRequest{VolumeId: testVolumeID, TargetPath: testTargetPath, VolumeCapability: testVolumeCapability},
			publishes:         2,
			forgetVolumeState: true,
			expectErr:         codes.Aborted,
			expectMounts:      1,
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var testEnv *nodeServerTestEnv
			if test.profilesV2 {
				testEnv = initTestNodeServerWithProfilesV2(t)
			} else {
				testEnv = initTestNodeServer(t)
			}
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			storageServiceManager := &recordingStorageServiceManager{ServiceManager: ns.storageServiceManager}
			ns.storageServiceManager = storageServiceManager
			ns.limiter.SetLimit(rate.Every(time.Hour))
			ns.limiter.SetBurst(1)
			if test.drainLimiter && !ns.limiter.Allow() {
				t.Fatal("failed to drain the limiter")
			}
			if test.keptLocationType != "" {
				ns.volumeStateStore.Store(testTargetPath, &util.VolumeState{BucketAccessCheckPassed: true, BucketLocationType: test.keptLocationType})
			}

			var err error
			for i := 0; i < test.publishes && err == nil; i++ {
				if test.forgetVolumeState && i == test.publishes-1 {
					ns.volumeStateStore = util.NewVolumeStateStore()
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_, err = ns.NodePublishVolume(ctx, test.req)
				cancel()
			}
			if status.Code(err) != test.expectErr {
				t.Errorf("got error %v, expected code %v", err, test.expectErr)
			}
			if test.expectErr == codes.Aborted && err != nil && !strings.Contains(err.Error(), "rate limit") {
				t.Errorf("got error %v, expected a rate limit error", err)
			}

			mounts := 0
			for _, action := range testEnv.fm.GetLog() {
				if action.Action == mount.FakeActionMount {
					mounts++
				}
			}
			if mounts != test.expectMounts {
				t.Errorf("got %d mounts, expected %d", mounts, test.expectMounts)
			}
			if lookedUp := storageServiceManager.gotBucket != nil; lookedUp != test.expectLocationLookup {
				t.Errorf("got bucket location lookup %t, expected %t", lookedUp, test.expectLocationLookup)
			}
		})
	}
}

func TestExecuteNodeStageVolume(t *testing.T) {
	t.Parallel()

	stagingPath, cleanup := setupTestStagingPath(t)
	defer cleanup()

	nodeID := "test-node" // default from initTestDriver
	volID := testVolumeID
	podNamespace := "test-ns"
	podName := createMounterPodName(nodeID, volID)

	kubeletDir := t.TempDir()

	// Create a temporary directory for mounter pod empty dir
	mounterSocketDirValid := filepath.Join(kubeletDir, "pods", podName, "volumes", "kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
	if err := os.MkdirAll(mounterSocketDirValid, 0755); err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	validSocketFile := filepath.Join(mounterSocketDirValid, MounterPodSocketFile)

	_ = startFakeMounterServer(t, validSocketFile)

	cases := []struct {
		name      string
		req       *csi.NodeStageVolumeRequest
		mounts    []mount.MountPoint
		podExists bool
		expectErr error
	}{
		{
			name: "mounter pod does not exist - should return FailedPrecondition error",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          volID,
				StagingTargetPath: stagingPath,
				PublishContext: map[string]string{
					PublishContextKeyMounterPodNamespace: podNamespace,
					PublishContextKeyMounterPodName:      podName,
				},
			},
			podExists: false,
			expectErr: status.Errorf(codes.FailedPrecondition, "mounter pod %s/%s expected to exist but was not found", podNamespace, podName),
		},
		{
			name: "mounter pod exists, not already mounted - should return success",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          volID,
				StagingTargetPath: stagingPath,
				VolumeContext: map[string]string{
					util.VolumeContextKeyPVName: volID,
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodNamespace: podNamespace,
					PublishContextKeyMounterPodName:      podName,
				},
			},
			podExists: true,
			expectErr: nil,
		},
		{
			name: "mounter pod exists, already mounted - should return success",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          volID,
				StagingTargetPath: stagingPath,
				VolumeContext: map[string]string{
					util.VolumeContextKeyPVName: volID,
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodNamespace: podNamespace,
					PublishContextKeyMounterPodName:      podName,
				},
			},
			mounts: []mount.MountPoint{
				{Path: stagingPath},
			},
			podExists: true,
			expectErr: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var fakeClientSet *clientset.FakeClientset
			if tc.podExists {
				fakeClientSet = clientset.NewFakeClientset()
				fakeClientSet.CreatePod(clientset.FakePodConfig{
					UID:          types.UID(podName),
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: true,
				})
			} else {
				fakeClientSet = clientset.NewFakeClientset()
				fakeClientSet.GetPodErr = apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, podName)
			}

			testEnv := initTestNodeServerWithCustomClientset(t, fakeClientSet, false)
			if tc.mounts != nil {
				testEnv.fm.MountPoints = tc.mounts
			}

			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath = func(uid string) string {
				return filepath.Join(kubeletDir, "pods", uid, "volumes", "kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
			}

			// Clear the staging path so we can check whether os.MkdirAll was called.
			// Note: isDirMounted relies on a FakeMounter which simply reads the test case's
			// mounts array. It doesn't check the physical file system. This allows us to
			// delete the physical directory here without affecting the mount check.
			if err := os.RemoveAll(stagingPath); err != nil && !os.IsNotExist(err) {
				t.Fatalf("failed to remove staging target path: %v", err)
			}

			_, err := ns.executeNodeStageVolume(context.TODO(), tc.req)
			if tc.expectErr == nil && err != nil {
				t.Errorf("got error %q, expected error nil", err)
			}
			if tc.expectErr != nil {
				if err == nil {
					t.Errorf("got error nil, expected error %q", tc.expectErr)
				} else if !errors.Is(err, tc.expectErr) && err.Error() != tc.expectErr.Error() {
					t.Errorf("got error %q, expected error %q", err, tc.expectErr)
				}
			}

			// Check if staging path was recreated
			dirExists := false
			if _, statErr := os.Stat(stagingPath); statErr == nil {
				dirExists = true
			}
			isAlreadyMounted := len(tc.mounts) > 0
			if tc.expectErr == nil && tc.podExists {
				if isAlreadyMounted && dirExists {
					t.Errorf("expected MkdirAll to not be called (mount already exists), but directory was created")
				}
				if !isAlreadyMounted && !dirExists {
					t.Errorf("expected MkdirAll to be called, but directory was not created")
				}
			}
		})
	}
}

func TestNodePublishVolumeWIDisabledOnNode(t *testing.T) {
	t.Parallel()
	testTargetPath, cleanup := setupTestTargetPath(t)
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
	testTargetPath, cleanup := setupTestTargetPath(t)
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
			testTargetPath, cleanup := setupTestTargetPath(t)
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

			driver := initTestDriver(t, fakeMounter, clientset.NewFakeClientset())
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

func TestNodePublishVolumeEnableGrpcByDefault(t *testing.T) {
	t.Parallel()

	// nonNativeIstio rewrites the fake Pod, which runs gke-gcsfuse-sidecar as a regular container, so that
	// gke-gcsfuse-sidecar is an init container and istio-init runs after it.
	nonNativeIstio := func(annotations map[string]string) func(*corev1.Pod) {
		return func(pod *corev1.Pod) {
			pod.Spec.InitContainers = []corev1.Container{
				webhook.GetSidecarContainerSpec(webhook.FakeConfig(), nil),
				{Name: "istio-init"},
			}
			pod.Spec.Containers = []corev1.Container{{Name: "app"}}
			pod.Annotations = annotations
		}
	}

	testCases := []struct {
		name                     string
		enableGrpcByDefault      bool
		assumeGoodSidecarVersion bool
		machineType              string
		kubeletVersion           string
		podCIDRs                 []string
		userMountOptions         string
		configurePod             func(*corev1.Pod)
		expectedOptions          []string
		unexpectedOptions        []string
	}{
		{
			name:                     "feature flag enabled, sidecar version supported, no user overrides, expect enable-grpc-by-default=true",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			expectedOptions:          []string{"enable-grpc-by-default=true"},
			unexpectedOptions:        []string{"enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag disabled, sidecar version supported, no user overrides, expect no enable-grpc-by-default",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: true,
			unexpectedOptions:        []string{"enable-grpc-by-default=true", "enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled, sidecar version not supported, no user overrides, expect no enable-grpc-by-default",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: false,
			unexpectedOptions:        []string{"enable-grpc-by-default=true", "enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag disabled, sidecar version not supported on unsupported ct6e-standard-4t, expect no enable-grpc-by-default",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: false,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1551999",
			unexpectedOptions:        []string{"enable-grpc-by-default=true", "enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled, sidecar version supported, user specifies client-protocol=http1, expect both flags passed",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "client-protocol=http1",
			expectedOptions:          []string{"client-protocol=http1", "enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag enabled, sidecar version supported, user specifies client-protocol=grpc, expect both flags passed",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "client-protocol=grpc",
			expectedOptions:          []string{"client-protocol=grpc", "enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag enabled, sidecar version supported, user specifies gcs-connection:client-protocol:http1, expect both flags passed",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "gcs-connection:client-protocol:http1",
			expectedOptions:          []string{"gcs-connection:client-protocol:http1", "enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag enabled, sidecar version supported, user specifies enable-grpc-by-default=true, expect flag present without duplicate",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "enable-grpc-by-default=true",
			expectedOptions:          []string{"enable-grpc-by-default=true"},
			unexpectedOptions:        []string{"enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled, sidecar version supported, user specifies enable-grpc-by-default=false, expect user override respected",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "enable-grpc-by-default=false",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag disabled on unsupported ct6e-standard-4t, user specifies enable-grpc-by-default=true, expect user override respected",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1551999",
			userMountOptions:         "enable-grpc-by-default=true",
			expectedOptions:          []string{"enable-grpc-by-default=true"},
			unexpectedOptions:        []string{"enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled on ct6e-standard-4t with supported GKE nodepool version, expect enable-grpc-by-default=true",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1552000",
			expectedOptions:          []string{"enable-grpc-by-default=true"},
			unexpectedOptions:        []string{"enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled on ct6e-standard-4t with unsupported GKE nodepool version, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1551999",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag enabled on ct6e-standard-4t with missing GKE nodepool version, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag enabled on ct6e-standard-4t with unparseable GKE nodepool version, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "not-a-semver",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag disabled on ct6e-standard-4t with unsupported GKE nodepool version, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1551999",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag disabled on ct6e-standard-4t with non-GKE OSS kubelet version, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.38.0",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag disabled on ct6e-standard-4t with supported GKE nodepool version, expect no enable-grpc-by-default",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1552000",
			unexpectedOptions:        []string{"enable-grpc-by-default=true", "enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag disabled, istio-init after gke-gcsfuse-sidecar without DirectPath exclusions, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: true,
			configurePod:             nonNativeIstio(nil),
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag enabled, istio-init after gke-gcsfuse-sidecar with DirectPath exclusions, expect enable-grpc-by-default=true",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			configurePod: nonNativeIstio(map[string]string{
				"traffic.sidecar.istio.io/excludeOutboundPorts":    "443",
				"traffic.sidecar.istio.io/excludeOutboundIPRanges": "169.254.169.254/32,34.126.0.0/18,2001:4860:8040::/42",
			}),
			expectedOptions:   []string{"enable-grpc-by-default=true"},
			unexpectedOptions: []string{"enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled, istio-init after gke-gcsfuse-sidecar on IPv4-only node with wider IPv4 exclusion and no IPv6 exclusion, expect enable-grpc-by-default=true",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			podCIDRs:                 []string{testIPv4PodCIDR},
			configurePod: nonNativeIstio(map[string]string{
				"traffic.sidecar.istio.io/excludeOutboundPorts":    "443",
				"traffic.sidecar.istio.io/excludeOutboundIPRanges": "169.254.169.254/32,34.126.0.0/16",
			}),
			expectedOptions:   []string{"enable-grpc-by-default=true"},
			unexpectedOptions: []string{"enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled, istio-init after gke-gcsfuse-sidecar on dual-stack node without IPv6 exclusion, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			podCIDRs:                 []string{testIPv4PodCIDR, testIPv6PodCIDR},
			configurePod: nonNativeIstio(map[string]string{
				"traffic.sidecar.istio.io/excludeOutboundPorts":    "443",
				"traffic.sidecar.istio.io/excludeOutboundIPRanges": "169.254.169.254/32,34.126.0.0/18",
			}),
			expectedOptions:   []string{"enable-grpc-by-default=false"},
			unexpectedOptions: []string{"enable-grpc-by-default=true"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testTargetPath, cleanup := setupTestTargetPath(t)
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

			fc := clientset.NewFakeClientset()
			if tc.configurePod != nil {
				pod, err := fc.GetPod("test-ns", "test-pod")
				if err != nil {
					t.Fatalf("failed to get fake pod: %v", err)
				}
				tc.configurePod(pod)
			}
			if tc.machineType != "" || tc.kubeletVersion != "" || len(tc.podCIDRs) > 0 {
				fc.CreateNode(clientset.FakeNodeConfig{
					IsWorkloadIdentityEnabled: true,
					MachineType:               tc.machineType,
					KubeletVersion:            tc.kubeletVersion,
					PodCIDRs:                  tc.podCIDRs,
				})
			}

			driver := initTestDriver(t, fakeMounter, fc)
			s, _ := driver.config.StorageServiceManager.SetupService(t.Context(), nil, "")
			if _, err := s.CreateBucket(t.Context(), &storage.ServiceBucket{Name: testVolumeID}); err != nil {
				t.Fatalf("failed to create the fake bucket: %v", err)
			}

			driver.config.FeatureOptions.EnableGrpcByDefault = tc.enableGrpcByDefault
			driver.config.AssumeGoodSidecarVersion = tc.assumeGoodSidecarVersion
			ns, ok := newNodeServer(driver, fakeMounter).(*nodeServer)
			if !ok {
				t.Fatal("failed to cast NodeServer to *nodeServer")
			}

			_, err := ns.NodePublishVolume(t.Context(), req)
			if err != nil {
				t.Fatalf("failed to publish volume: %v", err)
			}

			validateMountPoint(t, fakeMounter, &mount.MountPoint{
				Device: testVolumeID,
				Path:   testTargetPath,
				Type:   "fuse",
				Opts:   tc.expectedOptions,
			}, tc.unexpectedOptions)
		})
	}
}

func TestNodeUnpublishVolume(t *testing.T) {
	t.Parallel()
	testTargetPath, cleanup := setupTestTargetPath(t)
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
	testTargetPath, cleanup := setupTestTargetPath(t)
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

func TestNodeStageVolume(t *testing.T) {
	t.Parallel()

	stagingPath, cleanup := setupTestStagingPath(t)
	defer cleanup()
	nodeID := "test-node" // default from initTestDriver
	volID := testVolumeID
	podName := createMounterPodName(nodeID, volID)

	kubeletDir := t.TempDir()

	// Create a temporary directory for mounter pod empty dir
	mounterSocketDirValid := filepath.Join(kubeletDir, "pods", podName, "volumes", "kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
	if err := os.MkdirAll(mounterSocketDirValid, 0755); err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	validSocketFile := filepath.Join(mounterSocketDirValid, MounterPodSocketFile)

	fakeServer := startFakeMounterServer(t, validSocketFile)

	defaultSharedOpts := []string{"o=allow_other,default_permissions"}

	cases := []struct {
		name                 string
		req                  *csi.NodeStageVolumeRequest
		expectErr            error
		profilesEnabled      bool
		pvConfig             *clientset.FakePVConfig
		scConfig             *clientset.FakeSCConfig
		expectedMountOptions []string
	}{
		{
			name:      "empty request",
			req:       nil,
			expectErr: status.Error(codes.InvalidArgument, "NodeStageVolume Request cannot be nil"),
		},
		{
			name: "empty volume id",
			req: &csi.NodeStageVolumeRequest{
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
			},
			expectErr: status.Error(codes.InvalidArgument, "NodeStageVolume Volume ID must be provided"),
		},
		{
			name: "missing volume capability",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
			},
			expectErr: status.Error(codes.InvalidArgument, "NodeStageVolume Volume capability must be provided"),
		},
		{
			name: "invalid volume capability",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_UNKNOWN,
					},
				},
			},
			expectErr: status.Error(codes.InvalidArgument, "driver does not support access mode: UNKNOWN"),
		},
		{
			name: "empty staging target path",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:         testVolumeID,
				VolumeCapability: testVolumeCapability,
			},
			expectErr: status.Error(codes.InvalidArgument, "NodeStageVolume Staging Target Path must be provided"),
		},
		{
			name: "valid request with sharedMount false",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: "false",
				},
			},
		},
		{
			name: "nil publish context - should return InvalidArgument error",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: "true",
				},
				PublishContext: nil,
			},
			expectErr: status.Error(codes.InvalidArgument, "publishContext must be provided"),
		},
		{
			name: "missing pod name in publish context - should return InvalidArgument error",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: "true",
				},
				PublishContext: map[string]string{},
			},
			expectErr: status.Error(codes.InvalidArgument, "publishContext must contain mounter pod name"),
		},
		{
			name: "empty pod name in publish context - should return InvalidArgument error",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: "true",
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodName: "",
				},
			},
			expectErr: status.Error(codes.InvalidArgument, "mounter pod name in publishContext cannot be empty"),
		},
		{
			name: "missing pod namespace in publish context - should return InvalidArgument error",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: "true",
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodName: createMounterPodName("test-node", testVolumeID),
				},
			},
			expectErr: status.Error(codes.InvalidArgument, "publishContext must contain mounter pod namespace"),
		},
		{
			name: "empty pod namespace in publish context - should return InvalidArgument error",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: "true",
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodName:      createMounterPodName("test-node", testVolumeID),
					PublishContextKeyMounterPodNamespace: "",
				},
			},
			expectErr: status.Error(codes.InvalidArgument, "mounter pod namespace in publishContext cannot be empty"),
		},
		{
			name: "valid request with sharedMount true",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: "true",
					util.VolumeContextKeyPVName:  testVolumeID,
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodName:      createMounterPodName("test-node", testVolumeID),
					PublishContextKeyMounterPodNamespace: "test-ns",
				},
			},
		},
		{
			name: "valid request with sharedMount true and profilesEnabled true",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{
							MountFlags: []string{"implicit-dirs"},
						},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: "true",
					util.VolumeContextKeyPVName:  testVolumeID,
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodName:      createMounterPodName("test-node", testVolumeID),
					PublishContextKeyMounterPodNamespace: "test-ns",
				},
			},
			profilesEnabled: true,
			expectedMountOptions: append([]string{
				"implicit-dirs",
				"file-cache:max-size-mb:1",
				"file-cache:cache-file-for-range-read:true",
				"log-severity=trace",
				"metadata-cache:stat-cache-max-size-mb:34",
				"file-cache-medium=ram",
			}, defaultSharedOpts...),
			pvConfig: &clientset.FakePVConfig{
				Name:         testVolumeID,
				VolumeHandle: testVolumeID,
				SCName:       "test-sc",
				Annotations: map[string]string{
					"gke-gcsfuse/bucket-scan-num-objects":      "1000",
					"gke-gcsfuse/bucket-scan-total-size-bytes": "1000000",
					"gke-gcsfuse/bucket-scan-location-type":    "regional",
				},
			},
			scConfig: &clientset.FakeSCConfig{
				Name: "test-sc",
				Labels: map[string]string{
					"gke-gcsfuse/profile": "true",
				},
				Parameters: map[string]string{
					"fileCacheForRangeRead": "true",
				},
				MountOptions: []string{"log-severity=trace"},
			},
		},
		{
			name: "valid request with sharedMount true and cloud profiler enabled",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount:               "true",
					util.VolumeContextKeyPVName:                testVolumeID,
					VolumeContextEnableCloudProfilerForSidecar: "true",
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodName:      createMounterPodName("test-node", testVolumeID),
					PublishContextKeyMounterPodNamespace: "test-ns",
				},
			},
			expectedMountOptions: append([]string{
				util.EnableCloudProfilerForSidecarConst + "=true",
				util.PodNameConst + "=" + createMounterPodName("test-node", testVolumeID),
				util.PodUIDConst + "=" + createMounterPodName("test-node", testVolumeID),
			}, defaultSharedOpts...),
		},
		{
			name: "valid request with sharedMount true and sysfsBDI mount option",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: "true",
					util.VolumeContextKeyPVName:  testVolumeID,
					VolumeContextKeyMountOptions: "read_ahead_kb=1024",
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodName:      createMounterPodName("test-node", testVolumeID),
					PublishContextKeyMounterPodNamespace: "test-ns",
				},
			},
			expectedMountOptions: defaultSharedOpts,
		},
		{
			name: "invalid request with sharedMount true and negative sysfsBDI mount option",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: "true",
					util.VolumeContextKeyPVName:  testVolumeID,
					VolumeContextKeyMountOptions: "read_ahead_kb=-1",
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodName:      createMounterPodName("test-node", testVolumeID),
					PublishContextKeyMounterPodNamespace: "test-ns",
				},
			},
			expectErr: status.Errorf(codes.InvalidArgument, "failed to prepare mount options: invalid negative value for read_ahead_kb mount flag: %q", "read_ahead_kb=-1"),
		},
		{
			name: "invalid request with sharedMount true and non-integer sysfsBDI mount option",
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: "true",
					util.VolumeContextKeyPVName:  testVolumeID,
					VolumeContextKeyMountOptions: "read_ahead_kb=abc",
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodName:      createMounterPodName("test-node", testVolumeID),
					PublishContextKeyMounterPodNamespace: "test-ns",
				},
			},
			expectErr: status.Errorf(codes.InvalidArgument, "failed to prepare mount options: invalid read_ahead_kb mount flag %q: strconv.ParseInt: parsing \"abc\": invalid syntax", "read_ahead_kb=abc"),
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			fakeServer.req = nil // reset before each test
			fakeClientset := clientset.NewFakeClientset()
			fakeClientset.CreateNode(clientset.FakeNodeConfig{
				Status: corev1.NodeStatus{
					Allocatable: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
				},
			})
			fakeClientset.CreatePod(clientset.FakePodConfig{
				Name:         podName,
				Namespace:    "test-ns",
				UID:          types.UID(podName),
				IsMounterPod: true,
				PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
				SidecarLimits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
			})
			if test.pvConfig != nil {
				fakeClientset.CreatePV(*test.pvConfig)
			}
			if test.scConfig != nil {
				fakeClientset.CreateSC(*test.scConfig)
			}

			testEnv := initTestNodeServerWithCustomClientset(t, fakeClientset, false)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath = func(uid string) string {
				return filepath.Join(kubeletDir, "pods", uid, "volumes", "kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
			}
			ns.driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled = test.profilesEnabled

			_, err := testEnv.ns.NodeStageVolume(context.TODO(), test.req)
			if test.expectErr == nil && err != nil {
				t.Errorf("got error %q, expected error nil", err)
			}
			if test.expectErr != nil {
				if err == nil {
					t.Errorf("got error nil, expected error %q", test.expectErr)
				} else if !errors.Is(err, test.expectErr) && err.Error() != test.expectErr.Error() {
					t.Errorf("got error %q, expected error %q", err, test.expectErr)
				}
			}

			if test.expectErr == nil && test.expectedMountOptions != nil {
				if fakeServer.req == nil {
					t.Errorf("expected mounter server to receive request, got nil")
				} else {
					opts := cmpopts.SortSlices(func(a, b string) bool { return a < b })
					if diff := cmp.Diff(test.expectedMountOptions, fakeServer.req.MountOptions, opts); diff != "" {
						t.Errorf("Mount options mismatch (-want +got):\n%s", diff)
					}
				}
			}
		})
	}
}

func TestNodeUnstageVolume(t *testing.T) {
	t.Parallel()
	stagingPath, cleanup := setupTestStagingPath(t)
	defer cleanup()

	cases := []struct {
		name          string
		mounts        []mount.MountPoint // already existing mounts
		req           *csi.NodeUnstageVolumeRequest
		expectedMount *mount.MountPoint
		expectErr     error
	}{
		{
			name:   "successful unmount - should return InvalidArgument error",
			mounts: []mount.MountPoint{{Device: testVolumeID, Path: stagingPath}},
			req: &csi.NodeUnstageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
			},
		},
		{
			name:      "empty request",
			req:       nil,
			expectErr: status.Error(codes.InvalidArgument, "NodeUnstageVolume Request cannot be nil"),
		},
		{
			name: "empty volume ID -  should return InvalidArgument error",
			req: &csi.NodeUnstageVolumeRequest{
				VolumeId:          "",
				StagingTargetPath: stagingPath,
			},
			expectErr: status.Error(codes.InvalidArgument, "NodeUnstageVolume Volume ID must be provided"),
		},
		{
			name: "missing staging path - should return InvalidArgument error",
			req: &csi.NodeUnstageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: "",
			},
			expectErr: status.Error(codes.InvalidArgument, "NodeUnstageVolume Staging Target Path must be provided"),
		},
		{
			name: "dir doesn't exist - should succeed",
			req: &csi.NodeUnstageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: "/node-unstage-dir-not-exists",
			},
		},
		{
			name: "dir not mounted - should succeed",
			req: &csi.NodeUnstageVolumeRequest{
				VolumeId:          testVolumeID,
				StagingTargetPath: stagingPath,
			},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			testEnv := initTestNodeServer(t)
			if test.mounts != nil {
				testEnv.fm.MountPoints = test.mounts
			}

			_, err := testEnv.ns.NodeUnstageVolume(context.TODO(), test.req)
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

func TestMountToNode(t *testing.T) {
	tests := []struct {
		name    string
		wantErr bool
	}{
		{
			name:    "successful mount to node - should succeed",
			wantErr: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			podUID := "test-pod-uid"
			volumeID := "test-volume-id"
			stagingPath := filepath.Join(t.TempDir(), "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volumeID, "mount")

			testEnv := initTestNodeServer(t)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}

			emptyDirBasePath, err := util.PrepareEmptyDir(stagingPath, true)
			if err != nil {
				t.Fatalf("failed to prepare emptyDir path: %v", err)
			}
			ns.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath = func(uid string) string {
				return emptyDirBasePath
			}

			socketFile := filepath.Join(emptyDirBasePath, MounterPodSocketFile)

			startFakeMounterServer(t, socketFile)

			err = ns.mountToNode(ctx, podUID, stagingPath, volumeID, nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("mountToNode() error = %v, wantErr %v", err, tc.wantErr)
			}

			// Verify that the symlink was removed (because it is deferred inside mountToNode)
			symlink := filepath.Join(ns.driver.config.FeatureOptions.SharedMountOptions.FuseSocketDir, mounterPodSocketDir, podUID)
			if _, err := os.Lstat(symlink); !os.IsNotExist(err) {
				t.Errorf("expected symlink %q to be removed, but it still exists or had another error", symlink)
			}
		})
	}
}

func validateMountOptions(t *testing.T, actualOpts []string, expectedOpts []string, unexpectedOpts []string) {
	t.Helper()
	optsMap := make(map[string]bool)
	for _, opt := range actualOpts {
		optsMap[opt] = true
	}
	for _, expectedOpt := range expectedOpts {
		if !optsMap[expectedOpt] {
			t.Errorf("expected option %q not found in actual options %v", expectedOpt, actualOpts)
		}
	}
	for _, unexpectedOpt := range unexpectedOpts {
		if optsMap[unexpectedOpt] {
			t.Errorf("unexpected option %q found in actual options %v", unexpectedOpt, actualOpts)
		}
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

	validateMountOptions(t, a.Opts, e.Opts, unexpectedOpts)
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

	testTargetPath, cleanup := setupTestTargetPath(t)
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
			testTargetPath, cleanup := setupTestTargetPath(t)
			defer cleanup()

			req := &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       testTargetPath,
				VolumeCapability: testVolumeCapability,
			}
			fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})

			driver := initTestDriver(t, fakeMounter, clientset.NewFakeClientset())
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
			testTargetPath, cleanup := setupTestTargetPath(t)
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

			driver := initTestDriver(t, fakeMounter, clientset.NewFakeClientset())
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
	testTargetPath, cleanup := setupTestTargetPath(t)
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

	flagOptions := []struct {
		name         string
		enableSchema *bool
		expectSchema bool
	}{
		{
			name:         "default (EnableGcsFuseVolumeMetricsSchema not set, defaults to false)",
			enableSchema: nil,
			expectSchema: false,
		},
		{
			name:         "EnableGcsFuseVolumeMetricsSchema=true",
			enableSchema: ptr.To(true),
			expectSchema: true,
		},
		{
			name:         "EnableGcsFuseVolumeMetricsSchema=false",
			enableSchema: ptr.To(false),
			expectSchema: false,
		},
	}

	for _, flagOpt := range flagOptions {
		t.Run(flagOpt.name, func(t *testing.T) {
			testCases := []struct {
				name                         string
				totalEphemeralVolumeCount    int
				totalPersistentVolumeCount   int
				gcsFuseEphemeralVolumeCount  int
				gcsFusePersistentVolumeCount int
				expectCollectorRegistered    bool
			}{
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
					name:                        "11 gcsfuse ephemeral volumes",
					totalEphemeralVolumeCount:   11,
					gcsFuseEphemeralVolumeCount: 11,
					expectCollectorRegistered:   flagOpt.expectSchema,
				},
				{
					name:                         "11 gcsfuse persistent volumes",
					totalPersistentVolumeCount:   11,
					gcsFusePersistentVolumeCount: 11,
					expectCollectorRegistered:    flagOpt.expectSchema,
				},
				{
					name:                         "mix of 11 gcsfuse volumes",
					totalEphemeralVolumeCount:    6,
					totalPersistentVolumeCount:   5,
					gcsFuseEphemeralVolumeCount:  6,
					gcsFusePersistentVolumeCount: 5,
					expectCollectorRegistered:    flagOpt.expectSchema,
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
					name:                         "mix with non gcsfuse volumes when total volume count is 11 or higher but gcsfuse volume count is 11",
					totalEphemeralVolumeCount:    15,
					totalPersistentVolumeCount:   15,
					gcsFuseEphemeralVolumeCount:  6,
					gcsFusePersistentVolumeCount: 5,
					expectCollectorRegistered:    flagOpt.expectSchema,
				},
			}

			for _, tc := range testCases {
				t.Run(tc.name, func(t *testing.T) {
					fakeClientSet := clientset.NewFakeClientset()
					if pod, err := fakeClientSet.GetPod("", ""); err == nil && pod != nil {
						pod.Labels = map[string]string{
							"jobset.sigs.k8s.io/jobset-name": "my-test-jobset",
						}
					}
					volumes := createVolumesTestCase(fakeClientSet, volumeTestCase{
						totalEphemeralVolumeCount:    tc.totalEphemeralVolumeCount,
						totalPersistentVolumeCount:   tc.totalPersistentVolumeCount,
						gcsFuseEphemeralVolumeCount:  tc.gcsFuseEphemeralVolumeCount,
						gcsFusePersistentVolumeCount: tc.gcsFusePersistentVolumeCount,
					})

					fakeClientSet.AddPodVolumes(volumes)
					testEnv := initTestNodeServerWithCustomClientset(t, fakeClientSet, false)
					ns, ok := testEnv.ns.(*nodeServer)
					if !ok {
						t.Fatalf("Failed to cast NodeServer to *nodeServer")
					}
					ns.driver.config.Name = csiDriverName
					if flagOpt.enableSchema != nil {
						ns.driver.config.FeatureOptions.EnableGcsFuseVolumeMetricsSchema = *flagOpt.enableSchema
					}

					mm := metrics.NewFakeMetricsManager()
					ns.driver.config.MetricsManager = mm

					req := proto.Clone(baseReq).(*csi.NodePublishVolumeRequest)

					_, err := ns.NodePublishVolume(context.Background(), req)
					if err != nil {
						if !strings.Contains(err.Error(), "failed to find the sidecar container in Pod spec") {
							t.Fatalf("NodePublishVolume() failed: %v", err)
						}
					}

					collectors := mm.GetCollectors()
					_, collectorRegistered := collectors[testTargetPath]
					if tc.expectCollectorRegistered && !collectorRegistered {
						t.Errorf("expected metrics collector to be registered, but it was not")
					}
					if !tc.expectCollectorRegistered && collectorRegistered {
						t.Errorf("expected metrics collector not to be registered, but it was")
					}
					if tc.expectCollectorRegistered {
						details := mm.GetCollectorDetails()[testTargetPath]
						expectedType, expectedName := "", ""
						if flagOpt.expectSchema {
							expectedType, expectedName = "jobset", "my-test-jobset"
						}
						if details.ControllerType != expectedType || details.ControllerName != expectedName {
							t.Errorf("expected controller (%q, %q), got (%q, %q)", expectedType, expectedName, details.ControllerType, details.ControllerName)
						}
					}
				})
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
			testTargetPath, cleanup := setupTestTargetPath(t)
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

			driver := initTestDriver(t, fakeMounter, clientset.NewFakeClientset())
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

func TestNodePublishVolumeForSharedMount(t *testing.T) {
	t.Parallel()

	nodeID := "test-node"
	podNamespace := "test-ns"
	podName := createMounterPodName(nodeID, testVolumeID)
	podUID := types.UID(podName)

	cases := []struct {
		name                             string
		reqBuilder                       func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest
		setupClient                      func() *clientset.FakeClientset
		enableGcsFuseVolumeMetricsSchema bool
		errorFileContent                 string
		targetPathMounted                bool
		expectErrCode                    codes.Code
		expectedBindOpts                 []string
	}{
		{
			name: "invalid volume capability - should return InvalidArgument error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
					VolumeId: testVolumeID,
					VolumeCapability: &csi.VolumeCapability{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_UNKNOWN, // Invalid
						},
					},
				}
			},
			setupClient:   func() *clientset.FakeClientset { return clientset.NewFakeClientset() },
			expectErrCode: codes.InvalidArgument,
		},
		{
			name: "missing volume capability - should return InvalidArgument error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
					VolumeId: testVolumeID,
					// VolumeCapability: testVolumeCapability, // Missing
				}
			},
			setupClient:   func() *clientset.FakeClientset { return clientset.NewFakeClientset() },
			expectErrCode: codes.InvalidArgument,
		},
		{
			name: "missing volume id - should return InvalidArgument error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
					// VolumeId: "", missing volume ID.
					VolumeCapability: testVolumeCapability,
				}
			},
			setupClient:   func() *clientset.FakeClientset { return clientset.NewFakeClientset() },
			expectErrCode: codes.InvalidArgument,
		},
		{
			name: "valid request - should succeed",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:         podName,
					Namespace:    podNamespace,
					UID:          podUID,
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: true,
				})
				return fc
			},
			expectErrCode: codes.OK,
		},
		{
			name: "valid request with EnableGcsFuseVolumeMetricsSchema=true - should succeed",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:         podName,
					Namespace:    podNamespace,
					UID:          podUID,
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: true,
				})
				return fc
			},
			enableGcsFuseVolumeMetricsSchema: true,
			expectErrCode:                    codes.OK,
		},
		{
			name: "missing staging path - should return InvalidArgument error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:         testVolumeID,
					VolumeCapability: testVolumeCapability,
					TargetPath:       targetPath,
					// StagingTargetPath: "", // Missing
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient:   func() *clientset.FakeClientset { return clientset.NewFakeClientset() },
			expectErrCode: codes.InvalidArgument,
		},
		{
			name: "missing target path - should return InvalidArgument error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:         testVolumeID,
					VolumeCapability: testVolumeCapability,
					// TargetPath:        "", // Missing
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient:   func() *clientset.FakeClientset { return clientset.NewFakeClientset() },
			expectErrCode: codes.InvalidArgument,
		},
		{
			name: "missing publish context - should return InvalidArgument error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					// PublishContext:    nil, // Missing
				}
			},
			setupClient:   func() *clientset.FakeClientset { return clientset.NewFakeClientset() },
			expectErrCode: codes.InvalidArgument,
		},
		{
			name: "missing mounter pod namespace - should return InvalidArgument error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName: podName,
					},
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
				}
			},
			setupClient:   func() *clientset.FakeClientset { return clientset.NewFakeClientset() },
			expectErrCode: codes.InvalidArgument,
		},
		{
			name: "missing mounter pod name - should return InvalidArgument error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					PublishContext: map[string]string{
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
				}
			},
			setupClient:   func() *clientset.FakeClientset { return clientset.NewFakeClientset() },
			expectErrCode: codes.InvalidArgument,
		},
		{
			name: "mounter pod not found - should return FailedPrecondition error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.GetPodErr = apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, podName)
				return fc
			},
			expectErrCode: codes.FailedPrecondition,
		},
		{
			name: "mounter pod not running - should return Internal error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:      podName,
					Namespace: podNamespace,
					UID:       podUID,
					PodStatus: &corev1.PodStatus{Phase: corev1.PodFailed}, // Not running
				})
				return fc
			},
			expectErrCode: codes.Internal,
		},
		{
			name: "error getting mounter pod - should return Internal error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.GetPodErr = errors.New("simulated api server error")
				return fc
			},
			expectErrCode: codes.Internal,
		},
		{
			name: "mounter pod error file exists - should return error from file",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:      podName,
					Namespace: podNamespace,
					UID:       podUID,
					PodStatus: &corev1.PodStatus{Phase: corev1.PodRunning},
				})
				return fc
			},
			errorFileContent: "gcsfuse failed with error: bucket doesn't exist",
			expectErrCode:    codes.NotFound,
		},
		{
			name: "mounter pod container oom killed - should return ResourceExhausted error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:      podName,
					Namespace: podNamespace,
					UID:       podUID,
					PodStatus: &corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{
								Name: util.MounterPodNamePrefix,
								State: corev1.ContainerState{
									Terminated: &corev1.ContainerStateTerminated{
										ExitCode: 137,
										Reason:   "OOMKilled",
									},
								},
							},
						},
					},
				})
				return fc
			},
			expectErrCode: codes.ResourceExhausted,
		},
		{
			name: "mounter pod container crashed - should return Internal error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:      podName,
					Namespace: podNamespace,
					UID:       podUID,
					PodStatus: &corev1.PodStatus{
						Phase: corev1.PodRunning,
						ContainerStatuses: []corev1.ContainerStatus{
							{
								Name: util.MounterPodNamePrefix,
								State: corev1.ContainerState{
									Terminated: &corev1.ContainerStateTerminated{
										ExitCode: 1,
										Reason:   "Error",
									},
								},
							},
						},
					},
				})
				return fc
			},
			expectErrCode: codes.Internal,
		},
		{
			name: "target path already mounted - should return early success",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:         podName,
					Namespace:    podNamespace,
					UID:          podUID,
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: true,
				})
				return fc
			},
			targetPathMounted: true,
			expectErrCode:     codes.OK,
		},
		{
			name: "target path not mounted - should return successful read-write bind mount",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					Readonly:          false,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:         podName,
					Namespace:    podNamespace,
					UID:          podUID,
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: true,
				})
				return fc
			},
			targetPathMounted: false,
			expectErrCode:     codes.OK,
			expectedBindOpts:  []string{"bind"},
		},
		{
			name: "target path not mounted - should return successful read-only bind mount",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					Readonly:          true,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:         podName,
					Namespace:    podNamespace,
					UID:          podUID,
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: true,
				})
				return fc
			},
			targetPathMounted: false,
			expectErrCode:     codes.OK,
			expectedBindOpts:  []string{"bind", "ro"},
		},
		{
			name: "target path not mounted - ro in mountOptions does not override pod spec readOnly false",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					Readonly:          false,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
						VolumeContextKeyMountOptions: "ro,implicit-dirs",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:         podName,
					Namespace:    podNamespace,
					UID:          podUID,
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: true,
				})
				return fc
			},
			targetPathMounted: false,
			expectErrCode:     codes.OK,
			expectedBindOpts:  []string{"bind"},
		},
		{
			name: "target path not mounted - mount option rw does not override pod spec readOnly true",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					Readonly:          true,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
						VolumeContextKeyMountOptions: "rw,implicit-dirs",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:         podName,
					Namespace:    podNamespace,
					UID:          podUID,
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: true,
				})
				return fc
			},
			targetPathMounted: false,
			expectErrCode:     codes.OK,
			expectedBindOpts:  []string{"bind", "ro"},
		},
		{
			name: "target path not mounted - ro in volumeCapability mountFlags does not override pod spec readOnly false",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId: testVolumeID,
					VolumeCapability: &csi.VolumeCapability{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{
								MountFlags: []string{"ro"},
							},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					Readonly:          false,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:         podName,
					Namespace:    podNamespace,
					UID:          podUID,
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: true,
				})
				return fc
			},
			targetPathMounted: false,
			expectErrCode:     codes.OK,
			expectedBindOpts:  []string{"bind"},
		},
		{
			name: "workload SA matches mounter SA and both have matching fsGroup - should succeed",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId: testVolumeID,
					VolumeCapability: &csi.VolumeCapability{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{
								VolumeMountGroup: "1000",
							},
						},
						AccessMode: testVolumeCapability.AccessMode,
					},
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount:       "true",
						VolumeContextKeyServiceAccountName: "custom-sa",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:               podName,
					Namespace:          podNamespace,
					UID:                podUID,
					PodStatus:          &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod:       true,
					ServiceAccountName: "custom-sa",
					SecurityContext: &corev1.PodSecurityContext{
						FSGroup: ptr.To(int64(1000)),
					},
				})
				return fc
			},
			expectErrCode: codes.OK,
		},
		{
			name: "workload SA mismatches mounter SA - should return PermissionDenied error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount:       "true",
						VolumeContextKeyServiceAccountName: "sa-1",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:               podName,
					Namespace:          podNamespace,
					UID:                podUID,
					PodStatus:          &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod:       true,
					ServiceAccountName: "sa-2",
				})
				return fc
			},
			expectErrCode: codes.PermissionDenied,
		},
		{
			name: "workload fsGroup mismatches mounter fsGroup - should return PermissionDenied error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId: testVolumeID,
					VolumeCapability: &csi.VolumeCapability{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{
								VolumeMountGroup: "2000",
							},
						},
						AccessMode: testVolumeCapability.AccessMode,
					},
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:         podName,
					Namespace:    podNamespace,
					UID:          podUID,
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: true,
					SecurityContext: &corev1.PodSecurityContext{
						FSGroup: ptr.To(int64(1000)),
					},
				})
				return fc
			},
			expectErrCode: codes.PermissionDenied,
		},
		{
			name: "mounter has fsGroup, workload has no fsGroup - should return PermissionDenied error",
			reqBuilder: func(t *testing.T, targetPath, stagingPath string) *csi.NodePublishVolumeRequest {
				return &csi.NodePublishVolumeRequest{
					VolumeId:          testVolumeID,
					VolumeCapability:  testVolumeCapability,
					TargetPath:        targetPath,
					StagingTargetPath: stagingPath,
					VolumeContext: map[string]string{
						VolumeContextSharedNodeMount: "true",
					},
					PublishContext: map[string]string{
						PublishContextKeyMounterPodName:      podName,
						PublishContextKeyMounterPodNamespace: podNamespace,
					},
				}
			},
			setupClient: func() *clientset.FakeClientset {
				fc := clientset.NewFakeClientset()
				fc.CreatePod(clientset.FakePodConfig{
					Name:         podName,
					Namespace:    podNamespace,
					UID:          podUID,
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: true,
					SecurityContext: &corev1.PodSecurityContext{
						FSGroup: ptr.To(int64(1000)),
					},
				})
				return fc
			},
			expectErrCode: codes.PermissionDenied,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testTargetPath, cleanupTarget := setupTestTargetPath(t)
			defer cleanupTarget()

			testStagingPath, cleanupStaging := setupTestStagingPath(t)
			defer cleanupStaging()

			fakeClientSet := tc.setupClient()
			testEnv := initTestNodeServerWithCustomClientset(t, fakeClientSet, false)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}

			// Setup EmptyDirBasePath for this test case
			tempDir := t.TempDir()
			ns.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath = func(uid string) string {
				return filepath.Join(tempDir, uid)
			}
			ns.driver.config.FeatureOptions.EnableGcsFuseVolumeMetricsSchema = tc.enableGcsFuseVolumeMetricsSchema
			mm := metrics.NewFakeMetricsManager()
			ns.driver.config.MetricsManager = mm

			// Create error file if specified
			if tc.errorFileContent != "" {
				emptyDirPath := ns.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath(string(podUID))
				createErrorFile(t, emptyDirPath, tc.errorFileContent)
			}

			// Configure existing mount states. Staging must always be reported as mounted for verification checks.
			initialMounts := []mount.MountPoint{
				{Path: testStagingPath, Device: "fuse"},
			}
			if tc.targetPathMounted {
				initialMounts = append(initialMounts, mount.MountPoint{Path: testTargetPath, Device: "fuse"})
			}
			testEnv.fm.MountPoints = initialMounts

			req := tc.reqBuilder(t, testTargetPath, testStagingPath)

			_, err := ns.NodePublishVolume(context.TODO(), req)

			if tc.expectErrCode != codes.OK {
				if err == nil {
					t.Errorf("Got error nil, expected error with code %v", tc.expectErrCode)
				} else {
					st, ok := status.FromError(err)
					if !ok {
						t.Errorf("Got non-status error %v, expected status error with code %v", err, tc.expectErrCode)
					} else if st.Code() != tc.expectErrCode {
						t.Errorf("Got error code %v, expected %v, err: %v", st.Code(), tc.expectErrCode, err)
					}
				}
			} else {
				if err != nil {
					t.Errorf("Got error %q, expected error nil", err)
				}
				if _, ok := mm.GetCollectors()[testStagingPath]; !ok {
					t.Errorf("Expected metrics collector to be registered on staging path %q", testStagingPath)
				}

				// Verify actual flags captured on the fake mounter match expectations
				if len(tc.expectedBindOpts) > 0 {
					var targetBindFound bool
					for _, mp := range testEnv.fm.MountPoints {
						if mp.Path == testTargetPath {
							targetBindFound = true
							for _, expectedOpt := range tc.expectedBindOpts {
								hasOpt := false
								for _, o := range mp.Opts {
									if o == expectedOpt {
										hasOpt = true
										break
									}
								}
								if !hasOpt {
									t.Errorf("Expected flag %q missing from registered mount context: %v", expectedOpt, mp.Opts)
								}
							}
						}
					}
					if !targetBindFound {
						t.Error("Expected target path to be registered to the mount points map, but none was found")
					}
				}
			}
		})
	}
}

func TestNodeStageVolumeEnableAutoGoMemLimit(t *testing.T) {
	nodeID := "test-node"
	volID := testVolumeID
	podNamespace := "test-ns"
	podName := createMounterPodName(nodeID, volID)
	podUID := types.UID(podName)

	cases := []struct {
		name                     string
		enableAutoGoMemLimit     bool
		autoGoMemLimitRatio      float64
		assumeGoodSidecarVersion bool
		userMountOptions         string
		expectedOptions          []string
		unexpectedOptions        []string
	}{
		{
			name:                     "feature flag enabled, mounter pod image supported, no user overrides, expect all driver defaults",
			enableAutoGoMemLimit:     true,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			expectedOptions:          []string{"enable-auto-gomemlimit=true", "auto-gomemlimit-ratio=0.95"},
		},
		{
			name:                     "feature flag disabled, mounter pod image supported, no user overrides, expect no driver defaults",
			enableAutoGoMemLimit:     false,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			unexpectedOptions:        []string{"enable-auto-gomemlimit=true", "auto-gomemlimit-ratio=0.95"},
		},
		{
			name:                     "feature flag enabled, mounter pod image not supported, no user overrides, expect no driver defaults",
			enableAutoGoMemLimit:     true,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: false,
			unexpectedOptions:        []string{"enable-auto-gomemlimit=true", "auto-gomemlimit-ratio=0.95"},
		},
		{
			name:                     "feature flag enabled, mounter pod image supported, user overrides ratio, expect driver default enable flag and user ratio",
			enableAutoGoMemLimit:     true,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "auto-gomemlimit-ratio=0.8",
			expectedOptions:          []string{"auto-gomemlimit-ratio=0.8", "enable-auto-gomemlimit=true"},
		},
		{
			name:                     "feature flag enabled, mounter pod image supported, user overrides enable flag to false, expect user enable flag and driver default ratio",
			enableAutoGoMemLimit:     true,
			autoGoMemLimitRatio:      0.95,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "enable-auto-gomemlimit=false",
			expectedOptions:          []string{"enable-auto-gomemlimit=false", "auto-gomemlimit-ratio=0.95"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testStagingPath, cleanupStaging := setupTestStagingPath(t)
			defer cleanupStaging()

			sharedMountOptions, mounterServer := setupSharedMountOptions(t, podUID)

			fc := clientset.NewFakeClientset()
			fc.CreatePod(clientset.FakePodConfig{
				Name:         podName,
				Namespace:    podNamespace,
				UID:          podUID,
				PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
				IsMounterPod: true,
			})

			fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})

			testEnv := initTestNodeServerWithCustomClientset(t, fc, false)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.mounter = fakeMounter

			ns.driver.config.FeatureOptions.GoMemLimitOptions = &GoMemLimitOptions{
				EnableAutoGoMemLimit: tc.enableAutoGoMemLimit,
				AutoGoMemLimitRatio:  tc.autoGoMemLimitRatio,
			}
			ns.driver.config.AssumeGoodSidecarVersion = tc.assumeGoodSidecarVersion
			ns.driver.config.FeatureOptions.SharedMountOptions = sharedMountOptions

			var extraVC map[string]string
			if tc.userMountOptions != "" {
				extraVC = map[string]string{VolumeContextKeyMountOptions: tc.userMountOptions}
			}
			stageReq := newTestNodeStageVolumeRequest(testStagingPath, podName, podNamespace, extraVC)

			_, err := ns.NodeStageVolume(context.Background(), stageReq)
			if err != nil {
				t.Fatalf("NodeStageVolume failed: %v", err)
			}
			defer func() {
				if vs, ok := ns.volumeStateStore.Load(testStagingPath); ok && vs != nil {
					if vs.GCSFuseKernelMonitorState.CancelFunc != nil {
						vs.GCSFuseKernelMonitorState.CancelFunc()
					}
				}
			}()

			if mounterServer.req == nil {
				t.Fatalf("expected mounterServer.req to be non-nil, but got nil")
			}
			validateMountOptions(t, mounterServer.req.MountOptions, tc.expectedOptions, tc.unexpectedOptions)
		})
	}
}

func TestNodeStageVolumeEnableGrpcByDefault(t *testing.T) {
	nodeID := "test-node"
	volID := testVolumeID
	podNamespace := "test-ns"
	podName := createMounterPodName(nodeID, volID)
	podUID := types.UID(podName)

	cases := []struct {
		name                     string
		enableGrpcByDefault      bool
		assumeGoodSidecarVersion bool
		machineType              string
		kubeletVersion           string
		userMountOptions         string
		expectedOptions          []string
		unexpectedOptions        []string
	}{
		{
			name:                     "feature flag enabled, mounter pod image supported, no user overrides, expect enable-grpc-by-default=true",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			expectedOptions:          []string{"enable-grpc-by-default=true"},
			unexpectedOptions:        []string{"enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag disabled, mounter pod image supported, no user overrides, expect no enable-grpc-by-default",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: true,
			unexpectedOptions:        []string{"enable-grpc-by-default=true", "enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled, mounter pod image not supported, no user overrides, expect no enable-grpc-by-default",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: false,
			unexpectedOptions:        []string{"enable-grpc-by-default=true", "enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag disabled, mounter pod image not supported on unsupported ct6e-standard-4t, expect no enable-grpc-by-default",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: false,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1551999",
			unexpectedOptions:        []string{"enable-grpc-by-default=true", "enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled, mounter pod image supported, user specifies client-protocol=http1, expect both flags passed",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "client-protocol=http1",
			expectedOptions:          []string{"client-protocol=http1", "enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag enabled, mounter pod image supported, user specifies client-protocol=grpc, expect both flags passed",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "client-protocol=grpc",
			expectedOptions:          []string{"client-protocol=grpc", "enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag enabled, mounter pod image supported, user specifies gcs-connection:client-protocol:http1, expect both flags passed",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "gcs-connection:client-protocol:http1",
			expectedOptions:          []string{"gcs-connection:client-protocol:http1", "enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag enabled, mounter pod image supported, user specifies enable-grpc-by-default=true, expect flag present without duplicate",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "enable-grpc-by-default=true",
			expectedOptions:          []string{"enable-grpc-by-default=true"},
			unexpectedOptions:        []string{"enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled, mounter pod image supported, user specifies enable-grpc-by-default=false, expect user override respected",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			userMountOptions:         "enable-grpc-by-default=false",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag disabled on unsupported ct6e-standard-4t, user specifies enable-grpc-by-default=true, expect user override respected",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1551999",
			userMountOptions:         "enable-grpc-by-default=true",
			expectedOptions:          []string{"enable-grpc-by-default=true"},
			unexpectedOptions:        []string{"enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled on ct6e-standard-4t with supported GKE nodepool version, expect enable-grpc-by-default=true",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1552000",
			expectedOptions:          []string{"enable-grpc-by-default=true"},
			unexpectedOptions:        []string{"enable-grpc-by-default=false"},
		},
		{
			name:                     "feature flag enabled on ct6e-standard-4t with unsupported GKE nodepool version, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1551999",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag enabled on ct6e-standard-4t with missing GKE nodepool version, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag enabled on ct6e-standard-4t with unparseable GKE nodepool version, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      true,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "not-a-semver",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag disabled on ct6e-standard-4t with unsupported GKE nodepool version, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1551999",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag disabled on ct6e-standard-4t with non-GKE OSS kubelet version, expect enable-grpc-by-default=false",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.38.0",
			expectedOptions:          []string{"enable-grpc-by-default=false"},
			unexpectedOptions:        []string{"enable-grpc-by-default=true"},
		},
		{
			name:                     "feature flag disabled on ct6e-standard-4t with supported GKE nodepool version, expect no enable-grpc-by-default",
			enableGrpcByDefault:      false,
			assumeGoodSidecarVersion: true,
			machineType:              "ct6e-standard-4t",
			kubeletVersion:           "v1.37.1-gke.1552000",
			unexpectedOptions:        []string{"enable-grpc-by-default=true", "enable-grpc-by-default=false"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testStagingPath, cleanupStaging := setupTestStagingPath(t)
			defer cleanupStaging()

			sharedMountOptions, mounterServer := setupSharedMountOptions(t, podUID)

			fc := clientset.NewFakeClientset()
			if tc.machineType != "" || tc.kubeletVersion != "" {
				fc.CreateNode(clientset.FakeNodeConfig{
					IsWorkloadIdentityEnabled: true,
					MachineType:               tc.machineType,
					KubeletVersion:            tc.kubeletVersion,
				})
			}
			fc.CreatePod(clientset.FakePodConfig{
				Name:         podName,
				Namespace:    podNamespace,
				UID:          podUID,
				PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
				IsMounterPod: true,
			})

			fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})

			testEnv := initTestNodeServerWithCustomClientset(t, fc, false)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.mounter = fakeMounter

			ns.driver.config.FeatureOptions.EnableGrpcByDefault = tc.enableGrpcByDefault
			ns.driver.config.AssumeGoodSidecarVersion = tc.assumeGoodSidecarVersion
			ns.driver.config.FeatureOptions.SharedMountOptions = sharedMountOptions

			var extraVC map[string]string
			if tc.userMountOptions != "" {
				extraVC = map[string]string{VolumeContextKeyMountOptions: tc.userMountOptions}
			}
			stageReq := newTestNodeStageVolumeRequest(testStagingPath, podName, podNamespace, extraVC)

			_, err := ns.NodeStageVolume(t.Context(), stageReq)
			if err != nil {
				t.Fatalf("NodeStageVolume failed: %v", err)
			}
			defer func() {
				if vs, ok := ns.volumeStateStore.Load(testStagingPath); ok && vs != nil {
					if vs.GCSFuseKernelMonitorState.CancelFunc != nil {
						vs.GCSFuseKernelMonitorState.CancelFunc()
					}
				}
			}()

			if mounterServer.req == nil {
				t.Fatalf("expected mounterServer.req to be non-nil, but got nil")
			}
			validateMountOptions(t, mounterServer.req.MountOptions, tc.expectedOptions, tc.unexpectedOptions)
		})
	}
}

func TestNodeStageVolumeMultiNIC(t *testing.T) {
	nodeID := "test-node"
	volID := testVolumeID
	podNamespace := "test-ns"
	podName := createMounterPodName(nodeID, volID)
	podUID := types.UID(podName)

	for _, tc := range []struct {
		name              string
		poisonedIP        string
		rules             []Rule
		routes            []Route
		rtTables          string
		extraVC           map[string]string
		expectedNewRules  []Rule
		expectedNewRoutes []Route
		expectedOpts      []string
	}{
		{
			name: "use nic 1",
			extraVC: map[string]string{
				VolumeContextKeyMultiNICIndex: "1",
			},
			expectedNewRules:  []Rule{{Source: "10.144.0.8/32", Table: 50}},
			expectedNewRoutes: []Route{{Device: "eth1", Gateway: "10.144.0.1", Table: 50}},
			expectedOpts:      []string{"gcs-fuse-numa-node=1", "experimental-local-socket-address=10.144.0.8"},
		},
		{
			name: "existing network",
			extraVC: map[string]string{
				VolumeContextKeyMultiNICIndex: "1",
			},
			rtTables:     "45 gcsfusecsi_eth1",
			rules:        []Rule{{Source: "10.144.0.8/32", Table: 45}},
			routes:       []Route{{Device: "eth1", Gateway: "10.144.0.1", Table: 45}},
			expectedOpts: []string{"gcs-fuse-numa-node=1", "experimental-local-socket-address=10.144.0.8"},
		},
		{
			name: "partial network",
			extraVC: map[string]string{
				VolumeContextKeyMultiNICIndex: "1",
			},
			rules:             []Rule{{Source: "10.144.0.8/32", Table: 50}},
			expectedNewRoutes: []Route{{Device: "eth1", Gateway: "10.144.0.1", Table: 50}},
			expectedOpts:      []string{"gcs-fuse-numa-node=1", "experimental-local-socket-address=10.144.0.8"},
		},
		{
			name: "invalid node",
			extraVC: map[string]string{
				VolumeContextKeyMultiNICIndex: "3",
			},
			expectedOpts: []string{},
		},
		{
			name:       "failed route",
			poisonedIP: "10.128.0.6",
			extraVC: map[string]string{
				VolumeContextKeyMultiNICIndex: "0",
			},
			expectedOpts: []string{},
		},
		{
			name: "source address override",
			extraVC: map[string]string{
				VolumeContextKeyMultiNICIndex: "1",
				VolumeContextKeyMountOptions:  "experimental-local-socket-address=151.101.129.164",
			},
			expectedNewRules:  []Rule{{Source: "10.144.0.8/32", Table: 50}},
			expectedNewRoutes: []Route{{Device: "eth1", Gateway: "10.144.0.1", Table: 50}},
			expectedOpts:      []string{"gcs-fuse-numa-node=1", "experimental-local-socket-address=151.101.129.164"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testStagingPath, cleanupStaging := setupTestStagingPath(t)
			defer cleanupStaging()

			sharedMountOptions, mounterServer := setupSharedMountOptions(t, podUID)

			fc := clientset.NewFakeClientset()
			fc.CreatePod(clientset.FakePodConfig{
				Name:         podName,
				Namespace:    podNamespace,
				UID:          podUID,
				PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
				IsMounterPod: true,
			})

			fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})

			testEnv := initTestNodeServerWithCustomClientset(t, fc, false)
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

			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.mounter = fakeMounter
			ns.driver.config.AssumeGoodSidecarVersion = true
			ns.driver.config.FeatureOptions.SharedMountOptions = sharedMountOptions

			stageReq := newTestNodeStageVolumeRequest(testStagingPath, podName, podNamespace, tc.extraVC)

			_, err := ns.NodeStageVolume(context.Background(), stageReq)
			if err != nil {
				t.Fatalf("NodeStageVolume failed: %v", err)
			}
			defer func() {
				if vs, ok := ns.volumeStateStore.Load(testStagingPath); ok && vs != nil {
					if vs.GCSFuseKernelMonitorState.CancelFunc != nil {
						vs.GCSFuseKernelMonitorState.CancelFunc()
					}
				}
			}()

			if !reflect.DeepEqual(testEnv.nwMgr.routes, expectedRoutes) {
				t.Errorf("Bad routes, expected %+v, got %+v", expectedRoutes, testEnv.nwMgr.routes)
			}
			if !reflect.DeepEqual(testEnv.nwMgr.rules, expectedRules) {
				t.Errorf("Bad rules, expected %+v, got %+v", expectedRules, testEnv.nwMgr.rules)
			}

			if mounterServer.req == nil {
				t.Fatalf("expected mounterServer.req to be non-nil, but got nil")
			}
			validateMountOptions(t, mounterServer.req.MountOptions, tc.expectedOpts, nil)
		})
	}
}

func TestNodeStageVolumeEnableGCSFuseKernelParams(t *testing.T) {
	nodeID := "test-node"
	volID := testVolumeID
	podNamespace := "test-ns"
	podName := createMounterPodName(nodeID, volID)
	podUID := types.UID(podName)

	cases := []struct {
		name                       string
		enableKernelParamsFileFlag bool
		assumeGoodSidecarVersion   bool
		expectedOptions            []string
		unexpectedOptions          []string
	}{
		{
			name:                       "feature enabled, mounter pod image supported",
			enableKernelParamsFileFlag: true,
			assumeGoodSidecarVersion:   true,
			expectedOptions:            []string{"enable-gcsfuse-kernel-params=true"},
		},
		{
			name:                       "feature enabled, mounter pod image not supported",
			enableKernelParamsFileFlag: true,
			assumeGoodSidecarVersion:   false,
			unexpectedOptions:          []string{"enable-gcsfuse-kernel-params=true"},
		},
		{
			name:                       "feature disabled, mounter pod image supported",
			enableKernelParamsFileFlag: false,
			assumeGoodSidecarVersion:   true,
			unexpectedOptions:          []string{"enable-gcsfuse-kernel-params=true"},
		},
		{
			name:                       "feature disabled, mounter pod image not supported",
			enableKernelParamsFileFlag: false,
			assumeGoodSidecarVersion:   false,
			unexpectedOptions:          []string{"enable-gcsfuse-kernel-params=true"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testStagingPath, cleanupStaging := setupTestStagingPath(t)
			defer cleanupStaging()

			sharedMountOptions, mounterServer := setupSharedMountOptions(t, podUID)

			fc := clientset.NewFakeClientset()
			fc.CreatePod(clientset.FakePodConfig{
				Name:         podName,
				Namespace:    podNamespace,
				UID:          podUID,
				PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
				IsMounterPod: true,
			})

			fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})

			testEnv := initTestNodeServerWithCustomClientset(t, fc, false)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.mounter = fakeMounter

			ns.driver.config.FeatureOptions.EnableGCSFuseKernelParams = tc.enableKernelParamsFileFlag
			ns.driver.config.AssumeGoodSidecarVersion = tc.assumeGoodSidecarVersion
			ns.driver.config.FeatureOptions.SharedMountOptions = sharedMountOptions

			stageReq := newTestNodeStageVolumeRequest(testStagingPath, podName, podNamespace, nil)

			_, err := ns.NodeStageVolume(context.Background(), stageReq)
			if err != nil {
				t.Fatalf("NodeStageVolume failed: %v", err)
			}
			defer func() {
				if vs, ok := ns.volumeStateStore.Load(testStagingPath); ok && vs != nil {
					if vs.GCSFuseKernelMonitorState.CancelFunc != nil {
						vs.GCSFuseKernelMonitorState.CancelFunc()
					}
				}
			}()

			if mounterServer.req == nil {
				t.Fatalf("expected mounterServer.req to be non-nil, but got nil")
			}
			validateMountOptions(t, mounterServer.req.MountOptions, tc.expectedOptions, tc.unexpectedOptions)
		})
	}
}

func TestNodeStageVolumeHostNetwork(t *testing.T) {
	cases := []struct {
		name             string
		userSpecifiedIDP string
		expectedOptions  []string
	}{
		{
			name:             "mounter pod on host network with ksa opt-in and user-specified identity provider",
			userSpecifiedIDP: "https://container.googleapis.com/v1/projects/test/locations/test/clusters/test",
			expectedOptions: []string{
				"hnw-ksa=true",
				"token-server-identity-provider=https://container.googleapis.com/v1/projects/test/locations/test/clusters/test",
			},
		},
		{
			name:             "mounter pod on host network with ksa opt-in and default token manager identity provider",
			userSpecifiedIDP: "",
			expectedOptions: []string{
				"hnw-ksa=true",
				"token-server-identity-provider=fake.identity.provider",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nodeID := "test-node"
			volID := testVolumeID
			podNamespace := "test-ns"
			podName := createMounterPodName(nodeID, volID)
			podUID := types.UID(podName)

			testStagingPath, cleanupStaging := setupTestStagingPath(t)
			defer cleanupStaging()

			sharedMountOptions, mounterServer := setupSharedMountOptions(t, podUID)

			fc := clientset.NewFakeClientset()
			fc.CreatePod(clientset.FakePodConfig{
				Name:               podName,
				Namespace:          podNamespace,
				UID:                podUID,
				PodStatus:          &corev1.PodStatus{Phase: corev1.PodRunning},
				IsMounterPod:       true,
				HostNetworkEnabled: true,
			})
			fc.AddPodVolumes([]corev1.Volume{
				{Name: webhook.SidecarContainerSATokenVolumeName},
			})

			fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})

			testEnv := initTestNodeServerWithCustomClientset(t, fc, false)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.mounter = fakeMounter

			ns.driver.config.AssumeGoodSidecarVersion = true
			ns.driver.config.FeatureOptions.SharedMountOptions = sharedMountOptions

			extraVC := map[string]string{VolumeContextKeyHostNetworkPodKSA: "true"}
			if tc.userSpecifiedIDP != "" {
				extraVC[VolumeContextKeyIdentityProvider] = tc.userSpecifiedIDP
			}
			stageReq := newTestNodeStageVolumeRequest(testStagingPath, podName, podNamespace, extraVC)

			_, err := ns.NodeStageVolume(context.Background(), stageReq)
			if err != nil {
				t.Fatalf("NodeStageVolume failed: %v", err)
			}
			defer func() {
				if vs, ok := ns.volumeStateStore.Load(testStagingPath); ok && vs != nil {
					if vs.GCSFuseKernelMonitorState.CancelFunc != nil {
						vs.GCSFuseKernelMonitorState.CancelFunc()
					}
				}
			}()

			if mounterServer.req == nil {
				t.Fatalf("expected mounterServer.req to be non-nil, but got nil")
			}
			validateMountOptions(t, mounterServer.req.MountOptions, tc.expectedOptions, nil)
		})
	}
}

func TestNodeStageVolumeMachineTypeDefaulting(t *testing.T) {
	t.Parallel()

	nodeID := "test-node"
	volID := testVolumeID
	podNamespace := "test-ns"
	podName := createMounterPodName(nodeID, volID)
	podUID := types.UID(podName)
	expectedMachineType := "e2-medium" // default set by FakeClientset.CreateNode

	cases := []struct {
		name                     string
		assumeGoodSidecarVersion bool
		disableAutoconfig        bool
		expectFlagFileWritten    bool
	}{
		{
			name:                     "version check passes - flag file should be written with machine-type and disable-autoconfig",
			assumeGoodSidecarVersion: true,
			disableAutoconfig:        false,
			expectFlagFileWritten:    true,
		},
		{
			name:                     "version check passes, autoconfig disabled - flag file written with disable-autoconfig=true",
			assumeGoodSidecarVersion: true,
			disableAutoconfig:        true,
			expectFlagFileWritten:    true,
		},
		{
			name:                     "version check fails - flag file should not be written",
			assumeGoodSidecarVersion: false,
			disableAutoconfig:        false,
			expectFlagFileWritten:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			testStagingPath, cleanupStaging := setupTestStagingPath(t)
			defer cleanupStaging()

			sharedMountOptions, _ := setupSharedMountOptions(t, podUID)

			fc := clientset.NewFakeClientset()
			fc.CreatePod(clientset.FakePodConfig{
				Name:         podName,
				Namespace:    podNamespace,
				UID:          podUID,
				PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
				IsMounterPod: true,
			})

			testEnv := initTestNodeServerWithCustomClientset(t, fc, false)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.mounter = mount.NewFakeMounter([]mount.MountPoint{})
			ns.driver.config.AssumeGoodSidecarVersion = tc.assumeGoodSidecarVersion
			ns.driver.config.DisableAutoconfig = tc.disableAutoconfig
			ns.driver.config.FeatureOptions.SharedMountOptions = sharedMountOptions

			stageReq := newTestNodeStageVolumeRequest(testStagingPath, podName, podNamespace, nil)

			_, err := ns.NodeStageVolume(context.Background(), stageReq)
			if err != nil {
				t.Fatalf("NodeStageVolume failed: %v", err)
			}
			defer func() {
				if vs, ok := ns.volumeStateStore.Load(testStagingPath); ok && vs != nil {
					if vs.GCSFuseKernelMonitorState.CancelFunc != nil {
						vs.GCSFuseKernelMonitorState.CancelFunc()
					}
				}
			}()

			emptyDirPath := sharedMountOptions.EmptyDirBasePath(string(podUID))
			flagFilePath := filepath.Join(emptyDirPath, FlagFileForDefaultingPath)
			content, readErr := os.ReadFile(flagFilePath)

			if tc.expectFlagFileWritten {
				if readErr != nil {
					t.Fatalf("expected flags-for-defaulting file at %q, got error: %v", flagFilePath, readErr)
				}
				flags := ParseFlagMapFromFlagFile(string(content))
				if got := flags["machine-type"]; got != expectedMachineType {
					t.Errorf("flags[%q] = %q, want %q", "machine-type", got, expectedMachineType)
				}
				if got := flags["disable-autoconfig"]; got != strconv.FormatBool(tc.disableAutoconfig) {
					t.Errorf("flags[%q] = %q, want %q", "disable-autoconfig", got, strconv.FormatBool(tc.disableAutoconfig))
				}
			} else {
				if readErr == nil {
					t.Errorf("expected no flags-for-defaulting file to be written, but found one with content: %q", string(content))
				}
			}
		})
	}
}

func TestNodeStageVolumeWILabelCheck(t *testing.T) {
	t.Parallel()

	testStagingPath, cleanup := setupTestStagingPath(t)
	defer cleanup()

	nodeID := "test-node"
	volID := testVolumeID
	podNamespace := "test-ns"
	podName := createMounterPodName(nodeID, volID)
	podUID := types.UID(podName)

	sharedMountOptions, _ := setupSharedMountOptions(t, podUID)

	req := newTestNodeStageVolumeRequest(testStagingPath, podName, podNamespace, nil)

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
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeClientSet := &clientset.FakeClientset{}
			fakeClientSet.CreateNode(clientset.FakeNodeConfig{IsWorkloadIdentityEnabled: tc.workloadIdentityEnabledOnNode})
			fakeClientSet.CreatePod(clientset.FakePodConfig{
				Name:         podName,
				Namespace:    podNamespace,
				UID:          podUID,
				PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
				IsMounterPod: true,
			})
			testEnv := initTestNodeServerWithCustomClientset(t, fakeClientSet, tc.wiNodeLabelCheck)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.driver.config.FeatureOptions.SharedMountOptions = sharedMountOptions

			_, err := testEnv.ns.NodeStageVolume(context.TODO(), req)
			if tc.expectErr == nil && err != nil {
				t.Errorf("got error %q, expected error nil", err)
			}
			if tc.expectErr != nil && !errors.Is(err, tc.expectErr) {
				t.Errorf("got error %q, expected error %q", err, tc.expectErr)
			}
			if vs, ok := ns.volumeStateStore.Load(testStagingPath); ok && vs != nil {
				if vs.GCSFuseKernelMonitorState.CancelFunc != nil {
					vs.GCSFuseKernelMonitorState.CancelFunc()
				}
			}
		})
	}
}

func TestNodeStageVolumeElevateFuseMaxPagesLimit(t *testing.T) {
	nodeID := "test-node"
	volID := testVolumeID
	podNamespace := "test-ns"
	podName := createMounterPodName(nodeID, volID)
	podUID := types.UID(podName)

	pageSizeKB := max(int64(4), int64(os.Getpagesize()/util.KiB))

	testCases := []struct {
		name                 string
		initialLimit         int64
		mountOptions         string
		supportSysFsFile     bool
		expectedDuringMount  int64
		expectedRevertedVal  int64
		expectNodeStageError bool
	}{
		{
			name:                "should elevate to custom limit and restore when kernel reader is enabled and custom limit is specified",
			initialLimit:        256,
			mountOptions:        "enable-kernel-reader,node_fuse_max_request_limit_kb=8192",
			supportSysFsFile:    true,
			expectedDuringMount: 8192 / pageSizeKB,
			expectedRevertedVal: 256,
		},
		{
			name:                "should elevate to default limit and restore when kernel reader is enabled and limit option is not specified",
			initialLimit:        256,
			mountOptions:        "enable-kernel-reader",
			supportSysFsFile:    true,
			expectedDuringMount: 16384 / pageSizeKB,
			expectedRevertedVal: 256,
		},
		{
			name:                "should not elevate fuse max_pages_limit when kernel reader is disabled",
			initialLimit:        256,
			mountOptions:        "enable-kernel-reader=false,node_fuse_max_request_limit_kb=16384",
			supportSysFsFile:    true,
			expectedDuringMount: 256,
			expectedRevertedVal: 256,
		},
		{
			name:                "should not elevate when initial limit on host is already higher than requested target",
			initialLimit:        8192,
			mountOptions:        "enable-kernel-reader,node_fuse_max_request_limit_kb=16384",
			supportSysFsFile:    true,
			expectedDuringMount: 8192,
			expectedRevertedVal: 8192,
		},
		{
			name:                "should succeed when fuse max_pages_limit sysfs file is not present on host",
			initialLimit:        256,
			mountOptions:        "enable-kernel-reader,node_fuse_max_request_limit_kb=16384",
			supportSysFsFile:    false,
			expectedDuringMount: 0,
			expectedRevertedVal: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			origPath := util.ProcSysFsFuseMaxPagesLimitPath
			t.Cleanup(func() {
				util.ProcSysFsFuseMaxPagesLimitPath = origPath
			})

			var tempFile string
			if tc.supportSysFsFile {
				tempFile = filepath.Join(tempDir, "max_pages_limit")
				if err := os.WriteFile(tempFile, []byte(strconv.FormatInt(tc.initialLimit, 10)+"\n"), 0o644); err != nil {
					t.Fatalf("failed to write initial max_pages_limit: %v", err)
				}
				util.ProcSysFsFuseMaxPagesLimitPath = tempFile
			} else {
				util.ProcSysFsFuseMaxPagesLimitPath = filepath.Join(tempDir, "non_existent_file")
			}

			sharedMountOptions, mounterServer := setupSharedMountOptions(t, podUID)

			var observedDuringMount int64
			mounterServer.mountFunc = func(req *mounter.MountRequest) error {
				if tc.supportSysFsFile {
					val, err := util.ReadFuseMaxPagesLimit()
					if err != nil {
						t.Errorf("failed to read max_pages_limit during mount: %v", err)
					}
					observedDuringMount = val
				}
				return nil
			}

			fakeClientSet := &clientset.FakeClientset{}
			fakeClientSet.CreateNode(clientset.FakeNodeConfig{IsWorkloadIdentityEnabled: true})
			fakeClientSet.CreatePod(clientset.FakePodConfig{
				Name:         podName,
				Namespace:    podNamespace,
				UID:          podUID,
				PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
				IsMounterPod: true,
			})

			testEnv := initTestNodeServerWithCustomClientset(t, fakeClientSet, false)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("Failed to cast NodeServer to *nodeServer")
			}
			ns.driver.config.FeatureOptions.SharedMountOptions = sharedMountOptions

			var extraVolContext map[string]string
			if tc.mountOptions != "" {
				extraVolContext = map[string]string{
					"mountOptions": tc.mountOptions,
				}
			}
			stagingPath, cleanupStaging := setupTestStagingPath(t)
			defer cleanupStaging()

			req := newTestNodeStageVolumeRequest(stagingPath, podName, podNamespace, extraVolContext)

			_, err := ns.NodeStageVolume(context.Background(), req)
			if tc.expectNodeStageError && err == nil {
				t.Fatalf("expected NodeStageVolume error, got nil")
			}
			if !tc.expectNodeStageError && err != nil {
				t.Fatalf("NodeStageVolume failed: %v", err)
			}
			defer func() {
				if vs, ok := ns.volumeStateStore.Load(stagingPath); ok && vs != nil {
					if vs.GCSFuseKernelMonitorState.CancelFunc != nil {
						vs.GCSFuseKernelMonitorState.CancelFunc()
					}
				}
			}()

			if tc.supportSysFsFile {
				if observedDuringMount != tc.expectedDuringMount {
					t.Errorf("expected max_pages_limit during mount to be %d, got %d", tc.expectedDuringMount, observedDuringMount)
				}
				finalVal, err := util.ReadFuseMaxPagesLimit()
				if err != nil {
					t.Fatalf("failed to read final max_pages_limit: %v", err)
				}
				if finalVal != tc.expectedRevertedVal {
					t.Errorf("expected final max_pages_limit to be reverted to %d, got %d", tc.expectedRevertedVal, finalVal)
				}
			}
		})
	}
}

func TestAppendCloudProfilerOptions(t *testing.T) {
	t.Parallel()
	fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})
	driver := initTestDriver(t, fakeMounter, clientset.NewFakeClientset())
	ns := newNodeServer(driver, fakeMounter).(*nodeServer)

	testCases := []struct {
		name                string
		mounterImage        string
		enableCloudProfiler bool
		podName             string
		podUID              string
		mountOptions        []string
		expectedOptions     []string
	}{
		{
			name:                "podName is empty - should return options unchanged",
			mounterImage:        "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.23.7-gke.0",
			enableCloudProfiler: true,
			podName:             "",
			podUID:              "test-uid",
			mountOptions:        []string{"debug_gcs", "ro"},
			expectedOptions:     []string{"debug_gcs", "ro"},
		},
		{
			name:                "podUID is empty - should return options unchanged",
			mounterImage:        "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.23.7-gke.0",
			enableCloudProfiler: true,
			podName:             "test-pod",
			podUID:              "",
			mountOptions:        []string{"debug_gcs", "ro"},
			expectedOptions:     []string{"debug_gcs", "ro"},
		},
		{
			name:                "enableCloudProfiler is false - should return options unchanged",
			mounterImage:        "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.23.7-gke.0",
			enableCloudProfiler: false,
			podName:             "test-pod",
			podUID:              "test-uid",
			mountOptions:        []string{"debug_gcs", "ro"},
			expectedOptions:     []string{"debug_gcs", "ro"},
		},
		{
			name:                "unsupported sidecar version - should return options unchanged",
			mounterImage:        "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.23.6-gke.0",
			enableCloudProfiler: true,
			podName:             "test-pod",
			podUID:              "test-uid",
			mountOptions:        []string{"debug_gcs", "ro"},
			expectedOptions:     []string{"debug_gcs", "ro"},
		},
		{
			name:                "valid inputs and supported sidecar - should append cloud profiler options",
			mounterImage:        "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.23.7-gke.0",
			enableCloudProfiler: true,
			podName:             "test-pod",
			podUID:              "test-uid",
			mountOptions:        []string{"debug_gcs", "ro"},
			expectedOptions: []string{
				"debug_gcs",
				util.EnableCloudProfilerForSidecarConst + "=true",
				util.PodNameConst + "=test-pod",
				util.PodUIDConst + "=test-uid",
				"ro",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := ns.appendCloudProfilerOptions(tc.mounterImage, tc.enableCloudProfiler, tc.podName, tc.podUID, tc.mountOptions)
			if !reflect.DeepEqual(got, tc.expectedOptions) {
				t.Errorf("appendCloudProfilerOptions() = %v, want %v", got, tc.expectedOptions)
			}
		})
	}
}

func TestNodeStageVolumeCleanupStagingPathOnFailure(t *testing.T) {
	t.Parallel()

	stagingPath, cleanup := setupTestStagingPath(t)
	defer cleanup()

	nodeID := "test-node"
	volID := testVolumeID
	podName := createMounterPodName(nodeID, volID)

	// Simulate an error in executeNodeStageVolume by simulating a non-existent mounter pod.
	fakeClientset := clientset.NewFakeClientset()
	fakeClientset.GetPodErr = apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, podName)

	// Pretend the path is mounted initially on the fake mounter.
	fakeMounter := mount.NewFakeMounter([]mount.MountPoint{
		{Path: stagingPath, Device: "fuse"},
	})

	testEnv := initTestNodeServerWithCustomClientset(t, fakeClientset, false /*wiNodeLabelCheck*/)
	ns, ok := testEnv.ns.(*nodeServer)
	if !ok {
		t.Fatalf("Failed to cast NodeServer to *nodeServer")
	}
	ns.mounter = fakeMounter

	req := newTestNodeStageVolumeRequest(stagingPath, podName, "test-ns", nil)

	// Call NodeStageVolume, which should fail due to missing mounter pod.
	_, err := ns.NodeStageVolume(context.Background(), req)
	if err == nil {
		t.Fatal("Expected NodeStageVolume to fail, but it returned success")
	}

	// Verify that the fake mounter processed the Unmount call.
	if len(fakeMounter.MountPoints) > 0 {
		for _, mp := range fakeMounter.MountPoints {
			if mp.Path == stagingPath {
				t.Errorf("Expected staging path %q to be unmounted in fake mounter, but it is still mounted", stagingPath)
			}
		}
	}

	// Verify that the directory was physically removed by mount.CleanupMountPoint to prevent leakage.
	if _, err := os.Stat(stagingPath); !os.IsNotExist(err) {
		t.Errorf("Expected staging path directory %q to be deleted to prevent leakage, but it still exists", stagingPath)
	}
}

func TestNodeStageVolumeMounterPodOOM(t *testing.T) {
	t.Parallel()

	stagingPath, cleanup := setupTestStagingPath(t)
	defer cleanup()
	nodeID := "test-node"
	volID := testVolumeID
	podName := createMounterPodName(nodeID, volID)

	kubeletDir := t.TempDir()
	mounterSocketDirValid := filepath.Join(kubeletDir, "pods", podName, "volumes", "kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
	if err := os.MkdirAll(mounterSocketDirValid, 0755); err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	validSocketFile := filepath.Join(mounterSocketDirValid, MounterPodSocketFile)

	if f, err := os.Create(validSocketFile); err != nil {
		t.Fatalf("failed to create socket file: %v", err)
	} else {
		f.Close()
	}

	fakeClientset := clientset.NewFakeClientset()
	fakeClientset.CreateNode(clientset.FakeNodeConfig{
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("16Gi"),
			},
		},
	})
	fakeClientset.CreatePod(clientset.FakePodConfig{
		Name:         podName,
		Namespace:    "test-ns",
		UID:          types.UID(podName),
		IsMounterPod: true,
		PodStatus: &corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: util.MounterPodNamePrefix,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 137,
							Reason:   "OOMKilled",
						},
					},
				},
			},
		},
	})

	testEnv := initTestNodeServerWithCustomClientset(t, fakeClientset, false)
	ns, ok := testEnv.ns.(*nodeServer)
	if !ok {
		t.Fatalf("Failed to cast NodeServer to *nodeServer")
	}
	ns.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath = func(uid string) string {
		return filepath.Join(kubeletDir, "pods", uid, "volumes", "kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
	}

	req := newTestNodeStageVolumeRequest(stagingPath, podName, "test-ns", nil)
	_, err := ns.NodeStageVolume(context.Background(), req)
	if err == nil {
		t.Fatal("Expected NodeStageVolume to fail with OOM error, got nil")
	}
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.ResourceExhausted {
		t.Fatalf("Expected error code ResourceExhausted, got %v (err: %v)", st.Code(), err)
	}
}

type fakeFailingMounter struct {
	*mount.FakeMounter

	mountErr error
}

func (f *fakeFailingMounter) Mount(source, target, fstype string, options []string) error {
	if f.mountErr != nil {
		return f.mountErr
	}
	return f.FakeMounter.Mount(source, target, fstype, options)
}

func TestNodePublishVolumeEnableHWgro(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                string
		enableGrpcByDefault bool
		enableHWgro         bool
		disableHWGRO        string
		machineType         string
		kubeletVersion      string
		enableHWgroErr      error
		mountErr            error
		alreadyMounted      bool
		wantErr             bool
		wantHWgroCalls      int
	}{
		{
			name:                "enables HWgro on supported TPU v6e node when both flags are enabled",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      1,
		},
		{
			name:                "skips HWgro when disableHWGRO volume attribute is true",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			disableHWGRO:        "true",
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on republish when disableHWGRO volume attribute is true",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			disableHWGRO:        "true",
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			alreadyMounted:      true,
			wantHWgroCalls:      0,
		},
		{
			name:                "enables HWgro when disableHWGRO volume attribute is false",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			disableHWGRO:        "false",
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      1,
		},
		{
			name:                "returns error when disableHWGRO volume attribute is invalid bool",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			disableHWGRO:        "invalid-bool",
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantErr:             true,
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on TPU v6e node with older skewed GKE nodepool version",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1551999",
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on TPU v6e node with missing GKE nodepool version",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "",
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on TPU v6e node with unparseable GKE nodepool version",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "not-a-semver",
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro when enableHWgro is false",
			enableGrpcByDefault: true,
			enableHWgro:         false,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on non-v6e machine type",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "n2-standard-8",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      0,
		},
		{
			name:                "HWgro error is logged and does not fail NodePublishVolume",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			enableHWgroErr:      errors.New("mock ethtool error"),
			wantHWgroCalls:      1,
		},
		{
			name:                "already mounted targetPath triggers HWgro on republish when not yet done",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			alreadyMounted:      true,
			wantHWgroCalls:      1,
		},
		{
			name:                "does not enable HWgro when mount fails",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			mountErr:            errors.New("mock mount failure"),
			wantErr:             true,
			wantHWgroCalls:      0,
		},
		{
			name:                "enables HWgro on supported TPU v6e node even when enableGrpcByDefault is false",
			enableGrpcByDefault: false,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      1,
		},
		{
			name:                "skips HWgro on unsupported TPU v6e node when enableGrpcByDefault is false",
			enableGrpcByDefault: false,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1551999",
			wantHWgroCalls:      0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			targetPath, cleanup := setupTestTargetPath(t)
			t.Cleanup(cleanup)

			fc := clientset.NewFakeClientset()
			fc.CreateNode(clientset.FakeNodeConfig{
				IsWorkloadIdentityEnabled: true,
				MachineType:               tc.machineType,
				KubeletVersion:            tc.kubeletVersion,
			})
			if tc.alreadyMounted {
				fc.CreatePod(clientset.FakePodConfig{
					Name:         "test-pod",
					Namespace:    "test-ns",
					PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
					IsMounterPod: false,
				})
			}

			var mountPoints []mount.MountPoint
			if tc.alreadyMounted {
				mountPoints = []mount.MountPoint{{Device: testVolumeID, Path: targetPath, Type: FuseMountType}}
			}
			fakeMounter := mount.NewFakeMounter(mountPoints)
			var mounterIface mount.Interface = fakeMounter
			if tc.mountErr != nil {
				mounterIface = &fakeFailingMounter{FakeMounter: fakeMounter, mountErr: tc.mountErr}
			}

			driver := initTestDriver(t, fakeMounter, fc)
			s, _ := driver.config.StorageServiceManager.SetupService(t.Context(), nil, "")
			if _, err := s.CreateBucket(t.Context(), &storage.ServiceBucket{Name: testVolumeID}); err != nil {
				t.Fatalf("failed to create the fake bucket: %v", err)
			}

			driver.config.FeatureOptions.EnableGrpcByDefault = tc.enableGrpcByDefault
			driver.config.FeatureOptions.EnableHWgro = tc.enableHWgro
			driver.config.AssumeGoodSidecarVersion = true
			ns := newNodeServer(driver, mounterIface).(*nodeServer)

			nwMgr := driver.config.NetworkManager.(*fakeNetworkManager)
			nwMgr.enableHWgroFunc = func() error { return tc.enableHWgroErr }

			volContext := map[string]string{
				VolumeContextKeyPodName:      "test-pod",
				VolumeContextKeyPodNamespace: "test-ns",
			}
			if tc.disableHWGRO != "" {
				volContext[VolumeContextKeyDisableHWGRO] = tc.disableHWGRO
			}
			req := &csi.NodePublishVolumeRequest{
				VolumeId:         testVolumeID,
				TargetPath:       targetPath,
				VolumeCapability: testVolumeCapability,
				VolumeContext:    volContext,
			}

			_, err := ns.NodePublishVolume(t.Context(), req)
			ns.enableHWgroWg.Wait()

			if (err != nil) != tc.wantErr {
				t.Fatalf("NodePublishVolume error = %v, wantErr %v", err, tc.wantErr)
			}
			if got := nwMgr.getEnableHWgroCalls(); got != tc.wantHWgroCalls {
				t.Errorf("enableHWgroCalls = %d, want %d", got, tc.wantHWgroCalls)
			}
		})
	}
}

func TestNodeStageVolumeEnableHWgro(t *testing.T) {
	t.Parallel()

	nodeID := "test-node"
	volID := testVolumeID
	podNamespace := "test-ns"
	podName := createMounterPodName(nodeID, volID)
	podUID := types.UID(podName)

	testCases := []struct {
		name                string
		enableGrpcByDefault bool
		enableHWgro         bool
		disableHWGRO        string
		machineType         string
		kubeletVersion      string
		enableHWgroErr      error
		mountErr            error
		alreadyMounted      bool
		wantErr             bool
		wantHWgroCalls      int
	}{
		{
			name:                "enables HWgro on supported TPU v6e node when both flags are enabled",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      1,
		},
		{
			name:                "skips HWgro when disableHWGRO volume attribute is true",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			disableHWGRO:        "true",
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on restage when disableHWGRO volume attribute is true",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			disableHWGRO:        "true",
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			alreadyMounted:      true,
			wantHWgroCalls:      0,
		},
		{
			name:                "enables HWgro when disableHWGRO volume attribute is false",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			disableHWGRO:        "false",
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      1,
		},
		{
			name:                "returns error when disableHWGRO volume attribute is invalid bool",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			disableHWGRO:        "invalid-bool",
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantErr:             true,
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on TPU v6e node with older skewed GKE nodepool version",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1551999",
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on TPU v6e node with missing GKE nodepool version",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "",
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on TPU v6e node with unparseable GKE nodepool version",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "not-a-semver",
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro when enableHWgro is false",
			enableGrpcByDefault: true,
			enableHWgro:         false,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      0,
		},
		{
			name:                "HWgro error is logged and does not fail NodeStageVolume",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			enableHWgroErr:      errors.New("mock ethtool error"),
			wantHWgroCalls:      1,
		},
		{
			name:                "already mounted stagingPath triggers HWgro on restage when not yet done",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			alreadyMounted:      true,
			wantHWgroCalls:      1,
		},
		{
			name:                "does not enable HWgro when shared mount fails",
			enableGrpcByDefault: true,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			mountErr:            errors.New("mock shared mount failure"),
			wantErr:             true,
			wantHWgroCalls:      0,
		},
		{
			name:                "enables HWgro on supported TPU v6e node even when enableGrpcByDefault is false",
			enableGrpcByDefault: false,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      1,
		},
		{
			name:                "skips HWgro on unsupported TPU v6e node when enableGrpcByDefault is false",
			enableGrpcByDefault: false,
			enableHWgro:         true,
			machineType:         "ct6e-standard-4t",
			kubeletVersion:      "v1.37.1-gke.1551999",
			wantHWgroCalls:      0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stagingPath, cleanupStaging := setupTestStagingPath(t)
			t.Cleanup(cleanupStaging)

			sharedMountOptions, mounterServer := setupSharedMountOptions(t, podUID)
			if tc.mountErr != nil {
				mounterServer.mountFunc = func(_ *mounter.MountRequest) error { return tc.mountErr }
			}

			fc := clientset.NewFakeClientset()
			fc.CreateNode(clientset.FakeNodeConfig{
				IsWorkloadIdentityEnabled: true,
				MachineType:               tc.machineType,
				KubeletVersion:            tc.kubeletVersion,
			})
			fc.CreatePod(clientset.FakePodConfig{
				Name:         podName,
				Namespace:    podNamespace,
				UID:          podUID,
				PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
				IsMounterPod: true,
			})

			var mountPoints []mount.MountPoint
			if tc.alreadyMounted {
				mountPoints = []mount.MountPoint{{Device: testVolumeID, Path: stagingPath, Type: FuseMountType}}
			}
			testEnv := initTestNodeServerWithCustomClientset(t, fc, false)
			ns := testEnv.ns.(*nodeServer)
			ns.mounter = mount.NewFakeMounter(mountPoints)
			ns.driver.config.FeatureOptions.EnableGrpcByDefault = tc.enableGrpcByDefault
			ns.driver.config.FeatureOptions.EnableHWgro = tc.enableHWgro
			ns.driver.config.AssumeGoodSidecarVersion = true
			ns.driver.config.FeatureOptions.SharedMountOptions = sharedMountOptions
			testEnv.nwMgr.enableHWgroFunc = func() error { return tc.enableHWgroErr }

			var extraVolContext map[string]string
			if tc.disableHWGRO != "" {
				extraVolContext = map[string]string{
					VolumeContextKeyDisableHWGRO: tc.disableHWGRO,
				}
			}
			stageReq := newTestNodeStageVolumeRequest(stagingPath, podName, podNamespace, extraVolContext)
			_, err := ns.NodeStageVolume(t.Context(), stageReq)
			ns.enableHWgroWg.Wait()

			if (err != nil) != tc.wantErr {
				t.Fatalf("NodeStageVolume error = %v, wantErr %v", err, tc.wantErr)
			}
			if got := testEnv.nwMgr.getEnableHWgroCalls(); got != tc.wantHWgroCalls {
				t.Errorf("enableHWgroCalls = %d, want %d", got, tc.wantHWgroCalls)
			}
		})
	}
}

func TestNodePublishVolumeForSharedMountEnableHWgro(t *testing.T) {
	t.Parallel()

	nodeID := "test-node"
	volID := testVolumeID
	podNamespace := "test-ns"
	podName := createMounterPodName(nodeID, volID)
	podUID := types.UID(podName)

	testCases := []struct {
		name                string
		enableGrpcByDefault bool
		disableHWGRO        string
		profilesEnabled     bool
		profilesV2          bool
		storageClassName    string
		getPVErr            error
		skipPVAnnotations   bool
		scParameters        map[string]string
		kubeletVersion      string
		targetPathMounted   bool
		wantErr             bool
		wantHWgroCalls      int
	}{
		{
			name:                "enables HWgro on shared mount publish when not yet done",
			enableGrpcByDefault: true,
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   false,
			wantHWgroCalls:      1,
		},
		{
			name:                "skips HWgro on shared mount publish when disableHWGRO is true",
			enableGrpcByDefault: true,
			disableHWGRO:        "true",
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   false,
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on shared mount publish when profile StorageClass has disableHWGRO true",
			enableGrpcByDefault: true,
			profilesEnabled:     true,
			scParameters:        map[string]string{"disableHWGRO": "true"},
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   false,
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on shared mount publish when profile StorageClass has disableHWGRO true even if PV scanner annotations are missing",
			enableGrpcByDefault: true,
			profilesEnabled:     true,
			skipPVAnnotations:   true,
			scParameters:        map[string]string{"disableHWGRO": "true"},
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   false,
			wantErr:             false,
			wantHWgroCalls:      0,
		},
		{
			name:                "enables HWgro on shared mount publish when profile PV is missing scanner annotations and StorageClass does not disable HWgro",
			enableGrpcByDefault: true,
			profilesEnabled:     true,
			skipPVAnnotations:   true,
			scParameters:        map[string]string{},
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   false,
			wantErr:             false,
			wantHWgroCalls:      1,
		},
		{
			name:                "enables HWgro on shared mount publish when volumeContext disableHWGRO false overrides StorageClass disableHWGRO true",
			enableGrpcByDefault: true,
			disableHWGRO:        "false",
			profilesEnabled:     true,
			scParameters:        map[string]string{"disableHWGRO": "true"},
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   false,
			wantErr:             false,
			wantHWgroCalls:      1,
		},
		{
			name:                "skips HWgro on shared mount republish when disableHWGRO is true",
			enableGrpcByDefault: true,
			disableHWGRO:        "true",
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   true,
			wantHWgroCalls:      0,
		},
		{
			name:                "enables HWgro on shared mount publish when disableHWGRO is false",
			enableGrpcByDefault: true,
			disableHWGRO:        "false",
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   false,
			wantHWgroCalls:      1,
		},
		{
			name:                "returns error on shared mount publish when disableHWGRO is invalid bool",
			enableGrpcByDefault: true,
			disableHWGRO:        "invalid-bool",
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   false,
			wantErr:             true,
			wantHWgroCalls:      0,
		},
		{
			name:                "enables HWgro on shared mount republish (targetPath already mounted) when not yet done",
			enableGrpcByDefault: true,
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   true,
			wantHWgroCalls:      1,
		},
		{
			name:                "enables HWgro on shared mount publish when enableGrpcByDefault is false on supported TPU v6e",
			enableGrpcByDefault: false,
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   false,
			wantHWgroCalls:      1,
		},
		{
			name:                "enables HWgro on shared mount republish when enableGrpcByDefault is false on supported TPU v6e",
			enableGrpcByDefault: false,
			kubeletVersion:      "v1.37.1-gke.1552000",
			targetPathMounted:   true,
			wantHWgroCalls:      1,
		},
		{
			name:                "skips HWgro on shared mount publish when GKE nodepool version is unsupported",
			enableGrpcByDefault: false,
			kubeletVersion:      "v1.37.1-gke.1551999",
			targetPathMounted:   false,
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on shared mount publish under V2 using storageClassName from VolumeContext without GetPV",
			enableGrpcByDefault: true,
			profilesEnabled:     true,
			profilesV2:          true,
			storageClassName:    "test-sc",
			getPVErr:            errors.New("unexpected GetPV call"),
			scParameters:        map[string]string{"disableHWGRO": "true"},
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      0,
		},
		{
			name:                "skips HWgro on shared mount publish under V2 by falling back to GetPV when storageClassName is absent from VolumeContext",
			enableGrpcByDefault: true,
			profilesEnabled:     true,
			profilesV2:          true,
			skipPVAnnotations:   true,
			scParameters:        map[string]string{"disableHWGRO": "true"},
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      0,
		},
		{
			name:                "enables HWgro on shared mount publish under V1 when storageClassName is only in VolumeContext and PV is absent",
			enableGrpcByDefault: true,
			profilesEnabled:     true,
			storageClassName:    "test-sc",
			getPVErr:            apierrors.NewNotFound(corev1.Resource("persistentvolumes"), "node-publish"),
			scParameters:        map[string]string{"disableHWGRO": "true"},
			kubeletVersion:      "v1.37.1-gke.1552000",
			wantHWgroCalls:      1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			targetPath, cleanupTarget := setupTestTargetPath(t)
			t.Cleanup(cleanupTarget)
			stagingPath, cleanupStaging := setupTestStagingPath(t)
			t.Cleanup(cleanupStaging)

			fc := clientset.NewFakeClientset()
			fc.CreateNode(clientset.FakeNodeConfig{
				IsWorkloadIdentityEnabled: true,
				MachineType:               "ct6e-standard-4t",
				KubeletVersion:            tc.kubeletVersion,
			})
			fc.CreatePod(clientset.FakePodConfig{
				Name:         podName,
				Namespace:    podNamespace,
				UID:          podUID,
				PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
				IsMounterPod: true,
			})
			if tc.profilesEnabled {
				var pvAnnotations map[string]string
				if !tc.skipPVAnnotations {
					pvAnnotations = map[string]string{
						"gke-gcsfuse/bucket-scan-num-objects":      "1000",
						"gke-gcsfuse/bucket-scan-total-size-bytes": "1000000",
						"gke-gcsfuse/bucket-scan-location-type":    "regional",
					}
				}
				fc.CreatePV(clientset.FakePVConfig{
					Name:         "node-publish",
					VolumeHandle: volID,
					SCName:       "test-sc",
					Annotations:  pvAnnotations,
				})
				fc.CreateSC(clientset.FakeSCConfig{
					Name: "test-sc",
					Labels: map[string]string{
						"gke-gcsfuse/profile": "true",
					},
					Parameters: tc.scParameters,
				})
			}
			fc.GetPVErr = tc.getPVErr

			testEnv := initTestNodeServerWithCustomClientset(t, fc, false)
			ns := testEnv.ns.(*nodeServer)
			tempDir := t.TempDir()
			ns.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath = func(uid string) string {
				return filepath.Join(tempDir, uid)
			}
			ns.driver.config.FeatureOptions.EnableGrpcByDefault = tc.enableGrpcByDefault
			ns.driver.config.FeatureOptions.EnableHWgro = true
			ns.driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled = tc.profilesEnabled
			ns.driver.config.FeatureOptions.FeatureGCSFuseProfiles.EnableProfilesV2 = tc.profilesV2
			ns.driver.config.AssumeGoodSidecarVersion = true

			mountPoints := []mount.MountPoint{{Device: volID, Path: stagingPath, Type: FuseMountType}}
			if tc.targetPathMounted {
				mountPoints = append(mountPoints, mount.MountPoint{Device: volID, Path: targetPath, Type: FuseMountType})
			}
			testEnv.fm.MountPoints = mountPoints

			volContext := map[string]string{
				VolumeContextSharedNodeMount: "true",
			}
			if tc.disableHWGRO != "" {
				volContext[VolumeContextKeyDisableHWGRO] = tc.disableHWGRO
			}
			if tc.storageClassName != "" {
				volContext[webhook.GcsfuseStorageClassNameVolumeAttribute] = tc.storageClassName
			}
			req := &csi.NodePublishVolumeRequest{
				VolumeId:          volID,
				VolumeCapability:  testVolumeCapability,
				TargetPath:        targetPath,
				StagingTargetPath: stagingPath,
				VolumeContext:     volContext,
				PublishContext: map[string]string{
					PublishContextKeyMounterPodName:      podName,
					PublishContextKeyMounterPodNamespace: podNamespace,
				},
			}

			_, err := ns.NodePublishVolume(t.Context(), req)
			ns.enableHWgroWg.Wait()

			if (err != nil) != tc.wantErr {
				t.Fatalf("NodePublishVolume error = %v, wantErr %v", err, tc.wantErr)
			}

			if got := testEnv.nwMgr.getEnableHWgroCalls(); got != tc.wantHWgroCalls {
				t.Errorf("enableHWgroCalls = %d, want %d", got, tc.wantHWgroCalls)
			}
		})
	}
}

func TestEnableHWgroIfApplicable(t *testing.T) {
	t.Parallel()

	newNode := func(machineType, kubeletVersion string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "test-node",
				Labels: map[string]string{clientset.MachineTypeKey: machineType},
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{KubeletVersion: kubeletVersion},
			},
		}
	}
	validNode := newNode("ct6e-standard-4t", "v1.37.1-gke.1552000")
	supportedImage := "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1000.0.0-gke.0"
	unsupportedImage := "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.20.0-gke.0"

	testCases := []struct {
		name         string
		features     *GCSDriverFeatureOptions
		node         *corev1.Node
		mounterImage string
		disableHWGRO bool
		nilNwMgr     bool
		wantCalls    int
	}{
		{
			name:         "enables HWgro when all conditions are met on ct6e-standard-4t",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true, EnableHWgro: true},
			node:         validNode,
			mounterImage: supportedImage,
			wantCalls:    1,
		},
		{
			name:         "skips when disableHWGRO is true",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true, EnableHWgro: true},
			node:         validNode,
			mounterImage: supportedImage,
			disableHWGRO: true,
			wantCalls:    0,
		},
		{
			name:         "skips when EnableHWgro is false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true, EnableHWgro: false},
			node:         validNode,
			mounterImage: supportedImage,
			wantCalls:    0,
		},
		{
			name:         "enables HWgro on supported ct6e-standard-4t even when EnableGrpcByDefault is false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: false, EnableHWgro: true},
			node:         validNode,
			mounterImage: supportedImage,
			wantCalls:    1,
		},
		{
			name:         "skips when EnableGrpcByDefault is false and GKE nodepool version is unsupported",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: false, EnableHWgro: true},
			node:         newNode("ct6e-standard-4t", "v1.37.1-gke.1551999"),
			mounterImage: supportedImage,
			wantCalls:    0,
		},
		{
			name:         "skips when FeatureOptions is nil",
			features:     nil,
			node:         validNode,
			mounterImage: supportedImage,
			wantCalls:    0,
		},
		{
			name:         "skips on non-TPU v6e machine type",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true, EnableHWgro: true},
			node:         newNode("n2-standard-8", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			wantCalls:    0,
		},
		{
			name:         "skips when GKE nodepool version is unsupported",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true, EnableHWgro: true},
			node:         newNode("ct6e-standard-4t", "v1.37.1-gke.1551999"),
			mounterImage: supportedImage,
			wantCalls:    0,
		},
		{
			name:         "skips when sidecar version is unsupported",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true, EnableHWgro: true},
			node:         validNode,
			mounterImage: unsupportedImage,
			wantCalls:    0,
		},
		{
			name:         "skips when network manager is nil",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true, EnableHWgro: true},
			node:         validNode,
			mounterImage: supportedImage,
			nilNwMgr:     true,
			wantCalls:    0,
		},
		{
			name:         "skips when node is nil",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true, EnableHWgro: true},
			node:         nil,
			mounterImage: supportedImage,
			wantCalls:    0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			nwMgr := &fakeNetworkManager{}
			var mgr NetworkManager = nwMgr
			if tc.nilNwMgr {
				mgr = nil
			}
			ns := &nodeServer{
				driver: &GCSDriver{config: &GCSDriverConfig{FeatureOptions: tc.features}},
				nwMgr:  mgr,
			}

			ns.enableHWgroIfApplicable(tc.node, tc.mounterImage, tc.disableHWGRO)
			ns.enableHWgroWg.Wait()

			if got := nwMgr.getEnableHWgroCalls(); got != tc.wantCalls {
				t.Errorf("enableHWgroCalls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestEnableHWgroIfApplicableConcurrencyAndRetry(t *testing.T) {
	t.Parallel()

	validNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test-node",
			Labels: map[string]string{clientset.MachineTypeKey: "ct6e-standard-4t"},
		},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.37.1-gke.1552000"},
		},
	}
	supportedImage := "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1000.0.0-gke.0"

	started := make(chan struct{})
	release := make(chan struct{})
	var attempt atomic.Int32
	nwMgr := &fakeNetworkManager{
		enableHWgroFunc: func() error {
			if attempt.Add(1) == 1 {
				close(started)
				<-release
				return errors.New("transient EBUSY")
			}
			return nil
		},
	}
	ns := &nodeServer{
		driver: &GCSDriver{
			config: &GCSDriverConfig{
				FeatureOptions: &GCSDriverFeatureOptions{EnableGrpcByDefault: true, EnableHWgro: true},
			},
		},
		nwMgr: nwMgr,
	}

	// First attempt starts in background; concurrent call while in-flight is skipped.
	ns.enableHWgroIfApplicable(validNode, supportedImage, false)
	<-started
	ns.enableHWgroIfApplicable(validNode, supportedImage, false)
	close(release)
	ns.enableHWgroWg.Wait()

	if got := nwMgr.getEnableHWgroCalls(); got != 1 {
		t.Fatalf("enableHWgroCalls after in-flight failure = %d, want 1", got)
	}

	// Next call retries and succeeds; third call is a latched no-op.
	ns.enableHWgroIfApplicable(validNode, supportedImage, false)
	ns.enableHWgroWg.Wait()
	ns.enableHWgroIfApplicable(validNode, supportedImage, false)
	ns.enableHWgroWg.Wait()

	if got := nwMgr.getEnableHWgroCalls(); got != 2 {
		t.Errorf("enableHWgroCalls after retry and latch = %d, want 2", got)
	}
}

func TestIsNodeSupportedForGrpcByDefault(t *testing.T) {
	t.Parallel()

	newNode := func(machineType, kubeletVersion string) *corev1.Node {
		var labels map[string]string
		if machineType != "" {
			labels = map[string]string{clientset.MachineTypeKey: machineType}
		}
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "test-node",
				Labels: labels,
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					KubeletVersion: kubeletVersion,
				},
			},
		}
	}

	testCases := []struct {
		name string
		node *corev1.Node
		want bool
	}{
		{
			name: "node is nil returns false",
			node: nil,
			want: false,
		},
		{
			name: "node missing machine-type label returns false",
			node: newNode("", "v1.37.1-gke.1552000"),
			want: false,
		},
		{
			name: "non-TPU v6e machine type with empty kubelet version returns true",
			node: newNode("n2-standard-8", ""),
			want: true,
		},
		{
			name: "other TPU generation (v5e) returns true",
			node: newNode("ct5lp-hightpu-4t", "v1.34.0-gke.1000"),
			want: true,
		},
		{
			name: "TPU v6e machine type with supported kubelet version returns true",
			node: newNode("ct6e-standard-4t", "v1.37.1-gke.1552000"),
			want: true,
		},
		{
			name: "TPU v6e machine type with 1.38 GKE kubelet version returns true",
			node: newNode("ct6e-standard-4t", "v1.38.0-gke.0"),
			want: true,
		},
		{
			name: "TPU v6e machine type with unsupported kubelet version returns false",
			node: newNode("ct6e-standard-4t", "v1.37.1-gke.1551999"),
			want: false,
		},
		{
			name: "TPU v6e machine type with non-GKE OSS kubelet version returns false",
			node: newNode("ct6e-standard-4t", "v1.38.0"),
			want: false,
		},
		{
			name: "TPU v6e machine type with missing kubelet version returns false",
			node: newNode("ct6e-standard-4t", ""),
			want: false,
		},
		{
			name: "TPU v6e machine type with unparseable kubelet version returns false",
			node: newNode("ct6e-standard-4t", "not-a-semver"),
			want: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ns := &nodeServer{}

			if got := ns.isNodeSupportedForGrpcByDefault(tc.node); got != tc.want {
				t.Errorf("isNodeSupportedForGrpcByDefault() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsPodSupportedForGrpcByDefault(t *testing.T) {
	t.Parallel()

	// The annotation names and values are written out, as in a Pod manifest, so that the test also checks
	// the names and values that the driver looks for.
	const (
		excludePorts    = "traffic.sidecar.istio.io/excludeOutboundPorts"
		excludeIPRanges = "traffic.sidecar.istio.io/excludeOutboundIPRanges"
		ipv4Ranges      = "169.254.169.254/32,34.126.0.0/18"
		allIPRanges     = "169.254.169.254/32,34.126.0.0/18,2001:4860:8040::/42"
	)
	// newPod returns a Pod with the given annotations and with init containers of the given names, in order.
	newPod := func(annotations map[string]string, initContainers ...string) *corev1.Pod {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "test-ns", Annotations: annotations}}
		for _, name := range initContainers {
			pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{Name: name})
		}
		return pod
	}
	// istioAfterSidecar returns a Pod with the given annotations on which istio-init runs after gke-gcsfuse-sidecar.
	istioAfterSidecar := func(annotations map[string]string) *corev1.Pod {
		return newPod(annotations, webhook.GcsFuseSidecarName, "istio-init")
	}
	hostNetworkIstioAfterSidecar := func(annotations map[string]string) *corev1.Pod {
		pod := istioAfterSidecar(annotations)
		pod.Spec.HostNetwork = true

		return pod
	}
	newNodeWithCIDRs := func(podCIDRs ...string) *corev1.Node {
		return &corev1.Node{Spec: corev1.NodeSpec{PodCIDRs: podCIDRs}}
	}
	ipv4Node := newNodeWithCIDRs(testIPv4PodCIDR)
	dualStackNode := newNodeWithCIDRs(testIPv4PodCIDR, "2600:1900:4000:1::/112")
	ipv6OnlyNode := newNodeWithCIDRs(testIPv6PodCIDR)

	testCases := []struct {
		name string
		pod  *corev1.Pod
		node *corev1.Node
		want bool
	}{
		{
			name: "pod is nil returns false",
			pod:  nil,
			node: ipv4Node,
			want: false,
		},
		{
			name: "gke-gcsfuse-sidecar init container without Istio returns true",
			pod:  newPod(nil, webhook.GcsFuseSidecarName),
			node: dualStackNode,
			want: true,
		},
		{
			name: "istio-init without gke-gcsfuse-sidecar init container returns true",
			pod:  newPod(nil, "istio-init"),
			node: dualStackNode,
			want: true,
		},
		{
			name: "istio-init before gke-gcsfuse-sidecar without exclusions returns true",
			pod:  newPod(nil, "istio-init", "istio-proxy", webhook.GcsFuseSidecarName),
			node: dualStackNode,
			want: true,
		},
		{
			name: "istio-validation of Istio CNI after gke-gcsfuse-sidecar without exclusions returns true",
			pod:  newPod(nil, webhook.GcsFuseSidecarName, "istio-validation"),
			node: dualStackNode,
			want: true,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar without exclusions returns false",
			pod:  istioAfterSidecar(nil),
			node: ipv4Node,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with only port 443 excluded returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443"}),
			node: ipv4Node,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with only the IP ranges excluded returns false",
			pod:  istioAfterSidecar(map[string]string{excludeIPRanges: allIPRanges}),
			node: ipv4Node,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar without the metadata server range excluded returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "34.126.0.0/18,2001:4860:8040::/42"}),
			node: ipv4Node,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar without the DirectPath IPv4 range excluded returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "169.254.169.254/32,2001:4860:8040::/42"}),
			node: ipv4Node,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar on dual-stack node without the DirectPath IPv6 range excluded returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: ipv4Ranges}),
			node: dualStackNode,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar on IPv6-only node without the DirectPath IPv6 range excluded returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: ipv4Ranges}),
			node: ipv6OnlyNode,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar on nil node without the DirectPath IPv6 range excluded fails closed and returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: ipv4Ranges}),
			node: nil,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar on node with empty PodCIDRs without the DirectPath IPv6 range excluded fails closed and returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: ipv4Ranges}),
			node: &corev1.Node{},
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar on node with unparseable PodCIDR without the DirectPath IPv6 range excluded fails closed and returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: ipv4Ranges}),
			node: newNodeWithCIDRs(testIPv4PodCIDR, "not-a-cidr"),
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar on node with IPv4-mapped IPv6 PodCIDR without the DirectPath IPv6 range excluded fails closed and returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: ipv4Ranges}),
			node: newNodeWithCIDRs("::ffff:10.88.0.0/120"),
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar on hostNetwork pod on IPv4 node without the DirectPath IPv6 range excluded fails closed and returns false",
			pod:  hostNetworkIstioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: ipv4Ranges}),
			node: ipv4Node,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar on hostNetwork pod on IPv4 node with all DirectPath ranges excluded returns true",
			pod:  hostNetworkIstioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: allIPRanges}),
			node: ipv4Node,
			want: true,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar on IPv4-only node without the DirectPath IPv6 range excluded returns true",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: ipv4Ranges}),
			node: ipv4Node,
			want: true,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar on node with singular IPv4 PodCIDR without the DirectPath IPv6 range excluded returns true",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: ipv4Ranges}),
			node: &corev1.Node{Spec: corev1.NodeSpec{PodCIDR: testIPv4PodCIDR}},
			want: true,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with a wider range covering the DirectPath IPv4 range returns true",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "169.254.169.254/32,34.126.0.0/16,2001:4860:8040::/42"}),
			node: dualStackNode,
			want: true,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with wider ranges covering all DirectPath IPv4 and IPv6 ranges returns true",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "169.254.0.0/16,34.0.0.0/8,2001:4860::/32"}),
			node: dualStackNode,
			want: true,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with catch-all 0.0.0.0/0 and ::/0 exclusions returns true",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "0.0.0.0/0,::/0"}),
			node: dualStackNode,
			want: true,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with non-canonical IPv6 spelling and non-zero host bits in wider CIDR returns true",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "169.254.169.254/32,34.126.1.5/16,2001:4860:8040:0::/42"}),
			node: dualStackNode,
			want: true,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with only 0.0.0.0/0 on dual-stack node returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "0.0.0.0/0"}),
			node: dualStackNode,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with narrower /19 instead of the DirectPath IPv4 /18 range returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "169.254.169.254/32,34.126.0.0/19,2001:4860:8040::/42"}),
			node: dualStackNode,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with narrower /43 instead of the DirectPath IPv6 /42 range returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "169.254.169.254/32,34.126.0.0/18,2001:4860:8040::/43"}),
			node: dualStackNode,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with adjacent 34.126.64.0/18 instead of 34.126.0.0/18 returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "169.254.169.254/32,34.126.64.0/18,2001:4860:8040::/42"}),
			node: dualStackNode,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with 134.126.0.0/18 instead of the DirectPath IPv4 range returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "169.254.169.254/32,134.126.0.0/18,2001:4860:8040::/42"}),
			node: dualStackNode,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with wildcard * in excludeOutboundIPRanges returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "*"}),
			node: ipv4Node,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with bare IP missing prefix length returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "169.254.169.254,34.126.0.0/18"}),
			node: ipv4Node,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with port 8443 instead of port 443 excluded returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "8443", excludeIPRanges: allIPRanges}),
			node: ipv4Node,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with port 4430 instead of port 443 excluded returns false",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "4430", excludeIPRanges: allIPRanges}),
			node: ipv4Node,
			want: false,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with port 443 and the IP ranges excluded returns true",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: allIPRanges}),
			node: dualStackNode,
			want: true,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with other entries and spaces in the exclusions returns true",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "8080, 443", excludeIPRanges: "10.0.0.0/8, 169.254.169.254/32, 34.126.0.0/18, 2001:4860:8040::/42"}),
			node: dualStackNode,
			want: true,
		},
		{
			name: "istio-init after gke-gcsfuse-sidecar with unparseable entry alongside valid DirectPath exclusions returns true",
			pod:  istioAfterSidecar(map[string]string{excludePorts: "443", excludeIPRanges: "invalid-cidr, 169.254.169.254/32, 34.126.0.0/18, 2001:4860:8040::/42"}),
			node: dualStackNode,
			want: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := isPodSupportedForGrpcByDefault(tc.pod, tc.node); got != tc.want {
				t.Errorf("isPodSupportedForGrpcByDefault() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAppendGrpcByDefaultOptions(t *testing.T) {
	t.Parallel()

	supportedImage := "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1000.0.0-gke.0"
	unsupportedImage := "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.20.0-gke.0"
	newNode := func(machineType, kubeletVersion string) *corev1.Node {
		var labels map[string]string
		if machineType != "" {
			labels = map[string]string{clientset.MachineTypeKey: machineType}
		}
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "test-node",
				Labels: labels,
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					KubeletVersion: kubeletVersion,
				},
			},
		}
	}

	// istioAfterSidecarPod runs istio-init after gke-gcsfuse-sidecar and does not exclude DirectPath traffic
	// from Istio redirection, so isPodSupportedForGrpcByDefault returns false for it.
	istioAfterSidecarPod := &corev1.Pod{
		Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: webhook.GcsFuseSidecarName}, {Name: "istio-init"}}},
	}
	istioIPv4ExclusionsPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				"traffic.sidecar.istio.io/excludeOutboundPorts":    "443",
				"traffic.sidecar.istio.io/excludeOutboundIPRanges": "169.254.169.254/32,34.126.0.0/18",
			},
		},
		Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: webhook.GcsFuseSidecarName}, {Name: "istio-init"}}},
	}
	ipv4OnlyNode := newNode("n2-standard-8", "v1.37.1-gke.1552000")
	ipv4OnlyNode.Spec.PodCIDRs = []string{testIPv4PodCIDR}
	dualStackNode := newNode("n2-standard-8", "v1.37.1-gke.1552000")
	dualStackNode.Spec.PodCIDRs = []string{testIPv4PodCIDR, testIPv6PodCIDR}

	testCases := []struct {
		name         string
		features     *GCSDriverFeatureOptions
		pod          *corev1.Pod
		node         *corev1.Node
		mounterImage string
		mountOptions []string
		want         []string
	}{
		{
			name:         "nil FeatureOptions does not append flag",
			features:     nil,
			node:         newNode("ct6e-standard-4t", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"ro"},
		},
		{
			name:         "unsupported sidecar version on supported node does not append flag",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         newNode("ct6e-standard-4t", "v1.37.1-gke.1552000"),
			mounterImage: unsupportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"ro"},
		},
		{
			name:         "unsupported sidecar version on unsupported TPU v6e node does not append flag",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: false},
			node:         newNode("ct6e-standard-4t", "v1.37.1-gke.1551999"),
			mounterImage: unsupportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"ro"},
		},
		{
			name:         "supported TPU v6e GKE version with EnableGrpcByDefault=true appends enable-grpc-by-default=true",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         newNode("ct6e-standard-4t", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			want:         []string{"enable-grpc-by-default=true"},
		},
		{
			name:         "older skewed TPU v6e GKE version with EnableGrpcByDefault=true appends enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         newNode("ct6e-standard-4t", "v1.37.1-gke.1551999"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
		{
			name:         "missing TPU v6e GKE version with EnableGrpcByDefault=true appends enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         newNode("ct6e-standard-4t", ""),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
		{
			name:         "unparseable TPU v6e GKE version with EnableGrpcByDefault=true appends enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         newNode("ct6e-standard-4t", "not-a-semver"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
		{
			name:         "missing machine-type label with EnableGrpcByDefault=true fails closed by appending enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         newNode("", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
		{
			name:         "nil node with EnableGrpcByDefault=true fails closed by appending enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         nil,
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
		{
			name:         "older skewed TPU v6e GKE version with EnableGrpcByDefault=false appends enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: false},
			node:         newNode("ct6e-standard-4t", "v1.37.1-gke.1551999"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
		{
			name:         "non-GKE OSS TPU v6e kubelet version with EnableGrpcByDefault=false appends enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: false},
			node:         newNode("ct6e-standard-4t", "v1.38.0"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
		{
			name:         "missing machine-type label with EnableGrpcByDefault=false fails closed by appending enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: false},
			node:         newNode("", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
		{
			name:         "nil node with EnableGrpcByDefault=false fails closed by appending enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: false},
			node:         nil,
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
		{
			name:         "driver flag disabled on supported TPU v6e does not append flag",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: false},
			node:         newNode("ct6e-standard-4t", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"ro"},
		},
		{
			name:         "non-TPU v6e node with EnableGrpcByDefault=true appends enable-grpc-by-default=true regardless of kubelet version",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         newNode("n2-standard-8", "v1.37.1-gke.1551999"),
			mounterImage: supportedImage,
			want:         []string{"enable-grpc-by-default=true"},
		},
		{
			name:         "non-TPU v6e node with empty kubelet version and EnableGrpcByDefault=true appends enable-grpc-by-default=true",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         newNode("n2-standard-8", ""),
			mounterImage: supportedImage,
			want:         []string{"enable-grpc-by-default=true"},
		},
		{
			name:         "other TPU generation (v5e) with EnableGrpcByDefault=true appends enable-grpc-by-default=true without GKE version gate",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         newNode("ct5lp-hightpu-4t", "v1.34.0-gke.1000"),
			mounterImage: supportedImage,
			want:         []string{"enable-grpc-by-default=true"},
		},
		{
			name:         "driver flag disabled on non-TPU v6e node does not append flag",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: false},
			node:         newNode("n2-standard-8", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"ro"},
		},
		{
			name:         "explicit enable-grpc-by-default=false in mountOptions is preserved when driver would append true",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         newNode("ct6e-standard-4t", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro", "enable-grpc-by-default=false"},
			want:         []string{"ro", "enable-grpc-by-default=false"},
		},
		{
			name:         "explicit enable-grpc-by-default=true in mountOptions is preserved when driver would append false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: false},
			node:         newNode("ct6e-standard-4t", "v1.37.1-gke.1551999"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro", "enable-grpc-by-default=true"},
			want:         []string{"ro", "enable-grpc-by-default=true"},
		},
		{
			name:         "bare enable-grpc-by-default in mountOptions is preserved without appending duplicate flag",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			node:         newNode("n2-standard-8", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			mountOptions: []string{"enable-grpc-by-default"},
			want:         []string{"enable-grpc-by-default"},
		},
		{
			name:         "istio-init after gke-gcsfuse-sidecar without Istio exclusions and EnableGrpcByDefault=true appends enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			pod:          istioAfterSidecarPod,
			node:         newNode("n2-standard-8", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
		{
			name:         "istio-init after gke-gcsfuse-sidecar without Istio exclusions and EnableGrpcByDefault=false appends enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: false},
			pod:          istioAfterSidecarPod,
			node:         newNode("n2-standard-8", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
		{
			name:         "explicit enable-grpc-by-default=true in mountOptions is preserved when istio-init runs after gke-gcsfuse-sidecar without Istio exclusions",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			pod:          istioAfterSidecarPod,
			node:         newNode("n2-standard-8", "v1.37.1-gke.1552000"),
			mounterImage: supportedImage,
			mountOptions: []string{"ro", "enable-grpc-by-default=true"},
			want:         []string{"ro", "enable-grpc-by-default=true"},
		},
		{
			name:         "istio-init after gke-gcsfuse-sidecar with IPv4 DirectPath exclusions on IPv4-only node appends enable-grpc-by-default=true",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			pod:          istioIPv4ExclusionsPod,
			node:         ipv4OnlyNode,
			mounterImage: supportedImage,
			want:         []string{"enable-grpc-by-default=true"},
		},
		{
			name:         "istio-init after gke-gcsfuse-sidecar with only IPv4 DirectPath exclusions on dual-stack node appends enable-grpc-by-default=false",
			features:     &GCSDriverFeatureOptions{EnableGrpcByDefault: true},
			pod:          istioIPv4ExclusionsPod,
			node:         dualStackNode,
			mounterImage: supportedImage,
			mountOptions: []string{"ro"},
			want:         []string{"enable-grpc-by-default=false", "ro"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ns := &nodeServer{
				driver: &GCSDriver{config: &GCSDriverConfig{FeatureOptions: tc.features}},
			}

			// Cases that do not set a Pod run with a Pod that has no init containers.
			pod := tc.pod
			if pod == nil {
				pod = &corev1.Pod{}
			}
			got := ns.appendGrpcByDefaultOptions(pod, tc.node, tc.mounterImage, tc.mountOptions)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("appendGrpcByDefaultOptions() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsGKENodePoolVersionSupportedForTPUv6e(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		kubeletVersion string
		want           bool
	}{
		// 1.37 boundary cases (>= 1.37.1-gke.1552000)
		{name: "1.37 exact minimum with v prefix", kubeletVersion: "v1.37.1-gke.1552000", want: true},
		{name: "1.37 exact minimum without v prefix", kubeletVersion: "1.37.1-gke.1552000", want: true},
		{name: "1.37 above minimum build", kubeletVersion: "v1.37.1-gke.1552001", want: true},
		{name: "1.37 above minimum patch", kubeletVersion: "v1.37.2-gke.100", want: true},
		{name: "1.37 below minimum build by 1", kubeletVersion: "v1.37.1-gke.1551999", want: false},
		{name: "1.37 below minimum build numeric order", kubeletVersion: "v1.37.1-gke.200000", want: false},
		{name: "1.37 below minimum patch", kubeletVersion: "v1.37.0-gke.9999999", want: false},

		// 1.36 boundary cases (>= 1.36.0-gke.4681000)
		{name: "1.36 exact minimum with v prefix", kubeletVersion: "v1.36.0-gke.4681000", want: true},
		{name: "1.36 exact minimum without v prefix", kubeletVersion: "1.36.0-gke.4681000", want: true},
		{name: "1.36 above minimum build", kubeletVersion: "v1.36.0-gke.4681001", want: true},
		{name: "1.36 above minimum patch", kubeletVersion: "v1.36.1-gke.100", want: true},
		{name: "1.36 below minimum build by 1", kubeletVersion: "v1.36.0-gke.4680999", want: false},
		{name: "1.36 below minimum build numeric order", kubeletVersion: "v1.36.0-gke.500000", want: false},

		// 1.35 boundary cases (>= 1.35.6-gke.1258000)
		{name: "1.35 exact minimum with v prefix", kubeletVersion: "v1.35.6-gke.1258000", want: true},
		{name: "1.35 exact minimum without v prefix", kubeletVersion: "1.35.6-gke.1258000", want: true},
		{name: "1.35 above minimum build", kubeletVersion: "v1.35.6-gke.1258001", want: true},
		{name: "1.35 above minimum patch", kubeletVersion: "v1.35.7-gke.100", want: true},
		{name: "1.35 below minimum build by 1", kubeletVersion: "v1.35.6-gke.1257999", want: false},
		{name: "1.35 below minimum patch", kubeletVersion: "v1.35.5-gke.9999999", want: false},

		// 1.34 boundary cases (>= 1.34.9-gke.1287000)
		{name: "1.34 exact minimum with v prefix", kubeletVersion: "v1.34.9-gke.1287000", want: true},
		{name: "1.34 exact minimum without v prefix", kubeletVersion: "1.34.9-gke.1287000", want: true},
		{name: "1.34 above minimum build", kubeletVersion: "v1.34.9-gke.1287001", want: true},
		{name: "1.34 above minimum patch", kubeletVersion: "v1.34.10-gke.100", want: true},
		{name: "1.34 below minimum build by 1", kubeletVersion: "v1.34.9-gke.1286999", want: false},
		{name: "1.34 below minimum patch", kubeletVersion: "v1.34.8-gke.9999999", want: false},

		// >= 1.38 cases
		{name: "1.38 initial GKE build", kubeletVersion: "v1.38.0-gke.0", want: true},
		{name: "1.38 GKE build without v prefix", kubeletVersion: "1.38.0-gke.100", want: true},
		{name: "1.39 GKE build", kubeletVersion: "v1.39.2-gke.500", want: true},

		// Non-GKE plain releases, RC tags, and alpha/beta pre-releases (rejected)
		{name: "non-GKE plain release v1.34.9 is rejected", kubeletVersion: "v1.34.9", want: false},
		{name: "non-GKE plain release v1.35.6 is rejected", kubeletVersion: "v1.35.6", want: false},
		{name: "non-GKE plain release v1.36.0 is rejected", kubeletVersion: "v1.36.0", want: false},
		{name: "non-GKE plain release v1.37.1 is rejected", kubeletVersion: "v1.37.1", want: false},
		{name: "non-GKE plain release v1.38.0 is rejected", kubeletVersion: "v1.38.0", want: false},
		{name: "non-GKE RC tag v1.36.0-rc.1 is rejected", kubeletVersion: "v1.36.0-rc.1", want: false},
		{name: "non-GKE RC tag v1.38.0-rc.1 is rejected", kubeletVersion: "v1.38.0-rc.1", want: false},
		{name: "non-GKE alpha tag v1.38.0-alpha.0 is rejected", kubeletVersion: "v1.38.0-alpha.0", want: false},
		{name: "non-GKE beta tag v1.37.2-beta.1 is rejected", kubeletVersion: "v1.37.2-beta.1", want: false},
		{name: "missing gke dot separator v1.38.0-gke is rejected", kubeletVersion: "v1.38.0-gke", want: false},

		// < 1.34, whitespace, and invalid cases
		{name: "1.33 GKE build is unsupported", kubeletVersion: "v1.33.9-gke.9999999", want: false},
		{name: "whitespace-padded supported version is trimmed and supported", kubeletVersion: "  v1.37.1-gke.1552000\n", want: true},
		{name: "empty version is unsupported", kubeletVersion: "", want: false},
		{name: "whitespace-only version is unsupported", kubeletVersion: "   ", want: false},
		{name: "malformed version is unsupported", kubeletVersion: "not-a-semver", want: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := isGKENodePoolVersionSupportedForTPUv6e(tc.kubeletVersion); got != tc.want {
				t.Errorf("isGKENodePoolVersionSupportedForTPUv6e(%q) = %v, want %v", tc.kubeletVersion, got, tc.want)
			}
		})
	}
}

func TestNodePublishVolumeProfilesV2(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name               string
		volumeID           string
		scMountOptions     []string
		volumeContext      map[string]string
		failOnGetPV        bool
		getSCErr           error
		wantErrCode        codes.Code
		zonalBucket        bool
		skipCreateBucket   bool
		cachedLocationType string
		wantLSSD           bool
		wantNoProfile      bool
		wantPrefix         string
		wantWithoutAuth    bool
	}{
		{name: "regional bucket on GPU node with local SSD - should mount with lssd file cache options", wantLSSD: true},
		{name: "zonal bucket on GPU node with local SSD - should mount with file cache size 0", zonalBucket: true},
		{name: "dynamic mount on GPU node with local SSD - should mount with file cache size 0", volumeID: "_"},
		{name: "bucket location lookup fails - should mount with file cache size 0", skipCreateBucket: true},
		{name: "cached regional location type in volume state - should reuse without bucket lookup", skipCreateBucket: true, cachedLocationType: "region", wantLSSD: true},
		{
			name:            "SC mountOptions with only-dir and anonymous-access - should pass prefix and disable auth",
			scMountOptions:  []string{"only-dir=team-a/sub", "anonymous-access"},
			wantLSSD:        true,
			wantPrefix:      "team-a/sub/",
			wantWithoutAuth: true,
		},
		{
			name:          "storageClassName in VolumeContext without GetPV - should mount with lssd file cache options",
			volumeContext: map[string]string{webhook.GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training"},
			failOnGetPV:   true,
			wantLSSD:      true,
		},
		{
			name: "ephemeral volume with storageClassName in VolumeContext - should skip profiles without GetPV",
			volumeContext: map[string]string{
				VolumeContextKeyEphemeral:                      util.TrueStr,
				VolumeContextKeyBucketName:                     testVolumeID,
				webhook.GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training",
			},
			failOnGetPV:   true,
			wantNoProfile: true,
		},
		{
			name:          "missing built-in StorageClass - should return Unavailable",
			volumeContext: map[string]string{webhook.GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training"},
			failOnGetPV:   true,
			getSCErr:      apierrors.NewNotFound(schema.GroupResource{Group: "storage.k8s.io", Resource: "storageclasses"}, "gcsfusecsi-training"),
			wantErrCode:   codes.Unavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testTargetPath, cleanup := setupTestTargetPath(t)
			defer cleanup()

			volumeID := tc.volumeID
			if volumeID == "" {
				volumeID = testVolumeID
			}

			fakeClient := clientset.NewFakeClientset()
			fakeClient.CreateNode(clientset.FakeNodeConfig{
				Annotations: map[string]string{clientset.GkeAppliedNodeLabelsAnnotationKey: "cloud.google.com/gke-ephemeral-storage-local-ssd=true"},
				Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("100Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("100Mi"),
					corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
				}},
			})
			fakeClient.CreatePod(clientset.FakePodConfig{Name: "test-pod", Namespace: "test-ns"})
			fakeClient.CreatePV(clientset.FakePVConfig{Name: "node-publish", SCName: "gcsfusecsi-training"})
			fakeClient.CreateSC(clientset.FakeSCConfig{
				Name: "gcsfusecsi-training", Labels: map[string]string{"gke-gcsfuse/profile": util.TrueStr},
				Parameters:   map[string]string{VolumeContextKeySkipCSIBucketAccessCheck: util.TrueStr, "fuseFileCacheMediumPriority": "gpu:lssd"},
				MountOptions: tc.scMountOptions,
			})

			fakeMounter := mount.NewFakeMounter([]mount.MountPoint{})
			driver := initTestDriverWithCustomNodeServer(t, fakeMounter, fakeClient, false)
			driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled = true
			driver.config.FeatureOptions.FeatureGCSFuseProfiles.EnableProfilesV2 = true

			if !tc.skipCreateBucket {
				s, _ := driver.config.StorageServiceManager.SetupService(context.TODO(), nil, "")
				if _, err := s.CreateBucket(context.Background(), &storage.ServiceBucket{Name: volumeID, EnableZB: tc.zonalBucket}); err != nil {
					t.Fatalf("failed to create the fake bucket: %v", err)
				}
			}

			recMgr := &recordingStorageServiceManager{ServiceManager: driver.config.StorageServiceManager}
			driver.config.StorageServiceManager = recMgr

			vc := map[string]string{VolumeContextKeyPodName: "test-pod", VolumeContextKeyPodNamespace: "test-ns"}
			for k, v := range tc.volumeContext {
				vc[k] = v
			}
			req := &csi.NodePublishVolumeRequest{
				VolumeId: volumeID, TargetPath: testTargetPath, VolumeCapability: testVolumeCapability,
				VolumeContext: vc,
			}
			ns := newNodeServer(driver, fakeMounter).(*nodeServer)
			if tc.failOnGetPV {
				fakeClient.GetPVErr = errors.New("unexpected GetPV call")
			}
			fakeClient.GetSCErr = tc.getSCErr
			if tc.cachedLocationType != "" {
				ns.volumeStateStore.Store(testTargetPath, &util.VolumeState{BucketAccessCheckPassed: true, BucketLocationType: tc.cachedLocationType})
			}
			_, err := ns.NodePublishVolume(context.Background(), req)
			if tc.wantErrCode != codes.OK {
				if status.Code(err) != tc.wantErrCode {
					t.Fatalf("NodePublishVolume() code = %v, want %v (err: %v)", status.Code(err), tc.wantErrCode, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("NodePublishVolume() error = %v", err)
			}

			if tc.wantPrefix != "" && (recMgr.gotBucket == nil || recMgr.gotBucket.Prefix != tc.wantPrefix) {
				t.Errorf("bucket prefix = %+v, want %q", recMgr.gotBucket, tc.wantPrefix)
			}
			if recMgr.gotWithoutAuth != tc.wantWithoutAuth {
				t.Errorf("withoutAuth = %v, want %v", recMgr.gotWithoutAuth, tc.wantWithoutAuth)
			}
			if tc.wantWithoutAuth && recMgr.gotTS != nil {
				t.Errorf("tokenSource = %v, want nil for anonymous-access", recMgr.gotTS)
			}

			expectedOpts := []string{"metadata-cache:stat-cache-max-size-mb:70", "file-cache:max-size-mb:0"}
			unexpectedOpts := []string{"file-cache-medium=" + util.MediumLSSD}
			if tc.wantNoProfile {
				expectedOpts = nil
				unexpectedOpts = []string{"metadata-cache:stat-cache-max-size-mb:70", "file-cache:max-size-mb:0", "file-cache:max-size-mb:85", "file-cache-medium=" + util.MediumLSSD}
			} else if tc.wantLSSD {
				expectedOpts = []string{"metadata-cache:stat-cache-max-size-mb:70", "file-cache:max-size-mb:85", "file-cache-medium=" + util.MediumLSSD}
				unexpectedOpts = nil
			}
			validateMountPoint(t, fakeMounter, &mount.MountPoint{Device: volumeID, Path: testTargetPath, Type: FuseMountType, Opts: expectedOpts}, unexpectedOpts)
		})
	}
}

type emptyIdentityPoolTokenManager struct {
	auth.TokenManager
}

func (emptyIdentityPoolTokenManager) GetIdentityPool() string { return "" }

type emptyIdentityProviderTokenManager struct {
	auth.TokenManager
}

func (emptyIdentityProviderTokenManager) GetIdentityProvider() string { return "" }

type recordingTokenManager struct {
	auth.TokenManager
	gotAudience string
}

func (tm *recordingTokenManager) GetTokenSourceFromK8sServiceAccount(saNamespace, saName, saToken, audience string, fetchFromFile bool) oauth2.TokenSource {
	tm.gotAudience = audience
	return tm.TokenManager.GetTokenSourceFromK8sServiceAccount(saNamespace, saName, saToken, audience, fetchFromFile)
}

func TestBucketLocationTokenSource(t *testing.T) {
	t.Parallel()

	hnwKSAPod := &corev1.Pod{
		Spec: corev1.PodSpec{
			HostNetwork: true,
			Volumes:     []corev1.Volume{{Name: webhook.SidecarContainerSATokenVolumeName}},
			InitContainers: []corev1.Container{{
				Name:  webhook.GcsFuseSidecarName,
				Image: "gcr.io/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.18.0-gke.0",
			}},
		},
	}
	customGKEIDP := "https://container.googleapis.com/v1/projects/my-proj/locations/us-central1/clusters/my-cluster"
	cases := []struct {
		name         string
		tokenManager auth.TokenManager
		pod          *corev1.Pod
		args         *requestArgs
		wantNil      bool
		wantAudience string
	}{
		{name: "normal WI pod - should return KSA token source", tokenManager: auth.NewFakeTokenManager(), pod: &corev1.Pod{}, args: &requestArgs{}},
		{name: "normal WI pod with custom identityProvider - should ignore custom identityProvider", tokenManager: auth.NewFakeTokenManager(), pod: &corev1.Pod{}, args: &requestArgs{userSpecifiedIdentityProvider: "custom-idp"}},
		{name: "hostNetwork pod without KSA opt-in - should use default credentials", tokenManager: auth.NewFakeTokenManager(), pod: &corev1.Pod{Spec: corev1.PodSpec{HostNetwork: true}}, args: &requestArgs{}, wantNil: true},
		{name: "hostNetwork pod with KSA opt-in and default identityProvider - should pass empty audience", tokenManager: auth.NewFakeTokenManager(), pod: hnwKSAPod, args: &requestArgs{optInHostnetworkKSA: true}},
		{name: "hostNetwork pod with KSA opt-in and non-GKE identityProvider - should pass custom audience", tokenManager: auth.NewFakeTokenManager(), pod: hnwKSAPod, args: &requestArgs{optInHostnetworkKSA: true, userSpecifiedIdentityProvider: "custom-idp"}, wantAudience: "custom-idp"},
		{name: "hostNetwork pod with KSA opt-in and GKE identityProvider - should pass identitynamespace audience", tokenManager: auth.NewFakeTokenManager(), pod: hnwKSAPod, args: &requestArgs{optInHostnetworkKSA: true, userSpecifiedIdentityProvider: customGKEIDP}, wantAudience: "identitynamespace:fake.identity.pool:" + customGKEIDP},
		{name: "non-WI cluster with empty identity pool - should use default credentials", tokenManager: emptyIdentityPoolTokenManager{auth.NewFakeTokenManager()}, pod: &corev1.Pod{}, args: &requestArgs{}, wantNil: true},
		{name: "non-WI cluster with empty identity provider - should use default credentials", tokenManager: emptyIdentityProviderTokenManager{auth.NewFakeTokenManager()}, pod: &corev1.Pod{}, args: &requestArgs{}, wantNil: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingTokenManager{TokenManager: tc.tokenManager}
			ns := &nodeServer{driver: &GCSDriver{config: &GCSDriverConfig{TokenManager: rec}}}
			got := ns.bucketLocationTokenSource(tc.pod, map[string]string{}, tc.args)
			if (got == nil) != tc.wantNil {
				t.Errorf("bucketLocationTokenSource() nil = %v, wantNil %v", got == nil, tc.wantNil)
			}
			if rec.gotAudience != tc.wantAudience {
				t.Errorf("bucketLocationTokenSource() audience = %q, want %q", rec.gotAudience, tc.wantAudience)
			}
		})
	}
}

type recordingStorageServiceManager struct {
	storage.ServiceManager
	gotTS          oauth2.TokenSource
	gotWithoutAuth bool
	gotBucket      *storage.ServiceBucket
	gotDeadline    bool
}

func (m *recordingStorageServiceManager) SetupStorageControlService(ctx context.Context, ts oauth2.TokenSource, customEndpoint string, withoutAuth bool) (storage.Service, error) {
	m.gotTS = ts
	m.gotWithoutAuth = withoutAuth
	svc, err := m.ServiceManager.SetupStorageControlService(ctx, ts, customEndpoint, withoutAuth)
	if err != nil {
		return nil, err
	}
	return &recordingStorageService{Service: svc, mgr: m}, nil
}

type recordingStorageService struct {
	storage.Service
	mgr *recordingStorageServiceManager
}

func (s *recordingStorageService) BucketLocationType(ctx context.Context, obj *storage.ServiceBucket) (string, error) {
	s.mgr.gotBucket = obj
	_, s.mgr.gotDeadline = ctx.Deadline()
	return s.Service.BucketLocationType(ctx, obj)
}

func TestBucketLocationType(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		mountOptions    []string
		wantPrefix      string
		wantWithoutAuth bool
		wantNilTS       bool
	}{
		{
			name:         "only-dir set - should pass prefix and use KSA token source",
			mountOptions: []string{"only-dir=team-a"},
			wantPrefix:   "team-a/",
		},
		{
			name:            "anonymous-access and only-dir set - should disable auth and pass prefix",
			mountOptions:    []string{"anonymous-access", "only-dir:/data/sub/"},
			wantPrefix:      "data/sub/",
			wantWithoutAuth: true,
			wantNilTS:       true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			baseMgr := storage.NewFakeServiceManager()
			svc, err := baseMgr.SetupService(context.Background(), nil, "")
			if err != nil {
				t.Fatalf("SetupService() error = %v", err)
			}
			if _, err := svc.CreateBucket(context.Background(), &storage.ServiceBucket{Name: "test-bucket"}); err != nil {
				t.Fatalf("CreateBucket() error = %v", err)
			}
			recMgr := &recordingStorageServiceManager{ServiceManager: baseMgr}
			ns := &nodeServer{
				driver:                &GCSDriver{config: &GCSDriverConfig{TokenManager: auth.NewFakeTokenManager()}},
				storageServiceManager: recMgr,
			}
			args := &requestArgs{bucketName: "test-bucket", fuseMountOptions: tc.mountOptions}
			loc, err := ns.bucketLocationType(context.Background(), &corev1.Pod{}, map[string]string{}, args, tc.mountOptions, "")
			if err != nil {
				t.Fatalf("bucketLocationType() error = %v", err)
			}
			if loc != "region" {
				t.Errorf("bucketLocationType() = %q, want %q", loc, "region")
			}
			if recMgr.gotWithoutAuth != tc.wantWithoutAuth {
				t.Errorf("withoutAuth = %v, want %v", recMgr.gotWithoutAuth, tc.wantWithoutAuth)
			}
			if (recMgr.gotTS == nil) != tc.wantNilTS {
				t.Errorf("tokenSource nil = %v, want %v", recMgr.gotTS == nil, tc.wantNilTS)
			}
			if recMgr.gotBucket == nil || recMgr.gotBucket.Prefix != tc.wantPrefix {
				t.Errorf("bucket prefix = %+v, want %q", recMgr.gotBucket, tc.wantPrefix)
			}
			if !recMgr.gotDeadline {
				t.Errorf("BucketLocationType() ctx missing deadline")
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

type recordingProfileMounter struct {
	*mount.FakeMounter
	mountCalls, profileMountCalls int
	gotProfile                    *profiles.ProfileConfig
}

func (m *recordingProfileMounter) Mount(source, target, fstype string, options []string) error {
	m.mountCalls++
	return m.FakeMounter.Mount(source, target, fstype, options)
}

func (m *recordingProfileMounter) MountWithProfile(source, target, fstype string, options []string, profile *profiles.ProfileConfig) error {
	m.profileMountCalls++
	m.gotProfile = profile
	return m.FakeMounter.Mount(source, target, fstype, options)
}

func TestNodePublishVolumeProfilesV2CacheSplit(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                  string
		enableProfilesV2      bool
		profileSC             bool
		zonalBucket           bool
		mountOptions          string
		wantProfileMount      bool
		wantStatCacheEnabled  bool
		wantStatOverrideBytes int64
		wantLSSDEnabled       bool
		wantLSSDOverrideBytes int64
	}{
		{name: "V2 GPU LSSD regional bucket - should call MountWithProfile", enableProfilesV2: true, profileSC: true, wantProfileMount: true, wantStatCacheEnabled: true, wantLSSDEnabled: true},
		{name: "V2 GPU LSSD zonal bucket - should call MountWithProfile for stat cache", enableProfilesV2: true, profileSC: true, zonalBucket: true, wantProfileMount: true, wantStatCacheEnabled: true},
		{name: "V2 GPU LSSD with zero file-cache override - should call MountWithProfile for stat cache", enableProfilesV2: true, profileSC: true, mountOptions: "file-cache:max-size-mb:0", wantProfileMount: true, wantStatCacheEnabled: true},
		{name: "V2 GPU LSSD with both zero cache overrides - should call Mount", enableProfilesV2: true, profileSC: true, mountOptions: "file-cache:max-size-mb:0,metadata-cache:stat-cache-max-size-mb:0"},
		{name: "V2 GPU LSSD with finite file-cache override - should call MountWithProfile", enableProfilesV2: true, profileSC: true, mountOptions: "file-cache:max-size-mb:50", wantProfileMount: true, wantStatCacheEnabled: true, wantLSSDOverrideBytes: 50 * 1024 * 1024},
		{name: "V2 GPU LSSD with infinite file-cache override - should call MountWithProfile", enableProfilesV2: true, profileSC: true, mountOptions: "file-cache:max-size-mb:-1", wantProfileMount: true, wantStatCacheEnabled: true, wantLSSDOverrideBytes: -1},
		{name: "V2 GPU LSSD with finite stat-cache override and zero file-cache override - should call MountWithProfile", enableProfilesV2: true, profileSC: true, mountOptions: "file-cache:max-size-mb:0,metadata-cache:stat-cache-max-size-mb:40", wantProfileMount: true, wantStatOverrideBytes: 40 * 1024 * 1024},
		{name: "V2 GPU LSSD with infinite stat-cache override and zero file-cache override - should call MountWithProfile", enableProfilesV2: true, profileSC: true, mountOptions: "file-cache:max-size-mb:0,metadata-cache:stat-cache-max-size-mb:-1", wantProfileMount: true, wantStatOverrideBytes: -1},
		{name: "V1 GPU LSSD - should call Mount without splitting", enableProfilesV2: false, profileSC: true},
		{name: "V2 non-profile PV - should call Mount", enableProfilesV2: true, profileSC: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testTargetPath, cleanup := setupTestTargetPath(t)
			defer cleanup()

			fakeClient := clientset.NewFakeClientset()
			fakeClient.CreateNode(clientset.FakeNodeConfig{
				Annotations: map[string]string{clientset.GkeAppliedNodeLabelsAnnotationKey: "cloud.google.com/gke-ephemeral-storage-local-ssd=true"},
				Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("100Mi"), corev1.ResourceEphemeralStorage: resource.MustParse("200Mi"),
					corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
				}},
			})
			fakeClient.CreatePod(clientset.FakePodConfig{Name: "test-pod", Namespace: "test-ns"})
			scName := "standard-gcsfuse"
			if tc.profileSC {
				scName = "gcsfusecsi-training"
				fakeClient.CreateSC(clientset.FakeSCConfig{
					Name: scName, Labels: map[string]string{"gke-gcsfuse/profile": util.TrueStr},
					Parameters: map[string]string{VolumeContextKeySkipCSIBucketAccessCheck: util.TrueStr, "fuseFileCacheMediumPriority": "gpu:lssd"},
				})
			} else {
				fakeClient.CreateSC(clientset.FakeSCConfig{Name: scName})
			}
			fakeClient.CreatePV(clientset.FakePVConfig{
				Name: "node-publish", SCName: scName,
				Annotations: map[string]string{putil.AnnotationStatus: "completed", putil.AnnotationNumObjects: "10", putil.AnnotationTotalSize: "104857600"},
			})

			recMounter := &recordingProfileMounter{FakeMounter: mount.NewFakeMounter([]mount.MountPoint{})}
			driver := initTestDriverWithCustomNodeServer(t, recMounter.FakeMounter, fakeClient, false)
			driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled = true
			driver.config.FeatureOptions.FeatureGCSFuseProfiles.EnableProfilesV2 = tc.enableProfilesV2

			s, _ := driver.config.StorageServiceManager.SetupService(context.Background(), nil, "")
			if _, err := s.CreateBucket(context.Background(), &storage.ServiceBucket{Name: testVolumeID, EnableZB: tc.zonalBucket}); err != nil {
				t.Fatalf("CreateBucket() error = %v", err)
			}

			vc := map[string]string{VolumeContextKeyPodName: "test-pod", VolumeContextKeyPodNamespace: "test-ns"}
			if !tc.profileSC {
				vc[VolumeContextKeySkipCSIBucketAccessCheck] = util.TrueStr
			}
			if tc.mountOptions != "" {
				vc[VolumeContextKeyMountOptions] = tc.mountOptions
			}

			ns := newNodeServer(driver, recMounter).(*nodeServer)
			if _, err := ns.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
				VolumeId: testVolumeID, TargetPath: testTargetPath, VolumeCapability: testVolumeCapability, VolumeContext: vc,
			}); err != nil {
				t.Fatalf("NodePublishVolume() error = %v", err)
			}

			wantProfileCalls, wantMountCalls := 0, 1
			if tc.wantProfileMount {
				wantProfileCalls, wantMountCalls = 1, 0
			}
			if recMounter.profileMountCalls != wantProfileCalls || recMounter.mountCalls != wantMountCalls {
				t.Errorf("expected profileMountCalls=%d, mountCalls=%d, got profileMountCalls=%d, mountCalls=%d", wantProfileCalls, wantMountCalls, recMounter.profileMountCalls, recMounter.mountCalls)
			}
			if tc.wantProfileMount {
				if got := recMounter.gotProfile.StatCacheEnabled(); got != tc.wantStatCacheEnabled {
					t.Errorf("gotProfile.StatCacheEnabled() = %v, want %v", got, tc.wantStatCacheEnabled)
				}
				if got := recMounter.gotProfile.StatCacheOverrideBytes(); got != tc.wantStatOverrideBytes {
					t.Errorf("gotProfile.StatCacheOverrideBytes() = %d, want %d", got, tc.wantStatOverrideBytes)
				}
				if got := recMounter.gotProfile.LSSDFileCacheEnabled(); got != tc.wantLSSDEnabled {
					t.Errorf("gotProfile.LSSDFileCacheEnabled() = %v, want %v", got, tc.wantLSSDEnabled)
				}
				if got := recMounter.gotProfile.LSSDFileCacheOverrideBytes(); got != tc.wantLSSDOverrideBytes {
					t.Errorf("gotProfile.LSSDFileCacheOverrideBytes() = %d, want %d", got, tc.wantLSSDOverrideBytes)
				}
			}
		})
	}
}

func TestNodePublishVolumeInvalidBucketName(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		volumeID       string
		volumeContext  map[string]string
		publishContext map[string]string
		stagingPath    string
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
		{
			name:        "shared_mount_long_flag",
			volumeID:    "--target=/tmp",
			stagingPath: "/var/lib/kubelet/plugins/kubernetes.io/csi/gcsfuse.csi.storage.gke.io/fake-pv/globalmount",
			volumeContext: map[string]string{
				VolumeContextSharedNodeMount: util.TrueStr,
			},
			publishContext: map[string]string{
				PublishContextKeyMounterPodNamespace: "test-ns",
				PublishContextKeyMounterPodName:      "mounter-pod",
			},
		},
		{
			name:        "shared_mount_flag_with_colon_suffix",
			volumeID:    "--target=/tmp:12345",
			stagingPath: "/var/lib/kubelet/plugins/kubernetes.io/csi/gcsfuse.csi.storage.gke.io/fake-pv/globalmount",
			volumeContext: map[string]string{
				VolumeContextSharedNodeMount: util.TrueStr,
			},
			publishContext: map[string]string{
				PublishContextKeyMounterPodNamespace: "test-ns",
				PublishContextKeyMounterPodName:      "mounter-pod",
			},
		},
		{
			name:        "shared_mount_uppercase",
			volumeID:    "My-Bucket",
			stagingPath: "/var/lib/kubelet/plugins/kubernetes.io/csi/gcsfuse.csi.storage.gke.io/fake-pv/globalmount",
			volumeContext: map[string]string{
				VolumeContextSharedNodeMount: util.TrueStr,
			},
			publishContext: map[string]string{
				PublishContextKeyMounterPodNamespace: "test-ns",
				PublishContextKeyMounterPodName:      "mounter-pod",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			targetPath, cleanup := setupTestTargetPath(t)
			t.Cleanup(cleanup)

			testEnv := initTestNodeServer(t)
			_, err := testEnv.ns.NodePublishVolume(t.Context(), &csi.NodePublishVolumeRequest{
				VolumeId:          tc.volumeID,
				TargetPath:        targetPath,
				StagingTargetPath: tc.stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext:     tc.volumeContext,
				PublishContext:    tc.publishContext,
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

func TestNodeStageVolumeInvalidBucketName(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		volumeID string
	}{
		{name: "short_flag", volumeID: "-o"},
		{name: "long_flag", volumeID: "--key-file=/tmp/key"},
		{name: "uppercase", volumeID: "My-Bucket"},
		{name: "path_separator", volumeID: "bucket/sub"},
		{name: "flag_with_colon_suffix", volumeID: "--target=/tmp:12345"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stagingPath, cleanup := setupTestStagingPath(t)
			t.Cleanup(cleanup)

			const (
				podNamespace = "test-ns"
				podName      = "mounter-pod"
			)
			fakeClient := clientset.NewFakeClientset()
			fakeClient.CreateNode(clientset.FakeNodeConfig{IsWorkloadIdentityEnabled: true})
			fakeClient.CreatePod(clientset.FakePodConfig{
				UID:          types.UID(podName),
				PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
				IsMounterPod: true,
			})

			testEnv := initTestNodeServerWithCustomClientset(t, fakeClient, false)
			ns, ok := testEnv.ns.(*nodeServer)
			if !ok {
				t.Fatalf("testEnv.ns type = %T, want *nodeServer", testEnv.ns)
			}
			kubeletDir := t.TempDir()
			ns.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath = func(uid string) string {
				return filepath.Join(kubeletDir, "pods", uid, "volumes", "kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
			}

			_, err := testEnv.ns.NodeStageVolume(t.Context(), &csi.NodeStageVolumeRequest{
				VolumeId:          tc.volumeID,
				StagingTargetPath: stagingPath,
				VolumeCapability:  testVolumeCapability,
				VolumeContext: map[string]string{
					VolumeContextSharedNodeMount: util.TrueStr,
					util.VolumeContextKeyPVName:  "test-pv",
				},
				PublishContext: map[string]string{
					PublishContextKeyMounterPodNamespace: podNamespace,
					PublishContextKeyMounterPodName:      podName,
				},
			})
			if err == nil {
				t.Fatalf("NodeStageVolume(%q) = nil, want InvalidArgument error", tc.volumeID)
			}
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Errorf("NodeStageVolume(%q) code = %v, want %v (err: %v)", tc.volumeID, got, codes.InvalidArgument, err)
			}
		})
	}
}

func TestNodePublishAndStageInvalidBucketNameWithProfiles(t *testing.T) {
	t.Parallel()

	const (
		scName       = "gcsfusecsi-training"
		podNamespace = "test-ns"
		podName      = "mounter-pod"
		badVolumeID  = "--target=/tmp"
	)

	t.Run("NodePublishVolume_profiles_v1_unscanned_pv", func(t *testing.T) {
		t.Parallel()
		targetPath, cleanup := setupTestTargetPath(t)
		t.Cleanup(cleanup)

		fakeClient := clientset.NewFakeClientset()
		fakeClient.CreateNode(clientset.FakeNodeConfig{})
		fakeClient.CreatePod(clientset.FakePodConfig{Name: "test-pod", Namespace: podNamespace})
		fakeClient.CreateSC(clientset.FakeSCConfig{
			Name:   scName,
			Labels: map[string]string{"gke-gcsfuse/profile": util.TrueStr},
		})
		// Deliberately omit scan annotations: BuildProfileConfig would return codes.Internal
		// if bucket validation did not run first.
		fakeClient.CreatePV(clientset.FakePVConfig{
			Name:         "node-publish",
			SCName:       scName,
			VolumeHandle: badVolumeID,
		})

		testEnv := initTestNodeServerWithCustomClientset(t, fakeClient, false)
		ns, ok := testEnv.ns.(*nodeServer)
		if !ok {
			t.Fatalf("testEnv.ns type = %T, want *nodeServer", testEnv.ns)
		}
		ns.driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled = true

		_, err := ns.NodePublishVolume(t.Context(), &csi.NodePublishVolumeRequest{
			VolumeId:         badVolumeID,
			TargetPath:       targetPath,
			VolumeCapability: testVolumeCapability,
			VolumeContext: map[string]string{
				VolumeContextKeyPodName:      "test-pod",
				VolumeContextKeyPodNamespace: podNamespace,
			},
		})
		if got := status.Code(err); got != codes.InvalidArgument {
			t.Errorf("NodePublishVolume(%q) code = %v, want %v (err: %v)", badVolumeID, got, codes.InvalidArgument, err)
		}
		if len(testEnv.fm.MountPoints) != 0 {
			t.Errorf("NodePublishVolume(%q) created mounts %+v, want none", badVolumeID, testEnv.fm.MountPoints)
		}
	})

	t.Run("NodePublishVolume_profiles_v2_invalid_bucket", func(t *testing.T) {
		t.Parallel()
		targetPath, cleanup := setupTestTargetPath(t)
		t.Cleanup(cleanup)

		fakeClient := clientset.NewFakeClientset()
		fakeClient.CreateNode(clientset.FakeNodeConfig{})
		fakeClient.CreatePod(clientset.FakePodConfig{Name: "test-pod", Namespace: podNamespace})
		fakeClient.CreateSC(clientset.FakeSCConfig{
			Name:   scName,
			Labels: map[string]string{"gke-gcsfuse/profile": util.TrueStr},
		})
		fakeClient.CreatePV(clientset.FakePVConfig{
			Name:         "node-publish",
			SCName:       scName,
			VolumeHandle: badVolumeID,
		})

		testEnv := initTestNodeServerWithCustomClientset(t, fakeClient, false)
		ns, ok := testEnv.ns.(*nodeServer)
		if !ok {
			t.Fatalf("testEnv.ns type = %T, want *nodeServer", testEnv.ns)
		}
		ns.driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled = true
		ns.driver.config.FeatureOptions.FeatureGCSFuseProfiles.EnableProfilesV2 = true

		_, err := ns.NodePublishVolume(t.Context(), &csi.NodePublishVolumeRequest{
			VolumeId:         badVolumeID,
			TargetPath:       targetPath,
			VolumeCapability: testVolumeCapability,
			VolumeContext: map[string]string{
				VolumeContextKeyPodName:      "test-pod",
				VolumeContextKeyPodNamespace: podNamespace,
			},
		})
		if got := status.Code(err); got != codes.InvalidArgument {
			t.Errorf("NodePublishVolume(%q) code = %v, want %v (err: %v)", badVolumeID, got, codes.InvalidArgument, err)
		}
		if len(testEnv.fm.MountPoints) != 0 {
			t.Errorf("NodePublishVolume(%q) created mounts %+v, want none", badVolumeID, testEnv.fm.MountPoints)
		}
	})

	t.Run("NodeStageVolume_profiles_v1_unscanned_pv", func(t *testing.T) {
		t.Parallel()
		stagingPath, cleanup := setupTestStagingPath(t)
		t.Cleanup(cleanup)

		fakeClient := clientset.NewFakeClientset()
		fakeClient.CreateNode(clientset.FakeNodeConfig{IsWorkloadIdentityEnabled: true})
		fakeClient.CreatePod(clientset.FakePodConfig{
			UID:          types.UID(podName),
			PodStatus:    &corev1.PodStatus{Phase: corev1.PodRunning},
			IsMounterPod: true,
		})
		fakeClient.CreateSC(clientset.FakeSCConfig{
			Name:   scName,
			Labels: map[string]string{"gke-gcsfuse/profile": util.TrueStr},
		})
		fakeClient.CreatePV(clientset.FakePVConfig{
			Name:         "test-pv",
			SCName:       scName,
			VolumeHandle: badVolumeID,
		})

		testEnv := initTestNodeServerWithCustomClientset(t, fakeClient, false)
		ns, ok := testEnv.ns.(*nodeServer)
		if !ok {
			t.Fatalf("testEnv.ns type = %T, want *nodeServer", testEnv.ns)
		}
		ns.driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled = true
		kubeletDir := t.TempDir()
		ns.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath = func(uid string) string {
			return filepath.Join(kubeletDir, "pods", uid, "volumes", "kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
		}

		_, err := ns.NodeStageVolume(t.Context(), &csi.NodeStageVolumeRequest{
			VolumeId:          badVolumeID,
			StagingTargetPath: stagingPath,
			VolumeCapability:  testVolumeCapability,
			VolumeContext: map[string]string{
				VolumeContextSharedNodeMount: util.TrueStr,
				util.VolumeContextKeyPVName:  "test-pv",
			},
			PublishContext: map[string]string{
				PublishContextKeyMounterPodNamespace: podNamespace,
				PublishContextKeyMounterPodName:      podName,
			},
		})
		if got := status.Code(err); got != codes.InvalidArgument {
			t.Errorf("NodeStageVolume(%q) code = %v, want %v (err: %v)", badVolumeID, got, codes.InvalidArgument, err)
		}
	})
}
