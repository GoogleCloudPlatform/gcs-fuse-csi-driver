/*
Copyright 2025 Google LLC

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

package profiles

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/clientset"
	putil "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

var (
	testSCConfig = clientset.FakeSCConfig{
		Labels: map[string]string{
			"gke-gcsfuse/profile": "true",
		},
		Parameters: map[string]string{
			"fuseFileCacheMediumPriority":           "gpu:ram|lssd,tpu:ram,general_purpose:ram|lssd",
			"fuseMemoryAllocatableFactor":           "0.7",
			"fuseEphemeralStorageAllocatableFactor": "0.85",
			"mountOptions":                          "1",
			"fileCacheCapacity":                     "2",
			"fileCacheForRangeRead":                 "3",
			"metadataStatCacheCapacity":             "4",
			"metadataCacheTTLSeconds":               "5",
			"gcsfuseLoggingSeverity":                "6",
			"skipCSIBucketAccessCheck":              "7",
			"hostNetworkPodKSA":                     "8",
			"identityProvider":                      "9",
			"disableMetrics":                        "10",
			"identityPool":                          "11",
			"enableCloudProfilerForSidecar":         "12",
			"gcsfuseMetadataPrefetchOnMount":        "13",
		},
		MountOptions: []string{
			"implicit-dirs",
			"metadata-cache:negative-ttl-secs:0",
			"metadata-cache:ttl-secs:-1",
			"file-cache:cache-file-for-range-read:true",
			"file-system:kernel-list-cache-ttl-secs:-1",
			"read_ahead_kb=1024",
		},
	}

	testPVConfig = clientset.FakePVConfig{
		Annotations: map[string]string{
			"gke-gcsfuse/bucket-scan-status":            "completed",
			"gke-gcsfuse/bucket-scan-num-objects":       "1000",
			"gke-gcsfuse/bucket-scan-total-size-bytes":  "1000000000",
			"gke-gcsfuse/bucket-scan-last-updated-time": "2025-10-08T22:17:48Z",
		},
		SCName: "gcsfusecsi-training",
	}

	testNodeConfig = clientset.FakeNodeConfig{
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceMemory:           resource.MustParse("2Gi"),
				corev1.ResourceEphemeralStorage: resource.MustParse("20Gi"),
			},
		},
	}

	testPodConfig = clientset.FakePodConfig{
		SidecarLimits: corev1.ResourceList{
			corev1.ResourceMemory:           resource.MustParse("1Gi"),
			corev1.ResourceEphemeralStorage: resource.MustParse("10Gi"),
		},
	}

	csiDriverVolumeAttributeKeys = map[string]struct{}{
		"mountOptions":                   {},
		"fileCacheCapacity":              {},
		"fileCacheForRangeRead":          {},
		"metadataStatCacheCapacity":      {},
		"metadataCacheTTLSeconds":        {},
		"gcsfuseLoggingSeverity":         {},
		"skipCSIBucketAccessCheck":       {},
		"hostNetworkPodKSA":              {},
		"identityProvider":               {},
		"disableMetrics":                 {},
		"identityPool":                   {},
		"enableCloudProfilerForSidecar":  {},
		"gcsfuseMetadataPrefetchOnMount": {},
	}
)

const (
	testTargetPath = "/var/lib/kubelet/pods/pod-id/volumes/kubernetes.io~csi/test-pv/mount"
)

// PVConfigBuilder helps create FakePVConfig instances for tests.
type PVConfigBuilder struct {
	config clientset.FakePVConfig
}

// NewPVConfigBuilder initializes a builder with default testPVConfig values.
func NewPVConfigBuilder() *PVConfigBuilder {
	// Clone to avoid modifying the global variable
	cfg := testPVConfig
	cfg.Annotations = make(map[string]string)
	for k, v := range testPVConfig.Annotations {
		cfg.Annotations[k] = v
	}
	return &PVConfigBuilder{config: cfg}
}

// WithAnnotations sets the Annotations field.
func (b *PVConfigBuilder) WithAnnotations(annotations map[string]string) *PVConfigBuilder {
	b.config.Annotations = annotations
	return b
}

// WithSCName sets the SCName field.
func (b *PVConfigBuilder) WithSCName(scName string) *PVConfigBuilder {
	b.config.SCName = scName
	return b
}

// WithName sets the Name field.
func (b *PVConfigBuilder) WithName(name string) *PVConfigBuilder {
	b.config.Name = name
	return b
}

// Build returns the final FakePVConfig.
func (b *PVConfigBuilder) Build() clientset.FakePVConfig {
	return b.config
}

// SCConfigBuilder helps create FakeSCConfig instances for tests.
type SCConfigBuilder struct {
	config clientset.FakeSCConfig
}

// NewSCConfigBuilder initializes a builder with default testSCConfig values.
func NewSCConfigBuilder() *SCConfigBuilder {
	// Clone to avoid modifying the global variable
	cfg := testSCConfig
	cfg.Parameters = make(map[string]string)
	for k, v := range testSCConfig.Parameters {
		cfg.Parameters[k] = v
	}
	cfg.MountOptions = append([]string(nil), testSCConfig.MountOptions...)
	cfg.Labels = make(map[string]string)
	for k, v := range testSCConfig.Labels {
		cfg.Labels[k] = v
	}
	return &SCConfigBuilder{config: cfg}
}

// WithParameters sets the Parameters field.
func (b *SCConfigBuilder) WithParameters(params map[string]string) *SCConfigBuilder {
	b.config.Parameters = params
	return b
}

// WithoutParameter removes a key from the Parameters map.
func (b *SCConfigBuilder) WithoutParameter(key string) *SCConfigBuilder {
	if b.config.Parameters != nil {
		delete(b.config.Parameters, key)
	}
	return b
}

// WithParameter sets a specific key-value pair in the Parameters map.
func (b *SCConfigBuilder) WithParameter(key, value string) *SCConfigBuilder {
	if b.config.Parameters == nil {
		b.config.Parameters = make(map[string]string)
	}
	b.config.Parameters[key] = value
	return b
}

// WithName sets the Name field.
func (b *SCConfigBuilder) WithName(name string) *SCConfigBuilder {
	b.config.Name = name
	return b
}

// Build returns the final FakeSCConfig.
func (b *SCConfigBuilder) Build() clientset.FakeSCConfig {
	return b.config
}

// NodeConfigBuilder helps create FakeNodeConfig instances for tests.
type NodeConfigBuilder struct {
	config clientset.FakeNodeConfig
}

// NewNodeConfigBuilder initializes a builder with default testNodeConfig values.
func NewNodeConfigBuilder() *NodeConfigBuilder {
	// Clone to avoid modifying the global variable
	cfg := testNodeConfig
	return &NodeConfigBuilder{config: cfg}
}

// Build returns the final FakeNodeConfig.
func (b *NodeConfigBuilder) Build() clientset.FakeNodeConfig {
	return b.config
}

// PodConfigBuilder helps create FakePodConfig instances for tests.
type PodConfigBuilder struct {
	config clientset.FakePodConfig
}

// NewPodConfigBuilder initializes a builder with default testPodConfig values.
func NewPodConfigBuilder() *PodConfigBuilder {
	// Clone to avoid modifying the global variable
	cfg := testPodConfig
	return &PodConfigBuilder{config: cfg}
}

// WithAnnotations sets the Annotations field.
func (b *PodConfigBuilder) WithAnnotations(annotations map[string]string) *PodConfigBuilder {
	b.config.Annotations = annotations
	return b
}

// Build returns the final FakePodConfig.
func (b *PodConfigBuilder) Build() clientset.FakePodConfig {
	return b.config
}

func TestBuildProfileConfig(t *testing.T) {
	errUnexpectedGetPV := errors.New("unexpected GetPV call")
	tests := []struct {
		name          string
		v2Flag        bool
		targetPath    string
		volumeContext map[string]string
		isEphemeral   bool
		getPVErr      error
		getSCErr      error
		pvConfig      clientset.FakePVConfig
		scConfig      clientset.FakeSCConfig
		nodeName      string
		nodeConfig    clientset.FakeNodeConfig
		podConfig     clientset.FakePodConfig
		wantErr       bool
		wantErrCode   codes.Code
		wantConfig    *ProfileConfig
	}{
		{
			name:       "TestBuildProfileConfig - Should build config successfully",
			targetPath: testTargetPath,
			wantErr:    false,
			pvConfig:   NewPVConfigBuilder().WithName("test-pv").Build(),
			scConfig:   NewSCConfigBuilder().Build(),
			nodeName:   "test-node",
			nodeConfig: NewNodeConfigBuilder().Build(),
			podConfig:  NewPodConfigBuilder().Build(),
			wantConfig: &ProfileConfig{
				pvDetails: &pvDetails{
					name:           "test-pv",
					numObjects:     1000,
					totalSizeBytes: 1000000000,
				},
				scDetails: &scDetails{
					fileCacheMediumPriority: map[string][]string{
						"general_purpose": {"ram", "lssd"},
						"gpu":             {"ram", "lssd"},
						"tpu":             {"ram"},
					},
					fuseMemoryAllocatableFactor:           0.7,
					fuseEphemeralStorageAllocatableFactor: 0.85,
					volumeAttributes: map[string]string{
						"mountOptions":                   "1",
						"fileCacheCapacity":              "2",
						"fileCacheForRangeRead":          "3",
						"metadataStatCacheCapacity":      "4",
						"metadataCacheTTLSeconds":        "5",
						"gcsfuseLoggingSeverity":         "6",
						"skipCSIBucketAccessCheck":       "7",
						"hostNetworkPodKSA":              "8",
						"identityProvider":               "9",
						"disableMetrics":                 "10",
						"identityPool":                   "11",
						"enableCloudProfilerForSidecar":  "12",
						"gcsfuseMetadataPrefetchOnMount": "13",
					},
					mountOptions: []string{
						"implicit-dirs",
						"metadata-cache:negative-ttl-secs:0",
						"metadata-cache:ttl-secs:-1",
						"file-cache:cache-file-for-range-read:true",
						"file-system:kernel-list-cache-ttl-secs:-1",
						"read_ahead_kb=1024",
					},
				},
				nodeDetails: &nodeDetails{
					name: "test-node",
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           2 * 1024 * 1024 * 1024,
						ephemeralStorageBytes: 20 * 1024 * 1024 * 1024,
					},
					nodeType: "general_purpose",
				},
				podDetails: &podDetails{
					namespace:     "default",
					name:          "test-pod",
					containerName: webhook.GcsFuseSidecarName,
					containerLimits: &parsedResourceList{
						memoryBytes:           1024 * 1024 * 1024,
						ephemeralStorageBytes: 10 * 1024 * 1024 * 1024,
					},
					hasEphemeralFileCacheMount: true,
					hasRAMFileCacheMount:       true,
				},
			},
		},
		{
			name:       "TestBuildProfileConfig - Should fail with invalid target path",
			targetPath: "/tmp/invalidpath",
			wantErr:    true,
			pvConfig:   NewPVConfigBuilder().Build(),
			scConfig:   NewSCConfigBuilder().Build(),
			nodeConfig: NewNodeConfigBuilder().Build(),
			podConfig:  NewPodConfigBuilder().Build(),
		},
		{
			name:       "TestBuildProfileConfig - Should fail if PV annotations missing",
			targetPath: testTargetPath,
			pvConfig:   NewPVConfigBuilder().WithAnnotations(nil).Build(),
			scConfig:   NewSCConfigBuilder().Build(),
			nodeConfig: NewNodeConfigBuilder().Build(),
			podConfig:  NewPodConfigBuilder().Build(),
			wantErr:    true,
		},
		{
			name:       "TestBuildProfileConfig - Should fail if pod is nil",
			targetPath: testTargetPath,
			pvConfig:   NewPVConfigBuilder().WithName("test-pv").Build(),
			scConfig:   NewSCConfigBuilder().Build(),
			nodeName:   "test-node",
			nodeConfig: NewNodeConfigBuilder().Build(),
			podConfig:  clientset.FakePodConfig{},
			wantErr:    true,
		},
		{
			name:       "TestBuildProfileConfig - Should return nil profile if SC missing",
			pvConfig:   NewPVConfigBuilder().WithSCName("").Build(),
			scConfig:   NewSCConfigBuilder().Build(),
			nodeConfig: NewNodeConfigBuilder().Build(),
			podConfig:  NewPodConfigBuilder().Build(),
			targetPath: testTargetPath,
			wantConfig: nil,
			wantErr:    false,
		},
		{
			name:       "TestBuildProfileConfig - Should return nil profile if PV missing",
			pvConfig:   clientset.FakePVConfig{},
			scConfig:   NewSCConfigBuilder().Build(),
			nodeConfig: NewNodeConfigBuilder().Build(),
			podConfig:  NewPodConfigBuilder().Build(),
			targetPath: testTargetPath,
			wantConfig: nil,
			wantErr:    false,
		},
		{
			name:   "flag on and PV has no scan annotations - should build V2 config",
			v2Flag: true, targetPath: testTargetPath, nodeName: "test-node",
			pvConfig:   NewPVConfigBuilder().WithName("test-pv").WithAnnotations(nil).Build(),
			scConfig:   NewSCConfigBuilder().WithParameters(map[string]string{}).Build(),
			nodeConfig: NewNodeConfigBuilder().Build(),
			podConfig:  NewPodConfigBuilder().Build(),
			wantConfig: &ProfileConfig{
				useProfilesV2: true, pvDetails: &pvDetails{name: "test-pv"},
				scDetails: &scDetails{
					fileCacheMediumPriority: map[string][]string{}, fuseMemoryAllocatableFactor: 0.7, fuseEphemeralStorageAllocatableFactor: 0.85,
					volumeAttributes: map[string]string{}, mountOptions: testSCConfig.MountOptions,
				},
				nodeDetails: &nodeDetails{
					name: "test-node", nodeType: "general_purpose",
					nodeAllocatables: &parsedResourceList{memoryBytes: 2 * 1024 * 1024 * 1024, ephemeralStorageBytes: 20 * 1024 * 1024 * 1024},
				},
				podDetails: &podDetails{
					namespace: "default", name: "test-pod", containerName: webhook.GcsFuseSidecarName,
					containerLimits:            &parsedResourceList{memoryBytes: 1024 * 1024 * 1024, ephemeralStorageBytes: 10 * 1024 * 1024 * 1024},
					hasEphemeralFileCacheMount: true, hasRAMFileCacheMount: true,
				},
			},
		},
		{
			name:   "flag on with storageClassName and PV overrides in VolumeContext - should build V2 config without GetPV",
			v2Flag: true, targetPath: testTargetPath, nodeName: "test-node", getPVErr: errUnexpectedGetPV,
			volumeContext: map[string]string{
				webhook.GcsfuseStorageClassNameVolumeAttribute: "test-sc",
				fuseFileCacheMediumPriorityKey:                 "gpu:lssd",
				fuseMemoryAllocatableFactorKey:                 "0.5",
				fuseEphemeralStorageAllocatableFactorKey:       "0.4",
			},
			scConfig:   NewSCConfigBuilder().WithName("test-sc").Build(),
			nodeConfig: NewNodeConfigBuilder().Build(),
			podConfig:  NewPodConfigBuilder().Build(),
			wantConfig: &ProfileConfig{
				useProfilesV2: true, pvDetails: &pvDetails{name: "test-pv"},
				scDetails: &scDetails{
					fileCacheMediumPriority: map[string][]string{"gpu": {"lssd"}}, fuseMemoryAllocatableFactor: 0.5, fuseEphemeralStorageAllocatableFactor: 0.4,
					volumeAttributes: map[string]string{
						"mountOptions":                   "1",
						"fileCacheCapacity":              "2",
						"fileCacheForRangeRead":          "3",
						"metadataStatCacheCapacity":      "4",
						"metadataCacheTTLSeconds":        "5",
						"gcsfuseLoggingSeverity":         "6",
						"skipCSIBucketAccessCheck":       "7",
						"hostNetworkPodKSA":              "8",
						"identityProvider":               "9",
						"disableMetrics":                 "10",
						"identityPool":                   "11",
						"enableCloudProfilerForSidecar":  "12",
						"gcsfuseMetadataPrefetchOnMount": "13",
					},
					mountOptions: testSCConfig.MountOptions,
				},
				nodeDetails: &nodeDetails{
					name: "test-node", nodeType: "general_purpose",
					nodeAllocatables: &parsedResourceList{memoryBytes: 2 * 1024 * 1024 * 1024, ephemeralStorageBytes: 20 * 1024 * 1024 * 1024},
				},
				podDetails: &podDetails{
					namespace: "default", name: "test-pod", containerName: webhook.GcsFuseSidecarName,
					containerLimits:            &parsedResourceList{memoryBytes: 1024 * 1024 * 1024, ephemeralStorageBytes: 10 * 1024 * 1024 * 1024},
					hasEphemeralFileCacheMount: true, hasRAMFileCacheMount: true,
				},
			},
		},
		{
			name:   "flag on with whitespace storageClassName in VolumeContext - should fall back to GetPV",
			v2Flag: true, targetPath: testTargetPath, nodeName: "test-node",
			volumeContext: map[string]string{webhook.GcsfuseStorageClassNameVolumeAttribute: "   "},
			pvConfig:      NewPVConfigBuilder().WithName("test-pv").WithSCName("test-sc").WithAnnotations(nil).Build(),
			scConfig:      NewSCConfigBuilder().WithName("test-sc").WithParameters(map[string]string{}).Build(),
			nodeConfig:    NewNodeConfigBuilder().Build(),
			podConfig:     NewPodConfigBuilder().Build(),
			wantConfig: &ProfileConfig{
				useProfilesV2: true, pvDetails: &pvDetails{name: "test-pv"},
				scDetails: &scDetails{
					fileCacheMediumPriority: map[string][]string{}, fuseMemoryAllocatableFactor: 0.7, fuseEphemeralStorageAllocatableFactor: 0.85,
					volumeAttributes: map[string]string{}, mountOptions: testSCConfig.MountOptions,
				},
				nodeDetails: &nodeDetails{
					name: "test-node", nodeType: "general_purpose",
					nodeAllocatables: &parsedResourceList{memoryBytes: 2 * 1024 * 1024 * 1024, ephemeralStorageBytes: 20 * 1024 * 1024 * 1024},
				},
				podDetails: &podDetails{
					namespace: "default", name: "test-pod", containerName: webhook.GcsFuseSidecarName,
					containerLimits:            &parsedResourceList{memoryBytes: 1024 * 1024 * 1024, ephemeralStorageBytes: 10 * 1024 * 1024 * 1024},
					hasEphemeralFileCacheMount: true, hasRAMFileCacheMount: true,
				},
			},
		},
		{
			name:          "flag on with non-profile storageClassName in VolumeContext - should return nil without GetPV",
			v2Flag:        true,
			targetPath:    testTargetPath,
			getPVErr:      errUnexpectedGetPV,
			volumeContext: map[string]string{webhook.GcsfuseStorageClassNameVolumeAttribute: "non-profile-sc"},
			scConfig:      clientset.FakeSCConfig{Name: "non-profile-sc"},
			nodeConfig:    NewNodeConfigBuilder().Build(),
			podConfig:     NewPodConfigBuilder().Build(),
			wantConfig:    nil,
		},
		{
			name:          "flag on with ephemeral volume and storageClassName in VolumeContext - should return nil without GetPV",
			v2Flag:        true,
			targetPath:    testTargetPath,
			isEphemeral:   true,
			getPVErr:      errUnexpectedGetPV,
			volumeContext: map[string]string{webhook.GcsfuseStorageClassNameVolumeAttribute: "test-sc"},
			scConfig:      NewSCConfigBuilder().WithName("test-sc").Build(),
			nodeConfig:    NewNodeConfigBuilder().Build(),
			podConfig:     NewPodConfigBuilder().Build(),
			wantConfig:    nil,
		},
		{
			name:        "flag on with ephemeral volume without storageClassName - should return nil without GetPV",
			v2Flag:      true,
			targetPath:  testTargetPath,
			isEphemeral: true,
			getPVErr:    errUnexpectedGetPV,
			scConfig:    NewSCConfigBuilder().WithName("test-sc").Build(),
			nodeConfig:  NewNodeConfigBuilder().Build(),
			podConfig:   NewPodConfigBuilder().Build(),
			wantConfig:  nil,
		},
		{
			name:          "flag off with storageClassName in VolumeContext and missing PV - should ignore VolumeContext and return nil",
			targetPath:    testTargetPath,
			getPVErr:      apierrors.NewNotFound(corev1.Resource("persistentvolumes"), "test-pv"),
			volumeContext: map[string]string{webhook.GcsfuseStorageClassNameVolumeAttribute: "test-sc"},
			scConfig:      NewSCConfigBuilder().WithName("test-sc").Build(),
			nodeConfig:    NewNodeConfigBuilder().Build(),
			podConfig:     NewPodConfigBuilder().Build(),
			wantConfig:    nil,
		},
		{
			name:          "missing built-in StorageClass in V2 - should return Unavailable",
			v2Flag:        true,
			targetPath:    testTargetPath,
			getPVErr:      errUnexpectedGetPV,
			getSCErr:      apierrors.NewNotFound(storagev1.Resource("storageclasses"), "gcsfusecsi-training"),
			volumeContext: map[string]string{webhook.GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training"},
			wantErr:       true,
			wantErrCode:   codes.Unavailable,
		},
		{
			name:        "missing built-in StorageClass in V1 - should return Unavailable",
			targetPath:  testTargetPath,
			getSCErr:    apierrors.NewNotFound(storagev1.Resource("storageclasses"), "gcsfusecsi-serving"),
			pvConfig:    clientset.FakePVConfig{Name: "test-pv", SCName: "gcsfusecsi-serving"},
			wantErr:     true,
			wantErrCode: codes.Unavailable,
		},
		{
			name:          "missing non-built-in StorageClass - should return nil",
			v2Flag:        true,
			targetPath:    testTargetPath,
			getPVErr:      errUnexpectedGetPV,
			getSCErr:      apierrors.NewNotFound(storagev1.Resource("storageclasses"), "custom-missing"),
			volumeContext: map[string]string{webhook.GcsfuseStorageClassNameVolumeAttribute: "custom-missing"},
			wantConfig:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := clientset.NewFakeClientset()
			// Check if default-like structs, to avoid creating empty PV/SC
			if !reflect.DeepEqual(tt.pvConfig, clientset.FakePVConfig{}) {
				fakeClient.CreatePV(tt.pvConfig)
			}
			if !reflect.DeepEqual(tt.scConfig, clientset.FakeSCConfig{}) {
				fakeClient.CreateSC(tt.scConfig)
			}
			if !reflect.DeepEqual(tt.nodeConfig, clientset.FakeNodeConfig{}) {
				fakeClient.CreateNode(tt.nodeConfig)
			}
			if !reflect.DeepEqual(tt.podConfig, clientset.FakePodConfig{}) {
				fakeClient.CreatePod(tt.podConfig)
			}

			var pod *corev1.Pod
			if !reflect.DeepEqual(tt.podConfig, clientset.FakePodConfig{}) {
				pod, _ = fakeClient.GetPod("default", "test-pod")
			}

			fakeClient.GetPVErr = tt.getPVErr
			fakeClient.GetSCErr = tt.getSCErr

			got, err := BuildProfileConfig(&BuildProfileConfigParams{
				TargetPath:          tt.targetPath,
				Clientset:           fakeClient,
				VolumeAttributeKeys: csiDriverVolumeAttributeKeys,
				NodeName:            tt.nodeName,
				ContainerName:       webhook.GcsFuseSidecarName,
				Pod:                 pod,
				EnableProfilesV2:    tt.v2Flag,
				VolumeContext:       tt.volumeContext,
				IsEphemeral:         tt.isEphemeral,
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("BuildProfileConfig() error = %v, wantErr %v", err, tt.wantErr)
			}

			if tt.wantErr {
				if tt.wantErrCode != codes.OK && status.Code(err) != tt.wantErrCode {
					t.Errorf("BuildProfileConfig() code = %v, want %v (err: %v)", status.Code(err), tt.wantErrCode, err)
				}
				return
			}

			opts := []cmp.Option{
				cmp.AllowUnexported(ProfileConfig{}, pvDetails{}, nodeDetails{}, parsedResourceList{}, scDetails{}, podDetails{}),
			}
			if diff := cmp.Diff(tt.wantConfig, got, opts...); diff != "" {
				t.Errorf("BuildProfileConfig() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestBuildNodeDetails(t *testing.T) {
	tests := []struct {
		name    string
		node    *corev1.Node
		want    *nodeDetails
		wantErr bool
	}{
		{
			name: "TestBuildNodeDetails - General purpose node",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
				Status: corev1.NodeStatus{
					Allocatable: corev1.ResourceList{
						corev1.ResourceMemory:           resource.MustParse("2Gi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("20Gi"),
					},
				},
			},
			want: &nodeDetails{
				name:     "test-node",
				nodeType: nodeTypeGeneralPurpose,
				nodeAllocatables: &parsedResourceList{
					memoryBytes:           2 * 1024 * 1024 * 1024,
					ephemeralStorageBytes: 20 * 1024 * 1024 * 1024,
				},
			},
		},
		{
			name: "TestBuildNodeDetails - GPU node",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "gpu-node"},
				Status: corev1.NodeStatus{
					Allocatable: corev1.ResourceList{
						corev1.ResourceMemory:           resource.MustParse("2Gi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("20Gi"),
						nvidiaGpuResourceName:           resource.MustParse("1"),
					},
				},
			},
			want: &nodeDetails{
				name:     "gpu-node",
				nodeType: nodeTypeGPU,
				nodeAllocatables: &parsedResourceList{
					memoryBytes:           2 * 1024 * 1024 * 1024,
					ephemeralStorageBytes: 20 * 1024 * 1024 * 1024,
				},
			},
		},
		{
			name: "TestBuildNodeDetails - TPU node",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "tpu-node"},
				Status: corev1.NodeStatus{
					Allocatable: corev1.ResourceList{
						corev1.ResourceMemory:           resource.MustParse("2Gi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("20Gi"),
						googleTpuResourceName:           resource.MustParse("1"),
					},
				},
			},
			want: &nodeDetails{
				name:     "tpu-node",
				nodeType: nodeTypeTPU,
				nodeAllocatables: &parsedResourceList{
					memoryBytes:           2 * 1024 * 1024 * 1024,
					ephemeralStorageBytes: 20 * 1024 * 1024 * 1024,
				},
			},
		},
		{
			name: "TestBuildNodeDetails - Node with Local SSD annotation",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "lssd-node",
					Annotations: map[string]string{
						gkeAppliedNodeLabelsAnnotationKey: ephemeralStorageLocalSSDLabelKey + "=" + util.TrueStr,
					},
				},
				Status: corev1.NodeStatus{
					Allocatable: corev1.ResourceList{
						corev1.ResourceMemory:           resource.MustParse("1Gi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("10Gi"),
					},
				},
			},
			want: &nodeDetails{
				name:     "lssd-node",
				nodeType: nodeTypeGeneralPurpose,
				nodeAllocatables: &parsedResourceList{
					memoryBytes:           1 * 1024 * 1024 * 1024,
					ephemeralStorageBytes: 10 * 1024 * 1024 * 1024,
				},
				hasLocalSSDEphemeralStorageAnnotation: true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildNodeDetails(tt.node)
			if (err != nil) != tt.wantErr {
				t.Fatalf("buildNodeDetails() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if diff := cmp.Diff(tt.want, got, cmp.AllowUnexported(nodeDetails{}, parsedResourceList{})); diff != "" {
				t.Errorf("buildNodeDetails() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestBuildPodDetails(t *testing.T) {
	validLimits := corev1.ResourceList{
		corev1.ResourceMemory:           resource.MustParse("256Mi"),
		corev1.ResourceEphemeralStorage: resource.MustParse("5Gi"),
	}

	tests := []struct {
		name            string
		pod             *corev1.Pod
		isInitContainer bool
		want            *podDetails
		wantErr         bool
	}{
		{
			name: "TestBuildPodDetails - Should parse sidecar in Containers",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "other-container"},
						{
							Name:      webhook.GcsFuseSidecarName,
							Resources: corev1.ResourceRequirements{Limits: validLimits},
						},
					},
				},
			},
			isInitContainer: false,
			want: &podDetails{
				namespace:     "default",
				name:          "test-pod",
				containerName: webhook.GcsFuseSidecarName,
				containerLimits: &parsedResourceList{
					memoryBytes:           256 * 1024 * 1024,
					ephemeralStorageBytes: 5 * 1024 * 1024 * 1024,
				},
			},
		},
		{
			name: "TestBuildPodDetails - Should parse sidecar in InitContainers",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "init-pod", Namespace: "kube-system"},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{
							Name:      webhook.GcsFuseSidecarName,
							Resources: corev1.ResourceRequirements{Limits: validLimits},
						},
					},
					Containers: []corev1.Container{{Name: "main-container"}},
				},
			},
			isInitContainer: true,
			want: &podDetails{
				namespace:     "kube-system",
				name:          "init-pod",
				containerName: webhook.GcsFuseSidecarName,
				containerLimits: &parsedResourceList{
					memoryBytes:           256 * 1024 * 1024,
					ephemeralStorageBytes: 5 * 1024 * 1024 * 1024,
				},
			},
		},
		{
			name: "TestBuildPodDetails - Should return empty sidecar limits if sidecar not found",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "no-sidecar-pod", Namespace: "default"},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "other-container"}},
				},
			},
			isInitContainer: false,
			want: &podDetails{
				namespace:       "default",
				name:            "no-sidecar-pod",
				containerName:   webhook.GcsFuseSidecarName,
				containerLimits: &parsedResourceList{}, // Expect empty
			},
		},
		{
			name: "TestBuildPodDetails - Should record file cache volume mounts by MountPath",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "cache-pod", Namespace: "default"},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{
						Name: webhook.GcsFuseSidecarName,
						VolumeMounts: []corev1.VolumeMount{
							{Name: "custom-ephemeral-name", MountPath: webhook.SidecarContainerFileCacheEphemeralDiskVolumeMountPath},
							{Name: "custom-ram-name", MountPath: webhook.SidecarContainerFileCacheRamDiskVolumeMountPath},
						},
					}},
				},
			},
			isInitContainer: true,
			want: &podDetails{
				namespace:                  "default",
				name:                       "cache-pod",
				containerName:              webhook.GcsFuseSidecarName,
				containerLimits:            &parsedResourceList{},
				hasEphemeralFileCacheMount: true,
				hasRAMFileCacheMount:       true,
			},
		},
		{
			name: "TestBuildPodDetails - Should ignore read-only mounts and accept a trailing slash",
			pod: &corev1.Pod{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: webhook.GcsFuseSidecarName,
					VolumeMounts: []corev1.VolumeMount{
						{Name: "ephemeral", MountPath: webhook.SidecarContainerFileCacheEphemeralDiskVolumeMountPath, ReadOnly: true},
						{Name: "ram", MountPath: webhook.SidecarContainerFileCacheRamDiskVolumeMountPath + "/"},
					},
				}},
			}},
			want: &podDetails{
				containerName:        webhook.GcsFuseSidecarName,
				containerLimits:      &parsedResourceList{},
				hasRAMFileCacheMount: true,
			},
		},
		{
			name:    "TestBuildPodDetails - Should return an error for a nil Pod",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildPodDetails(tt.isInitContainer, webhook.GcsFuseSidecarName, tt.pod)
			if (err != nil) != tt.wantErr {
				t.Fatalf("buildPodDetails() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if diff := cmp.Diff(tt.want, got, cmp.AllowUnexported(podDetails{}, parsedResourceList{})); diff != "" {
				t.Errorf("buildPodDetails() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestBuildSCDetails(t *testing.T) {
	defaultSC := NewSCConfigBuilder().Build()
	defaultParams := defaultSC.Parameters
	defaultMountOptions := defaultSC.MountOptions

	tests := []struct {
		name             string
		sc               *storagev1.StorageClass
		volumeAttributes map[string]string
		useV2            bool
		want             *scDetails
		wantErr          bool
	}{
		{
			name: "TestBuildSCDetails - Valid StorageClass",
			sc: &storagev1.StorageClass{
				ObjectMeta:   metav1.ObjectMeta{Name: "test-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
				Parameters:   defaultParams,
				MountOptions: defaultMountOptions,
			},
			want: &scDetails{
				fileCacheMediumPriority: map[string][]string{
					"general_purpose": {"ram", "lssd"},
					"gpu":             {"ram", "lssd"},
					"tpu":             {"ram"},
				},
				fuseMemoryAllocatableFactor:           0.7,
				fuseEphemeralStorageAllocatableFactor: 0.85,
				volumeAttributes: map[string]string{
					"mountOptions":                   "1",
					"fileCacheCapacity":              "2",
					"fileCacheForRangeRead":          "3",
					"metadataStatCacheCapacity":      "4",
					"metadataCacheTTLSeconds":        "5",
					"gcsfuseLoggingSeverity":         "6",
					"skipCSIBucketAccessCheck":       "7",
					"hostNetworkPodKSA":              "8",
					"identityProvider":               "9",
					"disableMetrics":                 "10",
					"identityPool":                   "11",
					"enableCloudProfilerForSidecar":  "12",
					"gcsfuseMetadataPrefetchOnMount": "13",
				},
				mountOptions: defaultMountOptions,
			},
		},
		{
			name: "TestBuildSCDetails - Nil Parameters",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "nil-params-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
			},
			wantErr: true,
		},
		{
			name: "TestBuildSCDetails - Missing fuseFileCacheMediumPriority - Should use default value",
			sc: &storagev1.StorageClass{
				ObjectMeta:   metav1.ObjectMeta{Name: "missing-priority-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
				Parameters:   NewSCConfigBuilder().WithoutParameter("fuseFileCacheMediumPriority").Build().Parameters,
				MountOptions: defaultMountOptions,
			},
			want: &scDetails{
				fileCacheMediumPriority: map[string][]string{
					"general_purpose": {"ram", "lssd"},
					"gpu":             {"ram", "lssd"},
					"tpu":             {"ram"},
				},
				fuseMemoryAllocatableFactor:           0.7,
				fuseEphemeralStorageAllocatableFactor: 0.85,
				volumeAttributes: map[string]string{
					"mountOptions":                   "1",
					"fileCacheCapacity":              "2",
					"fileCacheForRangeRead":          "3",
					"metadataStatCacheCapacity":      "4",
					"metadataCacheTTLSeconds":        "5",
					"gcsfuseLoggingSeverity":         "6",
					"skipCSIBucketAccessCheck":       "7",
					"hostNetworkPodKSA":              "8",
					"identityProvider":               "9",
					"disableMetrics":                 "10",
					"identityPool":                   "11",
					"enableCloudProfilerForSidecar":  "12",
					"gcsfuseMetadataPrefetchOnMount": "13",
				},
				mountOptions: defaultMountOptions,
			},
		},
		{
			name: "TestBuildSCDetails - Invalid fuseFileCacheMediumPriority",
			sc: &storagev1.StorageClass{
				ObjectMeta:   metav1.ObjectMeta{Name: "invalid-priority-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
				Parameters:   NewSCConfigBuilder().WithParameter("fuseFileCacheMediumPriority", "gpu:ram,:bad").Build().Parameters,
				MountOptions: defaultMountOptions,
			},
			wantErr: true,
		},
		{
			name: "TestBuildSCDetails - Missing fuseMemoryAllocatableFactor - Should use default value",
			sc: &storagev1.StorageClass{
				ObjectMeta:   metav1.ObjectMeta{Name: "missing-mem-factor-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
				Parameters:   NewSCConfigBuilder().WithoutParameter("fuseMemoryAllocatableFactor").Build().Parameters,
				MountOptions: defaultMountOptions,
			},
			want: &scDetails{
				fileCacheMediumPriority: map[string][]string{
					"general_purpose": {"ram", "lssd"},
					"gpu":             {"ram", "lssd"},
					"tpu":             {"ram"},
				},
				fuseMemoryAllocatableFactor:           0.7,
				fuseEphemeralStorageAllocatableFactor: 0.85,
				volumeAttributes: map[string]string{
					"mountOptions":                   "1",
					"fileCacheCapacity":              "2",
					"fileCacheForRangeRead":          "3",
					"metadataStatCacheCapacity":      "4",
					"metadataCacheTTLSeconds":        "5",
					"gcsfuseLoggingSeverity":         "6",
					"skipCSIBucketAccessCheck":       "7",
					"hostNetworkPodKSA":              "8",
					"identityProvider":               "9",
					"disableMetrics":                 "10",
					"identityPool":                   "11",
					"enableCloudProfilerForSidecar":  "12",
					"gcsfuseMetadataPrefetchOnMount": "13",
				},
				mountOptions: defaultMountOptions,
			},
		},
		{
			name: "TestBuildSCDetails - PV override",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "missing-mem-factor-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
				Parameters: NewSCConfigBuilder().
					WithoutParameter("fuseMemoryAllocatableFactor").
					WithoutParameter("fuseEphemeralStorageAllocatableFactor").
					WithoutParameter("fuseFileCacheMediumPriority").
					Build().Parameters,
				MountOptions: defaultMountOptions,
			},
			volumeAttributes: map[string]string{
				"fuseMemoryAllocatableFactor":           "0.2",
				"fuseEphemeralStorageAllocatableFactor": "0.3",
				"fuseFileCacheMediumPriority":           "general_purpose:ram,gpu:ram,tpu:ram",
			},
			want: &scDetails{
				fileCacheMediumPriority: map[string][]string{
					"general_purpose": {"ram"},
					"gpu":             {"ram"},
					"tpu":             {"ram"},
				},
				fuseMemoryAllocatableFactor:           0.2,
				fuseEphemeralStorageAllocatableFactor: 0.3,
				volumeAttributes: map[string]string{
					"mountOptions":                   "1",
					"fileCacheCapacity":              "2",
					"fileCacheForRangeRead":          "3",
					"metadataStatCacheCapacity":      "4",
					"metadataCacheTTLSeconds":        "5",
					"gcsfuseLoggingSeverity":         "6",
					"skipCSIBucketAccessCheck":       "7",
					"hostNetworkPodKSA":              "8",
					"identityProvider":               "9",
					"disableMetrics":                 "10",
					"identityPool":                   "11",
					"enableCloudProfilerForSidecar":  "12",
					"gcsfuseMetadataPrefetchOnMount": "13",
				},
				mountOptions: defaultMountOptions,
			},
		},
		{
			name: "TestBuildSCDetails - Invalid fuseMemoryAllocatableFactor",
			sc: &storagev1.StorageClass{
				ObjectMeta:   metav1.ObjectMeta{Name: "invalid-mem-factor-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
				Parameters:   NewSCConfigBuilder().WithParameter("fuseMemoryAllocatableFactor", "-0.1").Build().Parameters,
				MountOptions: defaultMountOptions,
			},
			wantErr: true,
		},
		{
			name: "TestBuildSCDetails - Missing fuseEphemeralStorageAllocatableFactor - Should use default value",
			sc: &storagev1.StorageClass{
				ObjectMeta:   metav1.ObjectMeta{Name: "missing-storage-factor-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
				Parameters:   NewSCConfigBuilder().WithoutParameter("fuseEphemeralStorageAllocatableFactor").Build().Parameters,
				MountOptions: defaultMountOptions,
			},
			want: &scDetails{
				fileCacheMediumPriority: map[string][]string{
					"general_purpose": {"ram", "lssd"},
					"gpu":             {"ram", "lssd"},
					"tpu":             {"ram"},
				},
				fuseMemoryAllocatableFactor:           0.7,
				fuseEphemeralStorageAllocatableFactor: 0.85,
				volumeAttributes: map[string]string{
					"mountOptions":                   "1",
					"fileCacheCapacity":              "2",
					"fileCacheForRangeRead":          "3",
					"metadataStatCacheCapacity":      "4",
					"metadataCacheTTLSeconds":        "5",
					"gcsfuseLoggingSeverity":         "6",
					"skipCSIBucketAccessCheck":       "7",
					"hostNetworkPodKSA":              "8",
					"identityProvider":               "9",
					"disableMetrics":                 "10",
					"identityPool":                   "11",
					"enableCloudProfilerForSidecar":  "12",
					"gcsfuseMetadataPrefetchOnMount": "13",
				},
				mountOptions: defaultMountOptions,
			},
		},
		{
			name: "TestBuildSCDetails - Invalid fuseEphemeralStorageAllocatableFactor",
			sc: &storagev1.StorageClass{
				ObjectMeta:   metav1.ObjectMeta{Name: "invalid-storage-factor-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
				Parameters:   NewSCConfigBuilder().WithParameter("fuseEphemeralStorageAllocatableFactor", "abc").Build().Parameters,
				MountOptions: defaultMountOptions,
			},
			wantErr: true,
		},
		{
			name: "TestBuildSCDetails - Only keep relevant volume attributes",
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "extra-params-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
				Parameters: map[string]string{
					"fuseFileCacheMediumPriority":           "general_purpose:ram",
					"fuseMemoryAllocatableFactor":           "0.1",
					"fuseEphemeralStorageAllocatableFactor": "0.1",
					"fileCacheCapacity":                     "10Gi", // Keep
					"unknownParameter":                      "should-be-ignored",
				},
				MountOptions: defaultMountOptions,
			},
			want: &scDetails{
				fileCacheMediumPriority: map[string][]string{
					"general_purpose": {"ram"},
				},
				fuseMemoryAllocatableFactor:           0.1,
				fuseEphemeralStorageAllocatableFactor: 0.1,
				volumeAttributes: map[string]string{
					"fileCacheCapacity": "10Gi",
				},
				mountOptions: defaultMountOptions,
			},
		},
		{
			name:  "TestBuildSCDetails - V2 missing fuseFileCacheMediumPriority - Should return empty priority map",
			useV2: true,
			sc: &storagev1.StorageClass{
				ObjectMeta:   metav1.ObjectMeta{Name: "v2-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
				Parameters:   map[string]string{"skipCSIBucketAccessCheck": "true"},
				MountOptions: defaultMountOptions,
			},
			want: &scDetails{
				fileCacheMediumPriority:               map[string][]string{},
				fuseMemoryAllocatableFactor:           0.7,
				fuseEphemeralStorageAllocatableFactor: 0.85,
				volumeAttributes:                      map[string]string{"skipCSIBucketAccessCheck": "true"},
				mountOptions:                          defaultMountOptions,
			},
		},
		{
			name:  "TestBuildSCDetails - V2 volumeAttributes override conflicting SC parameters",
			useV2: true,
			volumeAttributes: map[string]string{
				"fuseMemoryAllocatableFactor":           "0.2",
				"fuseEphemeralStorageAllocatableFactor": "0.3",
				"fuseFileCacheMediumPriority":           "gpu:lssd",
			},
			sc: &storagev1.StorageClass{
				ObjectMeta:   metav1.ObjectMeta{Name: "v2-sc", Labels: map[string]string{"gke-gcsfuse/profile": "true"}},
				Parameters:   defaultParams,
				MountOptions: defaultMountOptions,
			},
			want: &scDetails{
				fileCacheMediumPriority:               map[string][]string{"gpu": {"lssd"}},
				fuseMemoryAllocatableFactor:           0.2,
				fuseEphemeralStorageAllocatableFactor: 0.3,
				volumeAttributes: map[string]string{
					"mountOptions":                   "1",
					"fileCacheCapacity":              "2",
					"fileCacheForRangeRead":          "3",
					"metadataStatCacheCapacity":      "4",
					"metadataCacheTTLSeconds":        "5",
					"gcsfuseLoggingSeverity":         "6",
					"skipCSIBucketAccessCheck":       "7",
					"hostNetworkPodKSA":              "8",
					"identityProvider":               "9",
					"disableMetrics":                 "10",
					"identityPool":                   "11",
					"enableCloudProfilerForSidecar":  "12",
					"gcsfuseMetadataPrefetchOnMount": "13",
				},
				mountOptions: defaultMountOptions,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildSCDetails(tt.volumeAttributes, tt.sc, csiDriverVolumeAttributeKeys, tt.useV2)
			if (err != nil) != tt.wantErr {
				t.Fatalf("buildSCDetails() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if diff := cmp.Diff(tt.want, got, cmp.AllowUnexported(scDetails{})); diff != "" {
				t.Errorf("buildSCDetails() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestParseFileCacheMediumPriority(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    map[string][]string
		wantErr bool
	}{
		{
			name:    "TestParseFileCacheMediumPriority - Should handle empty string",
			input:   "",
			want:    map[string][]string{},
			wantErr: false,
		},
		{
			name:    "TestParseFileCacheMediumPriority - Should parse single type single medium",
			input:   "general_purpose:ram",
			want:    map[string][]string{"general_purpose": {"ram"}},
			wantErr: false,
		},
		{
			name:    "TestParseFileCacheMediumPriority - Should parse single type multiple mediums",
			input:   "general_purpose:ram|lssd",
			want:    map[string][]string{"general_purpose": {"ram", "lssd"}},
			wantErr: false,
		},
		{
			name:  "TestParseFileCacheMediumPriority - Should parse multiple types",
			input: "general_purpose:ram|lssd,gpu:ram,tpu:ram",
			want: map[string][]string{
				"general_purpose": {"ram", "lssd"},
				"gpu":             {"ram"},
				"tpu":             {"ram"},
			},
			wantErr: false,
		},
		{
			name:  "TestParseFileCacheMediumPriority - Should handle spaces",
			input: "  general_purpose : ram | lssd , gpu:ram ",
			want: map[string][]string{
				"general_purpose": {"ram", "lssd"},
				"gpu":             {"ram"},
			},
			wantErr: false,
		},
		{
			name:    "TestParseFileCacheMediumPriority - Should handle empty medium list",
			input:   "general_purpose:",
			want:    map[string][]string{"general_purpose": nil},
			wantErr: false,
		},
		{
			name:    "TestParseFileCacheMediumPriority - Should ignore empty mediums in list",
			input:   "general_purpose:ram||lssd",
			want:    map[string][]string{"general_purpose": {"ram", "lssd"}},
			wantErr: false,
		},
		{
			name:    "TestParseFileCacheMediumPriority - Should return error on missing colon",
			input:   "general_purposeram",
			wantErr: true,
		},
		{
			name:    "TestParseFileCacheMediumPriority - Should return error on empty key",
			input:   ":ram",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseFileCacheMediumPriority(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseFileCacheMediumPriority() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseFileCacheMediumPriority() got = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildPVDetails(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        *pvDetails
		wantErr     bool
	}{
		{
			name: "TestBuildPVDetails - Should parse valid annotations",
			annotations: map[string]string{
				putil.AnnotationNumObjects:   "12345",
				putil.AnnotationTotalSize:    "67890",
				putil.AnnotationLocationType: "zone",
				putil.AnnotationHNSEnabled:   "true",
			},
			want:    &pvDetails{name: "test-pv", numObjects: 12345, totalSizeBytes: 67890, locationType: "zone", hnsEnabled: true},
			wantErr: false,
		},
		{
			name:        "TestBuildPVDetails - Should return error if annotations nil",
			annotations: nil,
			wantErr:     true,
		},
		{
			name: "TestBuildPVDetails - Should return error if numObjects missing",
			annotations: map[string]string{
				putil.AnnotationTotalSize: "67890",
			},
			wantErr: true,
		},
		{
			name: "TestBuildPVDetails - Should return error if totalSize missing",
			annotations: map[string]string{
				putil.AnnotationNumObjects: "12345",
			},
			wantErr: true,
		},
		{
			name: "TestBuildPVDetails - Should return error if numObjects invalid",
			annotations: map[string]string{
				putil.AnnotationNumObjects: "abc",
				putil.AnnotationTotalSize:  "67890",
			},
			wantErr: true,
		},
		{
			name: "TestBuildPVDetails - Should return error if totalSize invalid",
			annotations: map[string]string{
				putil.AnnotationNumObjects: "12345",
				putil.AnnotationTotalSize:  "def",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pv := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pv", Annotations: tt.annotations},
			}
			got, err := buildPVDetails(pv)
			if (err != nil) != tt.wantErr {
				t.Fatalf("getPVDetailsFromAnnotations() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if diff := cmp.Diff(tt.want, got, cmp.AllowUnexported(pvDetails{})); diff != "" {
				t.Errorf("getPVDetailsFromAnnotations() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSelectFromMapIfKeysMatch(t *testing.T) {
	tests := []struct {
		name   string
		target map[string]string
		keys   map[string]struct{}
		want   map[string]string
	}{
		{
			name:   "target_empty - Should return empty map",
			target: map[string]string{},
			keys:   map[string]struct{}{"a": {}, "b": {}},
			want:   map[string]string{},
		},
		{
			name:   "keys_empty - Should return empty map",
			target: map[string]string{"a": "1", "b": "2"},
			keys:   map[string]struct{}{},
			want:   map[string]string{},
		},
		{
			name:   "both_empty - Should return empty map",
			target: map[string]string{},
			keys:   map[string]struct{}{},
			want:   map[string]string{},
		},
		{
			name:   "no_match - Should return empty map",
			target: map[string]string{"a": "1", "b": "2"},
			keys:   map[string]struct{}{"c": {}, "d": {}},
			want:   map[string]string{},
		},
		{
			name:   "some_match_exact - Should return matching entries",
			target: map[string]string{"a": "1", "b": "2", "c": "3"},
			keys:   map[string]struct{}{"a": {}, "c": {}},
			want:   map[string]string{"a": "1", "c": "3"},
		},
		{
			name:   "some_match_case_insensitive - Should return matching entries ignoring case",
			target: map[string]string{"Apple": "red", "banana": "yellow", "Cherry": "dark red"},
			keys:   map[string]struct{}{"apple": {}, "CHERRY": {}, "Durian": {}},
			want:   map[string]string{"Apple": "red", "Cherry": "dark red"},
		},
		{
			name:   "all_match_case_insensitive - Should return all target entries",
			target: map[string]string{"a": "1", "B": "2"},
			keys:   map[string]struct{}{"A": {}, "b": {}},
			want:   map[string]string{"a": "1", "B": "2"},
		},
		{
			name:   "keys_subset_of_target - Should return only entries in keys",
			target: map[string]string{"a": "1", "b": "2", "c": "3"},
			keys:   map[string]struct{}{"b": {}},
			want:   map[string]string{"b": "2"},
		},
		{
			name:   "target_subset_of_keys - Should return all target entries",
			target: map[string]string{"a": "1"},
			keys:   map[string]struct{}{"a": {}, "b": {}},
			want:   map[string]string{"a": "1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := selectFromMapIfKeysMatch(tc.target, tc.keys)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("SelectFromMapIfKeysMatch(%v, %v) returned diff (-want +got):\n%s", tc.target, tc.keys, diff)
			}
		})
	}
}

func TestIsGpuNodeByResource(t *testing.T) {
	tests := []struct {
		name string
		node *corev1.Node
		want bool
	}{
		{
			name: "TestIsGpuNodeByResource - Should return true for GPU node",
			node: &corev1.Node{Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{nvidiaGpuResourceName: resource.MustParse("1")}}},
			want: true,
		},
		{
			name: "TestIsGpuNodeByResource - Should return false for non-GPU node",
			node: &corev1.Node{Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}},
			want: false,
		},
		{
			name: "TestIsGpuNodeByResource - Should return false for zero GPUs",
			node: &corev1.Node{Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{nvidiaGpuResourceName: resource.MustParse("0")}}},
			want: false,
		},
		{
			name: "TestIsGpuNodeByResource - Should return false for nil node",
			node: nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isGpuNodeByResource(tt.node); got != tt.want {
				t.Errorf("isGpuNodeByResource() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsTpuNodeByResource(t *testing.T) {
	tests := []struct {
		name string
		node *corev1.Node
		want bool
	}{
		{
			name: "TestIsTpuNodeByResource - Should return true for TPU node",
			node: &corev1.Node{Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{googleTpuResourceName: resource.MustParse("1")}}},
			want: true,
		},
		{
			name: "TestIsTpuNodeByResource - Should return false for non-TPU node",
			node: &corev1.Node{Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}},
			want: false,
		},
		{
			name: "TestIsTpuNodeByResource - Should return false for zero TPUs",
			node: &corev1.Node{Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{googleTpuResourceName: resource.MustParse("0")}}},
			want: false,
		},
		{
			name: "TestIsTpuNodeByResource - Should return false for nil node",
			node: nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isTpuNodeByResource(tt.node); got != tt.want {
				t.Errorf("isTpuNodeByResource() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFindContainer(t *testing.T) {
	limits := corev1.ResourceList{
		corev1.ResourceMemory:           resource.MustParse("1Gi"),
		corev1.ResourceEphemeralStorage: resource.MustParse("10Gi"),
	}
	sidecarContainer := corev1.Container{Name: webhook.GcsFuseSidecarName, Resources: corev1.ResourceRequirements{Limits: limits}}
	mounterContainer := corev1.Container{Name: util.MounterPodNamePrefix, Resources: corev1.ResourceRequirements{Limits: limits}}
	tests := []struct {
		name            string
		pod             *corev1.Pod
		want            *corev1.Container
		isInitContainer bool
		containerName   string
	}{
		{
			name: "TestFindContainer - Should find sidecar in InitContainers",
			pod: &corev1.Pod{Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{sidecarContainer},
			}},
			isInitContainer: true,
			containerName:   webhook.GcsFuseSidecarName,
			want:            &sidecarContainer,
		},
		{
			name: "TestFindContainer - Should find sidecar in Containers",
			pod: &corev1.Pod{Spec: corev1.PodSpec{
				Containers: []corev1.Container{sidecarContainer},
			}},
			isInitContainer: false,
			containerName:   webhook.GcsFuseSidecarName,
			want:            &sidecarContainer,
		},
		{
			name: "TestFindContainer - Should find mounter in Containers",
			pod: &corev1.Pod{Spec: corev1.PodSpec{
				Containers: []corev1.Container{mounterContainer},
			}},
			isInitContainer: false,
			containerName:   util.MounterPodNamePrefix,
			want:            &mounterContainer,
		},
		{
			name:          "TestFindContainer - Should return nil for nil pod",
			pod:           nil,
			containerName: webhook.GcsFuseSidecarName,
			want:          nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := findContainer(tt.isInitContainer, tt.pod, tt.containerName); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("findContainer() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseResource(t *testing.T) {
	tests := []struct {
		name         string
		resourceName corev1.ResourceName
		resourceList corev1.ResourceList
		want         int64
		wantErr      bool
	}{
		{
			name:         "TestParseResource - Should parse memory",
			resourceName: corev1.ResourceMemory,
			resourceList: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			want:         1024 * 1024 * 1024,
			wantErr:      false,
		},
		{
			name:         "TestParseResource - Should parse ephemeral storage",
			resourceName: corev1.ResourceEphemeralStorage,
			resourceList: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("10G")},
			want:         10 * 1000 * 1000 * 1000,
			wantErr:      false,
		},
		{
			name:         "TestParseResource - Should return 0 if resource not found",
			resourceName: corev1.ResourceCPU,
			resourceList: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			want:         0,
			wantErr:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseResource(tt.resourceName, tt.resourceList)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseResource() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("parseResource() got = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasLocalSSDEphemeralStorageAnnotation(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        bool
	}{
		{
			name:        "TestHasLocalSSDEphemeralStorageAnnotation - Should return false for nil annotations",
			annotations: nil,
			want:        false,
		},
		{
			name:        "TestHasLocalSSDEphemeralStorageAnnotation - Should return false for empty annotations",
			annotations: map[string]string{},
			want:        false,
		},
		{
			name: "TestHasLocalSSDEphemeralStorageAnnotation - Should return false when key not present",
			annotations: map[string]string{
				"some-other-key": "value",
			},
			want: false,
		},
		{
			name: "TestHasLocalSSDEphemeralStorageAnnotation - Should return true when label is present and true",
			annotations: map[string]string{
				gkeAppliedNodeLabelsAnnotationKey: "foo=bar," + ephemeralStorageLocalSSDLabelKey + "=" + util.TrueStr + ",baz=qux",
			},
			want: true,
		},
		{
			name: "TestHasLocalSSDEphemeralStorageAnnotation - Should return false when label is present but not true",
			annotations: map[string]string{
				gkeAppliedNodeLabelsAnnotationKey: ephemeralStorageLocalSSDLabelKey + "=false",
			},
			want: false,
		},
		{
			name: "TestHasLocalSSDEphemeralStorageAnnotation - Should handle spaces around label",
			annotations: map[string]string{
				gkeAppliedNodeLabelsAnnotationKey: "  " + ephemeralStorageLocalSSDLabelKey + "  =  " + util.TrueStr + "  ",
			},
			want: true,
		},
		{
			name: "TestHasLocalSSDEphemeralStorageAnnotation - Should handle malformed pairs gracefully",
			annotations: map[string]string{
				gkeAppliedNodeLabelsAnnotationKey: "foo=bar,malformed," + ephemeralStorageLocalSSDLabelKey + "=" + util.TrueStr,
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasLocalSSDEphemeralStorageAnnotation(tt.annotations); got != tt.want {
				t.Errorf("hasLocalSSDEphemeralStorageAnnotation() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildCacheRequirements(t *testing.T) {
	const minMetadataStatCacheBytes = minMetadataStatCacheMBSize * mib

	tests := []struct {
		name string
		pv   *pvDetails
		want *cacheRequirements
	}{
		{
			name: "Sufficient objects - Should calculate all cache requirements",
			pv: &pvDetails{
				numObjects:     50000, // Roughly 85MB for flat
				totalSizeBytes: 10 * mib,
			},
			want: &cacheRequirements{
				metadataStatCacheBytes: 50000 * metadataStatCacheBytesPerObjectFlat,
				fileCacheBytes:         10 * mib,
			},
		},
		{
			name: "Sufficient objects - Should calculate all cache requirements for HNS bucket",
			pv: &pvDetails{
				numObjects:     50000, // Roughly 75MB for HNS
				totalSizeBytes: 10 * mib,
				hnsEnabled:     true,
			},
			want: &cacheRequirements{
				metadataStatCacheBytes: 50000 * metadataStatCacheBytesPerObjectHNS,
				fileCacheBytes:         10 * mib,
			},
		},
		{
			name: "Zonal bucket - Should disable file cache",
			pv: &pvDetails{
				numObjects:     50000,
				totalSizeBytes: 10 * mib,
				locationType:   "zone",
			},
			want: &cacheRequirements{
				metadataStatCacheBytes: 50000 * metadataStatCacheBytesPerObjectFlat,
				fileCacheBytes:         0,
			},
		},
		{
			name: "Zonal bucket case insensitive - Should disable file cache",
			pv: &pvDetails{
				numObjects:     50000,
				totalSizeBytes: 10 * mib,
				locationType:   "ZoNe",
			},
			want: &cacheRequirements{
				metadataStatCacheBytes: 50000 * metadataStatCacheBytesPerObjectFlat,
				fileCacheBytes:         0,
			},
		},
		{
			name: "Zero numObjects - Should use minimum metadata stat cache",
			pv: &pvDetails{
				numObjects:     0,
				totalSizeBytes: 5 * mib,
			},
			want: &cacheRequirements{
				metadataStatCacheBytes: minMetadataStatCacheBytes,
				fileCacheBytes:         5 * mib,
			},
		},
		{
			name: "Small numObjects - Should use minimum metadata stat cache",
			pv: &pvDetails{
				numObjects:     1,
				totalSizeBytes: 5 * mib,
			},
			want: &cacheRequirements{
				metadataStatCacheBytes: minMetadataStatCacheBytes,
				fileCacheBytes:         5 * mib,
			},
		},
		{
			name: "Zero totalSizeBytes - Should result in zero file cache",
			pv: &pvDetails{
				numObjects:     50000,
				totalSizeBytes: 0,
			},
			want: &cacheRequirements{
				metadataStatCacheBytes: 50000 * metadataStatCacheBytesPerObjectFlat,
				fileCacheBytes:         0,
			},
		},
		{
			name: "All zero PV details - Should use minimum metadata stat cache and zero file cache",
			pv: &pvDetails{
				numObjects:     0,
				totalSizeBytes: 0,
			},
			want: &cacheRequirements{
				metadataStatCacheBytes: minMetadataStatCacheBytes,
				fileCacheBytes:         0,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildCacheRequirements(tt.pv)
			if diff := cmp.Diff(tt.want, got, cmp.AllowUnexported(cacheRequirements{})); diff != "" {
				t.Errorf("buildCacheRequirements(%v) returned unexpected diff (-want +got):\n%s", tt.pv, diff)
			}
		})
	}
}

func TestCalculateFuseResourceBudget(t *testing.T) {
	tests := []struct {
		name              string
		nodeAllocatable   int64
		allocatableFactor float64
		sidecarLimit      int64
		wantBudget        int64
	}{
		{
			name:              "Sidecar limit less than allocatable - Should use sidecar limit",
			nodeAllocatable:   1000,
			allocatableFactor: 0.5,
			sidecarLimit:      400,
			wantBudget:        200, // min(1000, 400) * 0.5 = 400 * 0.5
		},
		{
			name:              "Sidecar limit greater than allocatable - Should use node allocatable",
			nodeAllocatable:   1000,
			allocatableFactor: 0.5,
			sidecarLimit:      1200,
			wantBudget:        500, // min(1000, 1200) * 0.5 = 1000 * 0.5
		},
		{
			name:              "Sidecar limit is zero - Should use node allocatable",
			nodeAllocatable:   1000,
			allocatableFactor: 0.5,
			sidecarLimit:      0,
			wantBudget:        500, // nodeAllocatable * 0.5
		},
		{
			name:              "Factor is 1.0 - Should apply factor correctly",
			nodeAllocatable:   1000,
			allocatableFactor: 1.0,
			sidecarLimit:      600,
			wantBudget:        600, // min(1000, 600) * 1.0
		},
		{
			name:              "Factor is 0.0 - Should result in zero budget",
			nodeAllocatable:   1000,
			allocatableFactor: 0.0,
			sidecarLimit:      600,
			wantBudget:        0,
		},
		{
			name:              "Node allocatable is zero - Should result in zero budget",
			nodeAllocatable:   0,
			allocatableFactor: 0.5,
			sidecarLimit:      100,
			wantBudget:        0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculateFuseResourceBudget(tt.nodeAllocatable, tt.allocatableFactor, tt.sidecarLimit)
			if got != tt.wantBudget {
				t.Errorf("calculateFuseResourceBudget(%d, %.2f, %d) = %d, want %d", tt.nodeAllocatable, tt.allocatableFactor, tt.sidecarLimit, got, tt.wantBudget)
			}
		})
	}
}

func TestCalculateResourceBudgets(t *testing.T) {
	tests := []struct {
		name          string
		config        *ProfileConfig
		wantMemory    int64
		wantEphemeral int64
	}{
		{
			name: "Standard case - Should calculate both budgets",
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           2 * 1024 * 1024 * 1024,  // 2Gi
						ephemeralStorageBytes: 20 * 1024 * 1024 * 1024, // 20Gi
					},
				},
				scDetails: &scDetails{
					fuseMemoryAllocatableFactor:           0.7,
					fuseEphemeralStorageAllocatableFactor: 0.85,
				},
				podDetails: &podDetails{
					containerLimits: &parsedResourceList{
						memoryBytes:           1 * 1024 * 1024 * 1024,  // 1Gi
						ephemeralStorageBytes: 10 * 1024 * 1024 * 1024, // 10Gi
					},
				},
			},
			// Memory: min(2Gi, 1Gi) * 0.7 = 1Gi * 0.7 = 751619276
			wantMemory: 1073741824 * 7 / 10,
			// Ephemeral: min(20Gi, 10Gi) * 0.85 = 10Gi * 0.85 = 9126805504
			wantEphemeral: 10737418240 * 85 / 100,
		},
		{
			name: "Zero sidecar limits - Should base budgets on node allocatables",
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           2 * 1024 * 1024 * 1024,
						ephemeralStorageBytes: 20 * 1024 * 1024 * 1024,
					},
				},
				scDetails: &scDetails{
					fuseMemoryAllocatableFactor:           0.5,
					fuseEphemeralStorageAllocatableFactor: 0.5,
				},
				podDetails: &podDetails{
					containerLimits: &parsedResourceList{
						memoryBytes:           0,
						ephemeralStorageBytes: 0,
					},
				},
			},
			// Memory: 2Gi * 0.5 = 1Gi = 1073741824
			wantMemory: 1073741824,
			// Ephemeral: 20Gi * 0.5 = 10Gi = 10737418240
			wantEphemeral: 10737418240,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotMemory, gotEphemeral := calculateResourceBudgets(tt.config)
			if gotMemory != tt.wantMemory || gotEphemeral != tt.wantEphemeral {
				t.Errorf("calculateResourceBudgets() = (%d, %d), want (%d, %d) - Should match expected budgets", gotMemory, gotEphemeral, tt.wantMemory, tt.wantEphemeral)
			}
		})
	}
}

func TestRecommendMetadataStatCacheSize(t *testing.T) {
	config := &ProfileConfig{
		nodeDetails: &nodeDetails{name: "test-node"},
	}
	tests := []struct {
		name                string
		required            int64
		memoryBudget        int64
		wantRecommended     int64
		wantRemainingBudget int64
	}{
		{
			name:                "Required less than budget - Should return required size",
			required:            500,
			memoryBudget:        1000,
			wantRecommended:     500,
			wantRemainingBudget: 500,
		},
		{
			name:                "Required equals budget - Should return required size",
			required:            1000,
			memoryBudget:        1000,
			wantRecommended:     1000,
			wantRemainingBudget: 0,
		},
		{
			name:                "Required greater than budget - Should cap at budget",
			required:            1500,
			memoryBudget:        1000,
			wantRecommended:     1000,
			wantRemainingBudget: 0,
		},
		{
			name:                "Required is zero - Should return zero",
			required:            0,
			memoryBudget:        1000,
			wantRecommended:     0,
			wantRemainingBudget: 1000,
		},
		{
			name:                "Budget is zero - Should return zero",
			required:            500,
			memoryBudget:        0,
			wantRecommended:     0,
			wantRemainingBudget: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRecommended, gotRemainingBudget := recommendMetadataStatCacheSize(config, tt.required, tt.memoryBudget, nil)
			if gotRecommended != tt.wantRecommended || gotRemainingBudget != tt.wantRemainingBudget {
				t.Errorf("recommendMetadataStatCacheSize(%d, %d) = (%d, %d), want (%d, %d) - Should match recommended and remaining budgets", tt.required, tt.memoryBudget, gotRecommended, gotRemainingBudget, tt.wantRecommended, tt.wantRemainingBudget)
			}
		})
	}
}

func TestRecommendFileCacheSizeAndMedium(t *testing.T) {
	// Constants for easier reading
	fileCacheReq := 10 * mib // 10 MiB required

	tests := []struct {
		name                   string
		cacheRequirements      *cacheRequirements
		config                 *ProfileConfig
		memoryBudget           int64
		ephemeralStorageBudget int64
		wantSize               int64
		wantMedium             string
		wantErr                bool
	}{
		{
			name:              "GPU node, RAM priority, Sufficient RAM - Should recommend file cache size and medium to RAM",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeGPU, hasLocalSSDEphemeralStorageAnnotation: true},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumRAM, util.MediumLSSD}}},
			},
			memoryBudget:           20 * mib,
			ephemeralStorageBudget: 20 * mib,
			wantSize:               fileCacheReq,
			wantMedium:             util.MediumRAM,
		},
		{
			name:              "GPU node, RAM priority, Insufficient RAM, Sufficient LSSD - Should recommend file cache size and medium to LSSD",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeGPU, hasLocalSSDEphemeralStorageAnnotation: true},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumRAM, util.MediumLSSD}}},
			},
			memoryBudget:           5 * mib,
			ephemeralStorageBudget: 20 * mib,
			wantSize:               fileCacheReq,
			wantMedium:             util.MediumLSSD,
		},
		{
			name:              "GPU node, RAM priority, Insufficient RAM & LSSD - Should disable file cache",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeGPU, hasLocalSSDEphemeralStorageAnnotation: true},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumRAM, util.MediumLSSD}}},
			},
			memoryBudget:           5 * mib,
			ephemeralStorageBudget: 5 * mib,
			wantSize:               0,
			wantMedium:             "",
		},
		{
			name:              "GPU node, RAM priority, Sufficient RAM, LSSD not annotated - Should recommend file cache size and medium to RAM",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeGPU, hasLocalSSDEphemeralStorageAnnotation: false},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumRAM, util.MediumLSSD}}},
			},
			memoryBudget:           20 * mib,
			ephemeralStorageBudget: 20 * mib,
			wantSize:               fileCacheReq,
			wantMedium:             util.MediumRAM,
		},
		{
			name:              "GPU node, LSSD priority, Sufficient LSSD - Should recommend file cache size and medium to LSSD",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeGPU, hasLocalSSDEphemeralStorageAnnotation: true},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumLSSD, util.MediumRAM}}},
			},
			memoryBudget:           5 * mib,
			ephemeralStorageBudget: 20 * mib,
			wantSize:               fileCacheReq,
			wantMedium:             util.MediumLSSD,
		},
		{
			name:              "GPU node, LSSD priority, LSSD not annotated, Sufficient RAM - Should recommend file cache size and medium to RAM",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeGPU, hasLocalSSDEphemeralStorageAnnotation: false},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumLSSD, util.MediumRAM}}},
			},
			memoryBudget:           20 * mib,
			ephemeralStorageBudget: 20 * mib,
			wantSize:               fileCacheReq,
			wantMedium:             util.MediumRAM,
		},
		{
			name:              "TPU node, RAM priority, Sufficient RAM - Should recommend file cache size and medium to RAM",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeTPU},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeTPU: {util.MediumRAM}}},
			},
			memoryBudget:           20 * mib,
			ephemeralStorageBudget: 20 * mib,
			wantSize:               fileCacheReq,
			wantMedium:             util.MediumRAM,
		},
		{
			name:              "TPU node, RAM priority, Insufficient RAM - Should recommend file cache size and medium to RAM",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeTPU},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeTPU: {util.MediumRAM}}},
			},
			memoryBudget:           5 * mib,
			ephemeralStorageBudget: 20 * mib,
			wantSize:               0,
			wantMedium:             "",
		},
		{
			name:              "TPU node, LSSD in priority - Should fallback to RAM",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeTPU},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeTPU: {util.MediumRAM, util.MediumLSSD}}},
			},
			memoryBudget:           20 * mib,
			ephemeralStorageBudget: 20 * mib,
			wantSize:               fileCacheReq,
			wantMedium:             util.MediumRAM,
		},
		{
			name:              "File cache not required (0 bytes) - Should not recommend file cache",
			cacheRequirements: &cacheRequirements{fileCacheBytes: 0},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeGPU, hasLocalSSDEphemeralStorageAnnotation: true},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumRAM, util.MediumLSSD}}},
			},
			memoryBudget:           20 * mib,
			ephemeralStorageBudget: 20 * mib,
			wantSize:               0,
			wantMedium:             "",
		},
		{
			name:              "Unknown Node Type - Should error",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: "unknown"},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumRAM}}},
			},
			wantErr: true,
		},
		{
			name:              "Profiles V2 Unknown Node Type - Should disable file cache without error",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				useProfilesV2: true,
				nodeDetails:   &nodeDetails{nodeType: "unknown"},
				scDetails:     &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumLSSD}}},
			},
			wantSize:   0,
			wantMedium: "",
		},
		{
			name:              "Unknown Medium in Priority - Should error",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeGPU},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumRAM, "invalid-medium"}}},
			},
			wantErr: true,
		},
		{
			name:              "Missing ephemeral mount with RAM mount present - Should fall back to RAM",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeGPU, hasLocalSSDEphemeralStorageAnnotation: true},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumLSSD, util.MediumRAM}}},
				podDetails:  &podDetails{hasRAMFileCacheMount: true},
			},
			memoryBudget:           20 * mib,
			ephemeralStorageBudget: 20 * mib,
			wantSize:               fileCacheReq,
			wantMedium:             util.MediumRAM,
		},
		{
			name:              "V1 TPU LSSD fallback without RAM mount - Should disable file cache",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeTPU},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeTPU: {util.MediumLSSD}}},
				podDetails:  &podDetails{hasEphemeralFileCacheMount: true},
			},
			memoryBudget:           20 * mib,
			ephemeralStorageBudget: 20 * mib,
		},
		{
			name:              "Missing both file cache mounts - Should disable file cache",
			cacheRequirements: &cacheRequirements{fileCacheBytes: fileCacheReq},
			config: &ProfileConfig{
				nodeDetails: &nodeDetails{nodeType: nodeTypeGPU, hasLocalSSDEphemeralStorageAnnotation: true},
				scDetails:   &scDetails{fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumRAM, util.MediumLSSD}}},
				podDetails:  &podDetails{},
			},
			memoryBudget:           20 * mib,
			ephemeralStorageBudget: 20 * mib,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.config != nil && tt.config.podDetails == nil {
				tt.config.podDetails = &podDetails{hasEphemeralFileCacheMount: true, hasRAMFileCacheMount: true}
			}
			gotSize, gotMedium, err := recommendFileCacheSizeAndMedium(tt.cacheRequirements.fileCacheBytes, nil, tt.config, tt.memoryBudget, tt.ephemeralStorageBudget)
			if (err != nil) != tt.wantErr {
				t.Fatalf("recommendFileCacheSizeAndMedium() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if gotSize != tt.wantSize || gotMedium != tt.wantMedium {
				t.Errorf("recommendFileCacheSizeAndMedium() = (%d, %q), want (%d, %q)", gotSize, gotMedium, tt.wantSize, tt.wantMedium)
			}
		})
	}
}

func TestRecommendCacheConfigs(t *testing.T) {
	// Constants for easier reading
	objPerStat := metadataStatCacheBytesPerObjectFlat
	reqStat := 50000 * objPerStat // ~81 MiB
	reqFile := 100 * mib          // 100 MiB
	minStatCache := int64(minMetadataStatCacheMBSize * mib)

	// Example config components
	defaultPV := &pvDetails{numObjects: 50000, totalSizeBytes: reqFile}
	smallPV := &pvDetails{numObjects: 1, totalSizeBytes: reqFile}
	defaultSC := &scDetails{fuseMemoryAllocatableFactor: 1.0, fuseEphemeralStorageAllocatableFactor: 1.0}
	defaultPod := &podDetails{containerLimits: &parsedResourceList{memoryBytes: 0, ephemeralStorageBytes: 0}, name: "test-pod", hasEphemeralFileCacheMount: true, hasRAMFileCacheMount: true}
	defaultNode := &nodeDetails{nodeType: "general_purpose", name: "test-node"}
	newV2Config := func(locType string, edit func(*ProfileConfig)) *ProfileConfig {
		c := &ProfileConfig{
			useProfilesV2: true, pvDetails: &pvDetails{name: "test-pv", locationType: locType},
			scDetails: &scDetails{fuseMemoryAllocatableFactor: 1.0, fuseEphemeralStorageAllocatableFactor: 1.0, fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumLSSD}}},
			nodeDetails: &nodeDetails{
				nodeType: nodeTypeGPU, nodeAllocatables: &parsedResourceList{memoryBytes: 100 * mib, ephemeralStorageBytes: 200 * mib},
				hasLocalSSDEphemeralStorageAnnotation: true, name: "test-gpu-lssd-node",
			},
			podDetails: &podDetails{containerLimits: &parsedResourceList{}, name: "test-pod", hasEphemeralFileCacheMount: true, hasRAMFileCacheMount: true},
		}
		if edit != nil {
			edit(c)
		}
		return c
	}

	tests := []struct {
		name         string
		config       *ProfileConfig
		mountOptions []string
		want         *recommendation
		wantNeedsLoc bool
		wantErr      bool
	}{
		{
			name: "Sufficient budget for all caches (GPU, RAM) - Should recommend RAM",
			config: &ProfileConfig{
				pvDetails: defaultPV,
				scDetails: &scDetails{
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + reqFile,
						ephemeralStorageBytes: reqFile,
					},
					name: "test-gpu-node",
				},
				podDetails: defaultPod,
			},
			want: &recommendation{
				metadataStatCacheBytes: reqStat,
				fileCacheBytes:         reqFile,
				fileCacheMedium:        util.MediumRAM,
			},
		},
		{
			name: "Small PV - Should use minimum stat cache",
			config: &ProfileConfig{
				pvDetails: smallPV,
				scDetails: &scDetails{
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           minStatCache + reqFile,
						ephemeralStorageBytes: reqFile,
					},
					name: "test-gpu-node",
				},
				podDetails: defaultPod,
			},
			want: &recommendation{
				metadataStatCacheBytes: minStatCache,
				fileCacheBytes:         reqFile,
				fileCacheMedium:        util.MediumRAM,
			},
		},
		{
			name: "Sufficient budget (GPU, LSSD) - Should recommend LSSD",
			config: &ProfileConfig{
				pvDetails: defaultPV,
				scDetails: &scDetails{
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumLSSD}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat,
						ephemeralStorageBytes: reqFile,
					},
					hasLocalSSDEphemeralStorageAnnotation: true,
					name:                                  "test-gpu-lssd-node",
				},
				podDetails: defaultPod,
			},
			want: &recommendation{
				metadataStatCacheBytes: reqStat,
				fileCacheBytes:         reqFile,
				fileCacheMedium:        util.MediumLSSD,
			},
		},
		{
			name: "Limited memory caps stat cache (GPU, RAM) - Should cap stat cache",
			config: &ProfileConfig{
				pvDetails: defaultPV,
				scDetails: &scDetails{
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           1 * mib, // Less than reqStat
						ephemeralStorageBytes: reqFile,
					},
					name: "test-gpu-node",
				},
				podDetails: defaultPod,
			},
			want: &recommendation{
				metadataStatCacheBytes: 1 * mib,
				fileCacheBytes:         0, // Not enough RAM for file cache after metadata
			},
		},
		{
			name: "Insufficient Ephemeral Storage for LSSD (GPU, LSSD priority) - Should disable file cache",
			config: &ProfileConfig{
				pvDetails: defaultPV,
				scDetails: &scDetails{
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumLSSD}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + reqFile,
						ephemeralStorageBytes: reqFile / 2, // Insufficient for file cache
					},
					hasLocalSSDEphemeralStorageAnnotation: true,
					name:                                  "test-gpu-lssd-node",
				},
				podDetails: defaultPod,
			},
			want: &recommendation{
				metadataStatCacheBytes: reqStat,
				fileCacheBytes:         0, // LSSD failed, RAM not in priority
			},
		},
		{
			name: "File cache bytes 0 - Should recommend zero file cache",
			config: &ProfileConfig{
				pvDetails: &pvDetails{numObjects: 50000, totalSizeBytes: 0},
				scDetails: &scDetails{
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + reqFile,
						ephemeralStorageBytes: reqFile,
					},
					name: "test-gpu-node",
				},
				podDetails: defaultPod,
			},
			want: &recommendation{
				metadataStatCacheBytes: reqStat,
				fileCacheBytes:         0,
				fileCacheMedium:        "",
			},
		},
		{
			name: "TPU node with LSSD in priority - Should fallback to RAM",
			config: &ProfileConfig{
				pvDetails: defaultPV,
				scDetails: &scDetails{
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeTPU: {util.MediumRAM, util.MediumLSSD}}, // Invalid for TPU
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeTPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + reqFile,
						ephemeralStorageBytes: reqFile,
					},
					name: "test-tpu-node",
				},
				podDetails: defaultPod,
			},
			want: &recommendation{
				metadataStatCacheBytes: reqStat,
				fileCacheBytes:         reqFile,
				fileCacheMedium:        util.MediumRAM,
			},
		},
		{
			name: "Unknown Node Type in SC Priority - Should error",
			config: &ProfileConfig{
				pvDetails: defaultPV,
				scDetails: &scDetails{
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{"unknown-type": {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU, // Does not match SC priority key
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + reqFile,
						ephemeralStorageBytes: reqFile,
					},
					name: "test-gpu-node",
				},
				podDetails: defaultPod,
			},
			wantErr: true,
		},
		{
			name:    "Nil pvDetails - Should return error",
			config:  &ProfileConfig{pvDetails: nil, scDetails: defaultSC, nodeDetails: defaultNode, podDetails: defaultPod},
			wantErr: true,
		},
		{
			name:    "Nil scDetails - Should return error",
			config:  &ProfileConfig{pvDetails: defaultPV, scDetails: nil, nodeDetails: defaultNode, podDetails: defaultPod},
			wantErr: true,
		},
		{
			name:    "Nil nodeDetails - Should return error",
			config:  &ProfileConfig{pvDetails: defaultPV, scDetails: defaultSC, nodeDetails: nil, podDetails: defaultPod},
			wantErr: true,
		},
		{
			name:    "Nil podDetails - Should return error",
			config:  &ProfileConfig{pvDetails: defaultPV, scDetails: defaultSC, nodeDetails: defaultNode, podDetails: nil},
			wantErr: true,
		},
		{name: "profiles V2 GPU with local SSD and regional bucket - should recommend lssd file cache", config: newV2Config("region", nil), wantNeedsLoc: true, want: &recommendation{metadataStatCacheBytes: 100 * mib, fileCacheBytes: 200 * mib, fileCacheMedium: util.MediumLSSD}},
		{name: "profiles V2 CPU node - should disable file cache", config: newV2Config("", func(c *ProfileConfig) { c.nodeDetails.nodeType = nodeTypeGeneralPurpose }), want: &recommendation{metadataStatCacheBytes: 100 * mib}},
		{name: "profiles V2 GPU without local SSD - should disable file cache", config: newV2Config("region", func(c *ProfileConfig) { c.nodeDetails.hasLocalSSDEphemeralStorageAnnotation = false }), want: &recommendation{metadataStatCacheBytes: 100 * mib}},
		{name: "profiles V2 GPU without ephemeral file cache mount - should disable file cache", config: newV2Config("region", func(c *ProfileConfig) { c.podDetails.hasEphemeralFileCacheMount = false }), want: &recommendation{metadataStatCacheBytes: 100 * mib}},
		{name: "profiles V2 GPU with local SSD and zonal bucket - should disable file cache", config: newV2Config("zone", nil), wantNeedsLoc: true, want: &recommendation{metadataStatCacheBytes: 100 * mib}},
		{name: "profiles V2 GPU with local SSD and unknown location type - should disable file cache", config: newV2Config("", nil), wantNeedsLoc: true, want: &recommendation{metadataStatCacheBytes: 100 * mib}},
		{name: "profiles V2 priority with only ram - should disable file cache", config: newV2Config("", func(c *ProfileConfig) {
			c.scDetails.fileCacheMediumPriority[nodeTypeGPU] = []string{util.MediumRAM}
			c.nodeDetails.nodeAllocatables.memoryBytes = 200 * mib
		}), want: &recommendation{metadataStatCacheBytes: 200 * mib}},
		{name: "profiles V2 GPU with file cache size override - should skip location lookup and honor override", config: newV2Config("zone", nil), mountOptions: []string{"file-cache:max-size-mb:100"}, want: &recommendation{metadataStatCacheBytes: 100 * mib, fileCacheBytes: 100 * mib}},
		{name: "profiles V2 GPU with custom cache volume - should skip location lookup and honor custom volume", config: newV2Config("zone", func(c *ProfileConfig) {
			c.podDetails.labels = map[string]string{webhook.GcsfuseCacheCreatedByUserLabel: util.TrueStr}
		}), want: &recommendation{metadataStatCacheBytes: 100 * mib, fileCacheBytes: -1}},
		{name: "profiles V2 GPU with zero ephemeral storage factor - should skip location lookup and disable file cache", config: newV2Config("region", func(c *ProfileConfig) {
			c.scDetails.fuseEphemeralStorageAllocatableFactor = 0
		}), want: &recommendation{metadataStatCacheBytes: 100 * mib}},
		{name: "profiles V2 TPU with lssd priority - should skip location lookup and disable file cache", config: newV2Config("region", func(c *ProfileConfig) {
			c.nodeDetails.nodeType = nodeTypeTPU
			c.scDetails.fileCacheMediumPriority[nodeTypeTPU] = []string{util.MediumLSSD}
		}), want: &recommendation{metadataStatCacheBytes: 100 * mib}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.config.NeedsBucketLocationType(tt.mountOptions); got != tt.wantNeedsLoc {
				t.Errorf("NeedsBucketLocationType() = %v, want %v", got, tt.wantNeedsLoc)
			}
			got, err := recommendCacheConfigs(tt.mountOptions, tt.config)
			if (err != nil) != tt.wantErr {
				t.Fatalf("recommendCacheConfigs() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if diff := cmp.Diff(tt.want, got, cmp.AllowUnexported(recommendation{})); diff != "" {
				t.Errorf("recommendCacheConfigs() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestMergeRecommendedMountOptionsOnMissingKeys(t *testing.T) {
	// Constants for easier reading
	objPerStat := metadataStatCacheBytesPerObjectFlat
	reqStat := 50000 * objPerStat // ~81 MiB -> 82 MiB
	fileCacheSize := 100 * mib    // 100 MiB
	minStatCacheMB := int64(minMetadataStatCacheMBSize)

	// Base config components
	basePV := &pvDetails{numObjects: 50000, totalSizeBytes: fileCacheSize}
	smallPV := &pvDetails{numObjects: 1, totalSizeBytes: fileCacheSize}
	baseSC := &scDetails{
		mountOptions:                          []string{"implicit-dirs"},
		fuseMemoryAllocatableFactor:           1.0,
		fuseEphemeralStorageAllocatableFactor: 1.0,
		fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM, util.MediumLSSD}},
	}
	basePod := &podDetails{containerLimits: &parsedResourceList{memoryBytes: 0, ephemeralStorageBytes: 0}, name: "test-pod", hasEphemeralFileCacheMount: true, hasRAMFileCacheMount: true}
	podWithCustomCache := &podDetails{containerLimits: &parsedResourceList{memoryBytes: 0, ephemeralStorageBytes: 0}, labels: map[string]string{"gke-gcsfuse/cache-created-by-user": "true"}, name: "test-pod"}
	baseNode := &nodeDetails{nodeType: "general_purpose", name: "test-node"}

	tests := []struct {
		name             string
		config           *ProfileConfig
		wantOptions      []string
		wantErr          bool
		userMountOptions []string
	}{
		{
			name: "Sufficient memory for all caches (GPU, RAM) - Should recommend all caches to RAM",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: baseSC,
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: basePod,
			},
			wantOptions: []string{
				"implicit-dirs",
				"metadata-cache:stat-cache-max-size-mb:82",
				"file-cache:max-size-mb:100",
				"file-cache-medium=ram",
			},
		},
		{
			name: "Small PV - Should use minimum stat cache",
			config: &ProfileConfig{
				pvDetails: smallPV,
				scDetails: baseSC,
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           mib*minStatCacheMB + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: basePod,
			},
			wantOptions: []string{
				"implicit-dirs",
				"metadata-cache:stat-cache-max-size-mb:34",
				"file-cache:max-size-mb:100",
				"file-cache-medium=ram",
			},
		},
		{
			name: "Sufficient memory for LSSD only (GPU, LSSD) - Should recommend file cache to LSSD",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: baseSC,
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat, // Not enough RAM for file cache
						ephemeralStorageBytes: fileCacheSize,
					},
					hasLocalSSDEphemeralStorageAnnotation: true,
					name:                                  "test-gpu-lssd-node",
				},
				podDetails: basePod,
			},
			wantOptions: []string{
				"implicit-dirs",
				"metadata-cache:stat-cache-max-size-mb:82",
				"file-cache:max-size-mb:100",
				"file-cache-medium=lssd",
			},
		},
		{
			name: "Insufficient budget - Should not recommend file cache",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: baseSC,
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat,
						ephemeralStorageBytes: fileCacheSize / 2, // Insufficient LSSD
					},
					hasLocalSSDEphemeralStorageAnnotation: true,
					name:                                  "test-gpu-node",
				},
				podDetails: basePod,
			},
			wantOptions: []string{
				"file-cache:max-size-mb:0",
				"implicit-dirs",
				"metadata-cache:stat-cache-max-size-mb:82",
			},
		},
		{
			name: "Zero file cache required - Should not recommend file cache",
			config: &ProfileConfig{
				pvDetails: &pvDetails{numObjects: 50000, totalSizeBytes: 0},
				scDetails: baseSC,
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: basePod,
			},
			wantOptions: []string{
				"implicit-dirs",
				"file-cache:max-size-mb:0",
				"metadata-cache:stat-cache-max-size-mb:82",
			},
		},
		{
			name: "Zero stat cache required - Should use minimum stat cache",
			config: &ProfileConfig{
				pvDetails: &pvDetails{numObjects: 0, totalSizeBytes: 0},
				scDetails: baseSC,
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           mib * minStatCacheMB,
						ephemeralStorageBytes: 0,
					},
					name: "test-gpu-node",
				},
				podDetails: basePod,
			},
			wantOptions: []string{
				"implicit-dirs",
				"file-cache:max-size-mb:0",
				"metadata-cache:stat-cache-max-size-mb:34",
			},
		},
		{
			name: "Override - Stat cache fits in RAM - Should override and recommend RAM",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: &scDetails{
					mountOptions:                          []string{"metadata-cache:stat-cache-max-size-mb:1"},
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: basePod,
			},
			wantOptions: []string{
				"file-cache:max-size-mb:100",
				"metadata-cache:stat-cache-max-size-mb:1",
				"file-cache-medium=ram",
			},
		},
		{
			name: "Override - Stat cache doesn't fit in RAM - Should override and disable file cache RAM",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: &scDetails{
					mountOptions:                          []string{"metadata-cache:stat-cache-max-size-mb:1000000000"},
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: basePod,
			},
			wantOptions: []string{
				"file-cache:max-size-mb:0",
				"metadata-cache:stat-cache-max-size-mb:1000000000",
				// "file-cache-medium=ram",
			},
		},
		{
			name: "Override - Stat cache infinite, estimated size fits in RAM - Should override and recommend RAM file cache",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: &scDetails{
					mountOptions:                          []string{"metadata-cache:stat-cache-max-size-mb:-1"},
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: basePod,
			},
			wantOptions: []string{
				"file-cache:max-size-mb:100",
				"metadata-cache:stat-cache-max-size-mb:-1",
				"file-cache-medium=ram",
			},
		},
		{
			name: "Override - Stat cache disabled - Should override and recommend RAM file cache",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: &scDetails{
					mountOptions:                          []string{"metadata-cache:stat-cache-max-size-mb:0"},
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: basePod,
			},
			wantOptions: []string{
				"file-cache:max-size-mb:100",
				"metadata-cache:stat-cache-max-size-mb:0",
				"file-cache-medium=ram",
			},
		},
		{
			name: "Override - File cache max size set - Should override and disable medium recommendation",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: &scDetails{
					mountOptions:                          []string{"file-cache:max-size-mb:50"},
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: basePod,
			},
			wantOptions: []string{
				"file-cache:max-size-mb:50",
				"metadata-cache:stat-cache-max-size-mb:82",
			},
		},
		{
			name: "Override - Pre-existing cache in customer's pod spec - Should recommend infinite cache size (default)",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: &scDetails{
					mountOptions:                          []string{"implicit-dir"},
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: podWithCustomCache,
			},
			wantOptions: []string{
				"file-cache:max-size-mb:-1",
				"implicit-dir",
				"metadata-cache:stat-cache-max-size-mb:82",
			},
		},
		{
			name: "Override - Pre-existing cache in customer's pod spec and file cache size override - Should override file cache size and not recommend medium",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: &scDetails{
					mountOptions:                          []string{"implicit-dir", "file-cache:max-size-mb:1000000"},
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: podWithCustomCache,
			},
			wantOptions: []string{
				"file-cache:max-size-mb:1000000",
				"implicit-dir",
				"metadata-cache:stat-cache-max-size-mb:82",
			},
		},
		{
			name: "Override - Pre-existing cache in customer's pod spec with file cache size override - Should use override and recommends metadata cache sizes",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: &scDetails{
					mountOptions:                          []string{"implicit-dir", "file-cache:max-size-mb:42"},
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: podWithCustomCache,
			},
			wantOptions: []string{
				"file-cache:max-size-mb:42",
				"implicit-dir",
				"metadata-cache:stat-cache-max-size-mb:82",
			},
		},
		{
			name: "Override - Pre-existing cache in customer's pod spec and file cache size override - Should override file cache max size and not recommend medium",
			config: &ProfileConfig{
				pvDetails: basePV,
				scDetails: &scDetails{
					mountOptions:                          []string{"implicit-dir", "file-cache:max-size-mb:123"},
					fuseMemoryAllocatableFactor:           1.0,
					fuseEphemeralStorageAllocatableFactor: 1.0,
					fileCacheMediumPriority:               map[string][]string{nodeTypeGPU: {util.MediumRAM}},
				},
				nodeDetails: &nodeDetails{
					nodeType: nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{
						memoryBytes:           reqStat + fileCacheSize,
						ephemeralStorageBytes: fileCacheSize,
					},
					name: "test-gpu-node",
				},
				podDetails: podWithCustomCache,
			},
			wantOptions: []string{
				"implicit-dir",
				"file-cache:max-size-mb:123",
				"metadata-cache:stat-cache-max-size-mb:82",
				// No medium
			},
		},
		{
			name: "Error from recommendCacheConfigs - Should propagate error",
			config: &ProfileConfig{
				pvDetails:   nil, // Causes error in recommendCacheConfigs
				scDetails:   baseSC,
				nodeDetails: baseNode,
				podDetails:  basePod,
			},
			wantOptions: nil,
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.config.MergeRecommendedMountOptionsOnMissingKeys(tt.userMountOptions)
			if (err != nil) != tt.wantErr {
				t.Fatalf("MergeRecommendedMountOptionsOnMissingKeys() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			// Sort both slices for comparison
			sort.Strings(got)
			sort.Strings(tt.wantOptions)
			if diff := cmp.Diff(tt.wantOptions, got); diff != "" {
				t.Errorf("RecommendMountOptions() returned unexpected diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIsValidMountOption(t *testing.T) {
	tests := []struct {
		name string
		opt  string
		want bool
	}{
		{"empty - should be invalid", "", false},
		{"key_only_a - should be valid", "a", true},
		{"key_only_a-b - should be valid", "a-b", true},
		{"key_only_a:b - should be valid", "a:b", true},
		{"a=b - should be valid", "a=b", true},
		{"a-b=c - should be valid", "a-b=c", true},
		{"a=b-c - should be valid", "a=b-c", true},
		{"a:b - should be valid", "a:b", true},
		{"a:b:c - should be valid", "a:b:c", true},
		{"a-b:c - should be valid", "a-b:c", true},
		{"a:b-c - should be valid", "a:b-c", true},
		{"a=b:c - should be valid", "a=b:c", true},

		{"a=b=c - should be invalid due to multiple equals", "a=b=c", false},
		{"a=b=c=d - should be invalid due to multiple equals", "a=b=c=d", false},

		{"=a - should be invalid because it starts with an equals", "=a", false},
		{"a= - should be invalid because it ends with an equals", "a=", false},

		{":a - should be invalid because it starts with colon", ":a", false},
		{"a: - should be invalid because it ends with colon", "a:", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isValidMountOption(tc.opt)
			if got != tc.want {
				t.Errorf("isValidMountOption(%q) = %v, want %v", tc.opt, got, tc.want)
			}
		})
	}
}

func TestGetMountOptionKey(t *testing.T) {
	tests := []struct {
		name string
		opt  string
		want string
	}{
		{"key_only_a - should extract entire string", "a", "a"},
		{"key_only_a-b - should extract entire string", "a-b", "a-b"},
		{"colon_a:b - should extract before last colon", "a:b", "a"},
		{"colon_a:b:c - should extract before last colon", "a:b:c", "a:b"},
		{"colon_a-b:c - should extract before last colon", "a-b:c", "a-b"},
		{"equals_a=b - should extract before first equals", "a=b", "a"},
		{"equals_a-b=c - should extract before first equals", "a-b=c", "a-b"},
		{"equals_a=b:c - should extract before first equals", "a=b:c", "a"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := getMountOptionKey(tc.opt)
			if got != tc.want {
				t.Errorf("getMountOptionKey(%q) = %q, want %q", tc.opt, got, tc.want)
			}
		})
	}
}

func TestMergeMountOptionsOnMissingKeys(t *testing.T) {
	tests := []struct {
		name       string
		userOpts   []string
		systemOpts []string
		wantOpts   []string
		wantErr    bool
	}{
		{
			name:       "empty src - should return userOpts",
			userOpts:   []string{"a=b"},
			systemOpts: []string{},
			wantOpts:   []string{"a=b"},
		},
		{
			name:       "empty dst - should return systemOpts",
			userOpts:   []string{},
			systemOpts: []string{"a=b"},
			wantOpts:   []string{"a=b"},
		},
		{
			name:       "new key added - should append srcOpt",
			userOpts:   []string{"key1=val1"},
			systemOpts: []string{"key2=val2"},
			wantOpts:   []string{"key1=val1", "key2=val2"},
		},
		{
			name:       "existing key not added - should skip srcOpt",
			userOpts:   []string{"mykey=val1"},
			systemOpts: []string{"mykey=val2"},
			wantOpts:   []string{"mykey=val1"},
		},
		{
			name:       "case insensitive key - should treat keys as case insensitive",
			userOpts:   []string{"MyKey=val1"},
			systemOpts: []string{"mykey=val2"},
			wantOpts:   []string{"MyKey=val1"},
		},
		{
			name:       "colon key in dst, different key in src - should add srcOpt",
			userOpts:   []string{"a:b:c"},
			systemOpts: []string{"b=d"},
			wantOpts:   []string{"a:b:c", "b=d"},
		},
		{
			name:       "invalid src opts - should return InvalidArgument error",
			userOpts:   []string{"valid=a"},
			systemOpts: []string{"invalid=b=c"}, // Invalid
			wantOpts:   nil,
			wantErr:    true,
		},
		{
			name:       "another invalid src opts - should return InvalidArgument error",
			userOpts:   []string{"valid=a"},
			systemOpts: []string{"valid2=b", ":bad"}, // Invalid ":bad"
			wantOpts:   nil,
			wantErr:    true,
		},
		{
			name:       "invalid dst opts - should return InvalidArgument error",
			userOpts:   []string{"valid=a", "bad=opt=x"}, // Invalid "bad:opt=x"
			systemOpts: []string{"valid2=b"},
			wantOpts:   nil,
			wantErr:    true,
		},
		{
			name:       "complex merge with only valid - should merge correctly",
			userOpts:   []string{"a=1", "b:c"},
			systemOpts: []string{"a=2", "b:d", "g=h"},
			// Valid userOpts keys (lower): {"a": true, "b": true}
			// "a=2": Key "a" exists. Skip.
			// "b:d": Key "b" exists. Skip.
			// "g=h": Key "g" is new. Add "g=h".
			wantOpts: []string{"a=1", "b:c", "g=h"},
		},
		{
			name:       "complex merge with invalid in dst - should error",
			userOpts:   []string{"a=1", "b:c", "d=e=f"}, // "d=e=f" is invalid
			systemOpts: []string{"g=h"},
			wantOpts:   nil,
			wantErr:    true,
		},
		{
			name:       "complex merge with invalid in src - should error",
			userOpts:   []string{"a=1", "b:c"},
			systemOpts: []string{"a=2", "b:d", "g=h", "b=c=x"}, // "b=c=x" is invalid
			wantOpts:   nil,
			wantErr:    true,
		},
		{
			name:       "key overlap equals vs colon - should not add srcOpt",
			userOpts:   []string{"a=b"}, // Key: "a", Normalized: "a"
			systemOpts: []string{"a:c"}, // Key: "a", Normalized: "a"
			wantOpts:   []string{"a=b"},
		},
		{
			name:       "colon key contains colon, no overlap with hyphen key - should add srcOpt",
			userOpts:   []string{"key:key-sub:val1"},
			systemOpts: []string{"key-sub=val2"},
			wantOpts:   []string{"key:key-sub:val1", "key-sub=val2"},
		},
		// Special case: File cache max size mb
		{
			name:       "file cache max size mb CLI format in userOpts should override config-file format in systemOpts",
			userOpts:   []string{"file-cache-max-size-mb=42"},
			systemOpts: []string{"file-cache:max-size-mb:31"},
			wantOpts:   []string{"file-cache-max-size-mb=42"},
		},
		{
			name:       "file cache max size mb config-file format in userOpts should override CLI format in systemOpts",
			userOpts:   []string{"file-cache:max-size-mb:42"},
			systemOpts: []string{"file-cache-max-size-mb=31"},
			wantOpts:   []string{"file-cache:max-size-mb:42"},
		},
		{
			name:       "file cache max size mb CLI format in userOpts should override CLI format in systemOpts",
			userOpts:   []string{"file-cache-max-size-mb=42"},
			systemOpts: []string{"file-cache-max-size-mb=31"},
			wantOpts:   []string{"file-cache-max-size-mb=42"},
		},
		{
			name:       "file cache max size mb config-file format in userOpts should override config-file format in systemOpts",
			userOpts:   []string{"file-cache:max-size-mb:42"},
			systemOpts: []string{"file-cache:max-size-mb:31"},
			wantOpts:   []string{"file-cache:max-size-mb:42"},
		},
		// Special case: Metadata stat cache max size mb
		{
			name:       "metadata stat cache max size mb CLI format in userOpts should override config-file format in systemOpts",
			userOpts:   []string{"stat-cache-max-size-mb=42"},
			systemOpts: []string{"metadata-cache:stat-cache-max-size-mb:31"},
			wantOpts:   []string{"stat-cache-max-size-mb=42"},
		},
		{
			name:       "metadata stat cache max size mb config-file format in userOpts should override CLI format in systemOpts",
			userOpts:   []string{"metadata-cache:stat-cache-max-size-mb:42"},
			systemOpts: []string{"stat-cache-max-size-mb=31"},
			wantOpts:   []string{"metadata-cache:stat-cache-max-size-mb:42"},
		},
		{
			name:       "metadata stat cache max size mb CLI format in userOpts should override CLI format in systemOpts",
			userOpts:   []string{"stat-cache-max-size-mb=42"},
			systemOpts: []string{"stat-cache-max-size-mb=31"},
			wantOpts:   []string{"stat-cache-max-size-mb=42"},
		},
		{
			name:       "metadata stat cache max size mb config-file format in userOpts should override config-file format in systemOpts",
			userOpts:   []string{"metadata-cache:stat-cache-max-size-mb:42"},
			systemOpts: []string{"metadata-cache:stat-cache-max-size-mb:31"},
			wantOpts:   []string{"metadata-cache:stat-cache-max-size-mb:42"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotOpts, gotErr := mergeMountOptionsOnMissingKeys(tc.userOpts, tc.systemOpts)

			if gotErr == nil && tc.wantErr {
				t.Errorf("mergeMountOptionsIfKeyUnset(%v, %v) got error %v, want error %v", tc.userOpts, tc.systemOpts, gotErr, tc.wantErr)
			}
			if !reflect.DeepEqual(gotOpts, tc.wantOpts) {
				t.Errorf("mergeMountOptionsIfKeyUnset(%v, %v) got options \n%v, want \n%v", tc.userOpts, tc.systemOpts, gotOpts, tc.wantOpts)
			}
		})
	}
}

func TestMergeMapsOnMissingKeys(t *testing.T) {
	tests := []struct {
		name string
		src  map[string]string
		dst  map[string]string
		want map[string]string
	}{
		{
			name: "dst_nil - Should return src",
			src:  map[string]string{"a": "1"},
			dst:  nil,
			want: map[string]string{"a": "1"},
		},
		{
			name: "src_nil - Should return dst",
			src:  nil,
			dst:  map[string]string{"b": "2"},
			want: map[string]string{"b": "2"},
		},
		{
			name: "both_nil - Should return nil",
			src:  nil,
			dst:  nil,
			want: nil,
		},
		{
			name: "dst_empty - Should return src elements",
			src:  map[string]string{"a": "1", "b": "2"},
			dst:  map[string]string{},
			want: map[string]string{"a": "1", "b": "2"},
		},
		{
			name: "src_empty - Should return dst elements",
			src:  map[string]string{},
			dst:  map[string]string{"a": "1", "b": "2"},
			want: map[string]string{"a": "1", "b": "2"},
		},
		{
			name: "no_overlap - Should merge all elements",
			src:  map[string]string{"a": "1"},
			dst:  map[string]string{"b": "2"},
			want: map[string]string{"a": "1", "b": "2"},
		},
		{
			name: "overlap_exact_key - Should keep dst value",
			src:  map[string]string{"a": "1", "b": "new"},
			dst:  map[string]string{"b": "2", "c": "3"},
			want: map[string]string{"a": "1", "b": "2", "c": "3"},
		},
		{
			name: "overlap_case_insensitive - Should keep dst value based on case-insensitive key",
			src:  map[string]string{"A": "1", "B": "new"},
			dst:  map[string]string{"a": "2", "c": "3"},
			want: map[string]string{"a": "2", "B": "new", "c": "3"},
		},
		{
			name: "mixed_overlap_and_case - Should merge non-conflicting keys",
			src:  map[string]string{"Key1": "src1", "Key2": "src2", "Key3": "src3"},
			dst:  map[string]string{"key1": "dst1", "KEY2": "dst2", "Other": "dstOther"},
			want: map[string]string{"key1": "dst1", "KEY2": "dst2", "Key3": "src3", "Other": "dstOther"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dstOriginal := make(map[string]string)
			if tc.dst != nil {
				for k, v := range tc.dst {
					dstOriginal[k] = v
				}
			}

			got := mergeMapsOnMissingKeys(tc.dst, tc.src)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("mergeMapsOnMissingKeys(%v, %v) returned diff (-want +got):\n%s", tc.src, dstOriginal, diff)
			}

			// Verify dst was not modified in place
			if tc.dst != nil {
				if diff := cmp.Diff(dstOriginal, tc.dst); diff != "" {
					t.Errorf("mergeMapsOnMissingKeys(%v, %v) unexpectedly modified dst in place:\n%s", tc.src, dstOriginal, diff)
				}
			}
		})
	}
}

func TestSetBucketLocationType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		config *ProfileConfig
		loc    string
		want   string
	}{
		{name: "nil config - should be a no-op", loc: "region"},
		{name: "nil pvDetails - should be a no-op", config: &ProfileConfig{}, loc: "region"},
		{name: "valid config - should update locationType", config: &ProfileConfig{pvDetails: &pvDetails{}}, loc: "region", want: "region"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.config.SetBucketLocationType(tc.loc)
			if tc.config != nil && tc.config.pvDetails != nil && tc.config.pvDetails.locationType != tc.want {
				t.Errorf("locationType = %q, want %q", tc.config.pvDetails.locationType, tc.want)
			}
		})
	}
}

func TestMergeSCMountOptionsOnMissingKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		config   *ProfileConfig
		userOpts []string
		want     []string
	}{
		{name: "nil config - should return user options", userOpts: []string{"only-dir=a"}, want: []string{"only-dir=a"}},
		{name: "nil scDetails - should return user options", config: &ProfileConfig{}, userOpts: []string{"only-dir=a"}, want: []string{"only-dir=a"}},
		{
			name:     "valid SC options - should merge missing keys without overriding user options",
			config:   &ProfileConfig{scDetails: &scDetails{mountOptions: []string{"only-dir=sc-dir", "anonymous-access"}}},
			userOpts: []string{"only-dir=user-dir"},
			want:     []string{"only-dir=user-dir", "anonymous-access"},
		},
		{
			name:     "invalid user option - should fall back to user options",
			config:   &ProfileConfig{scDetails: &scDetails{mountOptions: []string{"anonymous-access"}}},
			userOpts: []string{"=invalid"},
			want:     []string{"=invalid"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.config.MergeSCMountOptionsOnMissingKeys(tc.userOpts)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("MergeSCMountOptionsOnMissingKeys() diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestMarshalRecommendationLog(t *testing.T) {
	t.Parallel()

	v1ScanKeys := []string{
		"bucketTotalObjects",
		"bucketTotalDataSizeBytes",
		"bucketHNSEnabled",
		"requiredFileCacheBytes",
		"requiredMetadataStatCacheBytes",
	}

	tests := []struct {
		name                 string
		useV2                bool
		statCacheVolumeCount *int
		lssdVolumeCount      *int
		wantPresent          []string
		wantAbsent           []string
	}{
		{
			name:        "V1 keeps bucket scan fields and omits V2 volume counts",
			useV2:       false,
			wantPresent: append([]string{"bucketLocationType"}, v1ScanKeys...),
			wantAbsent:  []string{"statCacheVolumeCount", "lssdVolumeCount"},
		},
		{
			name:        "V2 without split omits bucket scan fields and volume counts",
			useV2:       true,
			wantPresent: []string{"bucketLocationType"},
			wantAbsent:  append([]string{"statCacheVolumeCount", "lssdVolumeCount"}, v1ScanKeys...),
		},
		{
			name:                 "V2 stat cache only includes statCacheVolumeCount",
			useV2:                true,
			statCacheVolumeCount: ptr.To(2),
			wantPresent:          []string{"bucketLocationType", "statCacheVolumeCount"},
			wantAbsent:           append([]string{"lssdVolumeCount"}, v1ScanKeys...),
		},
		{
			name:                 "V2 stat cache and LSSD includes both volume counts",
			useV2:                true,
			statCacheVolumeCount: ptr.To(3),
			lssdVolumeCount:      ptr.To(2),
			wantPresent:          []string{"bucketLocationType", "statCacheVolumeCount", "lssdVolumeCount"},
			wantAbsent:           v1ScanKeys,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &ProfileConfig{
				useProfilesV2: tc.useV2,
				pvDetails:     &pvDetails{name: "test-pv", locationType: "region"},
				nodeDetails: &nodeDetails{
					name:             "test-node",
					nodeType:         nodeTypeGPU,
					nodeAllocatables: &parsedResourceList{},
				},
				podDetails: &podDetails{
					name:                 "test-pod",
					namespace:            "test-ns",
					statCacheVolumeCount: tc.statCacheVolumeCount,
					lssdVolumeCount:      tc.lssdVolumeCount,
					containerLimits:      &parsedResourceList{},
				},
			}
			raw, err := marshalRecommendationLog(cfg, &recommendation{}, &cacheRequirements{}, nil, 0, 0)
			if err != nil {
				t.Fatalf("marshalRecommendationLog() error = %v", err)
			}

			var parsed map[string]any
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			signals, ok := parsed["inputSignals"].(map[string]any)
			if !ok {
				t.Fatalf("inputSignals missing or not an object: %s", raw)
			}
			for _, key := range tc.wantPresent {
				if _, exists := signals[key]; !exists {
					t.Errorf("inputSignals missing key %q in %s", key, raw)
				}
			}
			for _, key := range tc.wantAbsent {
				if _, exists := signals[key]; exists {
					t.Errorf("inputSignals unexpectedly contains key %q in %s", key, raw)
				}
			}
		})
	}
}

func newTestLSSDProfileConfig(useV2 bool, locationType string) *ProfileConfig {
	return &ProfileConfig{
		useProfilesV2: useV2,
		pvDetails:     &pvDetails{name: "test-pv", locationType: locationType, numObjects: 10, totalSizeBytes: 100 * mib},
		scDetails: &scDetails{
			fuseMemoryAllocatableFactor: 1.0, fuseEphemeralStorageAllocatableFactor: 1.0,
			fileCacheMediumPriority: map[string][]string{nodeTypeGPU: {util.MediumLSSD}},
		},
		nodeDetails: &nodeDetails{
			name: "test-gpu-lssd-node", nodeType: nodeTypeGPU,
			nodeAllocatables:                      &parsedResourceList{memoryBytes: 100 * mib, ephemeralStorageBytes: 200 * mib},
			hasLocalSSDEphemeralStorageAnnotation: true,
		},
		podDetails: &podDetails{name: "test-pod", namespace: "test-ns", containerLimits: &parsedResourceList{}, hasEphemeralFileCacheMount: true, hasRAMFileCacheMount: true},
	}
}

func TestStatCacheEnabled(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name              string
		setup             func() *ProfileConfig
		mountOpts         []string
		want              bool
		wantOverrideBytes int64
	}{
		{name: "nil config", setup: func() *ProfileConfig { return nil }},
		{name: "V1 profile", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(false, "region") }},
		{name: "V1 profile with finite override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(false, "region") }, mountOpts: []string{"metadata-cache:stat-cache-max-size-mb:50"}},
		{name: "V2 regional bucket", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, want: true},
		{name: "V2 zonal bucket without LSSD", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "zone") }, want: true},
		{name: "V2 CPU node without LSSD", setup: func() *ProfileConfig {
			cfg := newTestLSSDProfileConfig(true, "region")
			cfg.nodeDetails.nodeType = nodeTypeGeneralPurpose
			cfg.nodeDetails.hasLocalSSDEphemeralStorageAnnotation = false
			return cfg
		}, want: true},
		{name: "V2 zero memory budget", setup: func() *ProfileConfig {
			cfg := newTestLSSDProfileConfig(true, "zone")
			cfg.scDetails.fuseMemoryAllocatableFactor = 0
			return cfg
		}},
		{name: "V2 zero override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, mountOpts: []string{"metadata-cache:stat-cache-max-size-mb:0"}},
		{name: "V2 finite config override with auto LSSD", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, mountOpts: []string{"metadata-cache:stat-cache-max-size-mb:40"}, wantOverrideBytes: 40 * mib},
		{name: "V2 finite CLI override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "zone") }, mountOpts: []string{"stat-cache-max-size-mb=40"}, wantOverrideBytes: 40 * mib},
		{name: "V2 infinite override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, mountOpts: []string{"metadata-cache:stat-cache-max-size-mb:-1"}, wantOverrideBytes: -1},
		{name: "V2 stat cache cleared when re-evaluated with override", setup: func() *ProfileConfig {
			cfg := newTestLSSDProfileConfig(true, "zone")
			_, _ = cfg.MergeRecommendedMountOptionsOnMissingKeys(nil)
			return cfg
		}, mountOpts: []string{"metadata-cache:stat-cache-max-size-mb:40"}, wantOverrideBytes: 40 * mib},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := tc.setup()
			if cfg != nil {
				if _, err := cfg.MergeRecommendedMountOptionsOnMissingKeys(tc.mountOpts); err != nil {
					t.Fatalf("MergeRecommendedMountOptionsOnMissingKeys() error = %v", err)
				}
			}
			if got := cfg.StatCacheEnabled(); got != tc.want {
				t.Errorf("StatCacheEnabled() = %v, want %v", got, tc.want)
			}
			if got := cfg.StatCacheOverrideBytes(); got != tc.wantOverrideBytes {
				t.Errorf("StatCacheOverrideBytes() = %d, want %d", got, tc.wantOverrideBytes)
			}
		})
	}
}

func TestLSSDFileCacheEnabled(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name              string
		setup             func() *ProfileConfig
		mountOpts         []string
		want              bool
		wantOverrideBytes int64
	}{
		{name: "nil config", setup: func() *ProfileConfig { return nil }},
		{name: "V1 GPU LSSD", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(false, "region") }},
		{name: "V1 GPU LSSD with finite override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(false, "region") }, mountOpts: []string{"file-cache:max-size-mb:50"}},
		{name: "V2 GPU LSSD regional bucket", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, want: true},
		{name: "V2 GPU LSSD zonal bucket", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "zone") }},
		{name: "V2 GPU LSSD with zero override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, mountOpts: []string{"file-cache:max-size-mb:0"}},
		{name: "V2 GPU LSSD with finite override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, mountOpts: []string{"file-cache:max-size-mb:50"}, wantOverrideBytes: 50 * mib},
		{name: "V2 GPU LSSD with infinite override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, mountOpts: []string{"file-cache:max-size-mb:-1"}, wantOverrideBytes: -1},
		{name: "V2 GPU LSSD with RAM medium override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, mountOpts: []string{"file-cache:max-size-mb:50", "file-cache-medium=ram"}},
		{name: "V2 GPU LSSD with RAM medium and no size override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, mountOpts: []string{"file-cache-medium=ram"}},
		{name: "V2 GPU LSSD with RAM then LSSD medium (last wins)", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, mountOpts: []string{"file-cache-medium=ram", "file-cache-medium=lssd"}, want: true},
		{name: "V2 GPU LSSD with RAM then LSSD medium and size override (last wins)", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, mountOpts: []string{"file-cache:max-size-mb:50", "file-cache-medium=ram", "file-cache-medium=lssd"}, wantOverrideBytes: 50 * mib},
		{name: "V2 GPU LSSD with LSSD then RAM medium and size override (last wins)", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, mountOpts: []string{"file-cache:max-size-mb:50", "file-cache-medium=lssd", "file-cache-medium=ram"}},
		{name: "V2 GPU LSSD with custom cache volume override", setup: func() *ProfileConfig {
			cfg := newTestLSSDProfileConfig(true, "region")
			cfg.podDetails.labels = map[string]string{webhook.GcsfuseCacheCreatedByUserLabel: util.TrueStr}
			return cfg
		}, mountOpts: []string{"file-cache:max-size-mb:50"}},
		{name: "V2 CPU node without LSSD", setup: func() *ProfileConfig {
			cfg := newTestLSSDProfileConfig(true, "region")
			cfg.nodeDetails.nodeType = nodeTypeGeneralPurpose
			cfg.nodeDetails.hasLocalSSDEphemeralStorageAnnotation = false
			return cfg
		}, mountOpts: []string{"file-cache:max-size-mb:50"}},
		{name: "V2 LSSD cleared when re-evaluated with override", setup: func() *ProfileConfig {
			cfg := newTestLSSDProfileConfig(true, "region")
			_, _ = cfg.MergeRecommendedMountOptionsOnMissingKeys(nil)
			return cfg
		}, mountOpts: []string{"file-cache:max-size-mb:50"}, wantOverrideBytes: 50 * mib},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := tc.setup()
			if cfg != nil {
				if _, err := cfg.MergeRecommendedMountOptionsOnMissingKeys(tc.mountOpts); err != nil {
					t.Fatalf("MergeRecommendedMountOptionsOnMissingKeys() error = %v", err)
				}
			}
			if got := cfg.LSSDFileCacheEnabled(); got != tc.want {
				t.Errorf("LSSDFileCacheEnabled() = %v, want %v", got, tc.want)
			}
			if got := cfg.LSSDFileCacheOverrideBytes(); got != tc.wantOverrideBytes {
				t.Errorf("LSSDFileCacheOverrideBytes() = %d, want %d", got, tc.wantOverrideBytes)
			}
		})
	}
}

// captureStdout redirects os.Stdout, so callers must not use t.Parallel().
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = origStdout }()

	fn()
	_ = w.Close()
	out, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatalf("io.ReadAll() error = %v", err)
	}
	return strings.TrimSpace(string(out))
}

func TestSplitCacheBudgets(t *testing.T) {
	testCases := []struct {
		name               string
		setup              func() *ProfileConfig
		userOpts           []string
		overrideOpts       []string
		usage              PodCacheUsage
		checkIdempotent    bool
		wantDeferred       bool
		wantOpts           []string
		wantNoMediumFlag   bool
		wantOptsExact      []string
		wantStatLogCount   *int
		wantStatLogBytes   *int64
		wantLSSDLogCount   *int
		wantLSSDLogBytes   *int64
		wantLogMsgContains []string
	}{
		{name: "single LSSD and stat cache volume - should keep full budgets and log on split", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 1, LSSDVolumeCount: 1}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:100", "file-cache:max-size-mb:200"}, wantStatLogCount: ptr.To(1), wantStatLogBytes: ptr.To(100 * mib), wantLSSDLogCount: ptr.To(1), wantLSSDLogBytes: ptr.To(200 * mib), wantLogMsgContains: []string{"FileCache: 200MiB (lssd)", "MetadataStatCache: 100MiB"}},
		{name: "two LSSD and three stat cache volumes - should split both budgets idempotently without mutating input", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 3, LSSDVolumeCount: 2}, checkIdempotent: true, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:100"}, wantStatLogCount: ptr.To(3), wantStatLogBytes: ptr.To(int64(34952533)), wantLSSDLogCount: ptr.To(2), wantLSSDLogBytes: ptr.To(100 * mib), wantLogMsgContains: []string{"FileCache: 100MiB (lssd)", "MetadataStatCache: 34MiB"}},
		{name: "three LSSD volumes - should round MiB up", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 1, LSSDVolumeCount: 3}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:100", "file-cache:max-size-mb:67"}, wantStatLogCount: ptr.To(1), wantStatLogBytes: ptr.To(100 * mib), wantLSSDLogCount: ptr.To(3), wantLSSDLogBytes: ptr.To(int64(69905066)), wantLogMsgContains: []string{"FileCache: 67MiB (lssd)", "MetadataStatCache: 100MiB"}},
		{name: "single LSSD volume with finite override - should subtract reserved bytes", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 1, LSSDVolumeCount: 1, LSSDReservedBytes: 50 * mib}, wantDeferred: true, wantOpts: []string{"file-cache:max-size-mb:150"}, wantStatLogCount: ptr.To(1), wantStatLogBytes: ptr.To(100 * mib), wantLSSDLogCount: ptr.To(1), wantLSSDLogBytes: ptr.To(150 * mib), wantLogMsgContains: []string{"FileCache: 150MiB (lssd)"}},
		{name: "two LSSD volumes with finite override - should subtract then split remainder", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 1, LSSDVolumeCount: 2, LSSDReservedBytes: 50 * mib}, wantDeferred: true, wantOpts: []string{"file-cache:max-size-mb:75"}, wantStatLogCount: ptr.To(1), wantStatLogBytes: ptr.To(100 * mib), wantLSSDLogCount: ptr.To(2), wantLSSDLogBytes: ptr.To(75 * mib), wantLogMsgContains: []string{"FileCache: 75MiB (lssd)"}},
		{name: "finite LSSD overrides equal to budget - should disable file cache and remove medium flag", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 1, LSSDVolumeCount: 1, LSSDReservedBytes: 200 * mib}, wantDeferred: true, wantOpts: []string{"file-cache:max-size-mb:0"}, wantNoMediumFlag: true, wantStatLogCount: ptr.To(1), wantStatLogBytes: ptr.To(100 * mib), wantLSSDLogCount: ptr.To(1), wantLSSDLogBytes: ptr.To(int64(0)), wantLogMsgContains: []string{"FileCache: 0MiB |"}},
		{name: "finite LSSD overrides exceeding budget - should disable file cache and remove medium flag", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 1, LSSDVolumeCount: 1, LSSDReservedBytes: 250 * mib}, wantDeferred: true, wantOpts: []string{"file-cache:max-size-mb:0"}, wantNoMediumFlag: true, wantStatLogCount: ptr.To(1), wantStatLogBytes: ptr.To(100 * mib), wantLSSDLogCount: ptr.To(1), wantLSSDLogBytes: ptr.To(int64(0)), wantLogMsgContains: []string{"FileCache: 0MiB |"}},
		{name: "LSSD remainder smaller than volume count - should disable file cache and remove medium flag", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 1, LSSDVolumeCount: 2, LSSDReservedBytes: 200*mib - 1}, wantDeferred: true, wantOpts: []string{"file-cache:max-size-mb:0"}, wantNoMediumFlag: true, wantStatLogCount: ptr.To(1), wantStatLogBytes: ptr.To(100 * mib), wantLSSDLogCount: ptr.To(2), wantLSSDLogBytes: ptr.To(int64(0)), wantLogMsgContains: []string{"FileCache: 0MiB |"}},
		{name: "infinite LSSD override with finite override - should warn and split remaining budget", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 1, LSSDVolumeCount: 1, LSSDReservedBytes: 50 * mib, HasInfiniteLSSDOverride: true}, wantDeferred: true, wantOpts: []string{"file-cache:max-size-mb:150"}, wantStatLogCount: ptr.To(1), wantStatLogBytes: ptr.To(100 * mib), wantLSSDLogCount: ptr.To(1), wantLSSDLogBytes: ptr.To(150 * mib), wantLogMsgContains: []string{"FileCache: 150MiB (lssd)"}},
		{name: "V2 zonal bucket - should defer and split only stat cache", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "zone") }, usage: PodCacheUsage{StatCacheVolumeCount: 2, LSSDVolumeCount: 2}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:50", "file-cache:max-size-mb:0"}, wantStatLogCount: ptr.To(2), wantStatLogBytes: ptr.To(50 * mib), wantLogMsgContains: []string{"FileCache: 0MiB | MetadataStatCache: 50MiB"}},
		{name: "two stat cache volumes with finite override - should subtract then split remainder", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "zone") }, usage: PodCacheUsage{StatCacheVolumeCount: 2, StatCacheReservedBytes: 30 * mib}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:35", "file-cache:max-size-mb:0"}, wantStatLogCount: ptr.To(2), wantStatLogBytes: ptr.To(35 * mib), wantLogMsgContains: []string{"MetadataStatCache: 35MiB"}},
		{name: "finite stat cache overrides equal to budget - should disable stat cache without affecting LSSD", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 1, StatCacheReservedBytes: 100 * mib, LSSDVolumeCount: 2}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:0", "file-cache:max-size-mb:100"}, wantStatLogCount: ptr.To(1), wantStatLogBytes: ptr.To(int64(0)), wantLSSDLogCount: ptr.To(2), wantLSSDLogBytes: ptr.To(100 * mib), wantLogMsgContains: []string{"FileCache: 100MiB (lssd)", "MetadataStatCache: 0MiB"}},
		{name: "finite stat cache overrides exceeding budget - should disable stat cache", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "zone") }, usage: PodCacheUsage{StatCacheVolumeCount: 2, StatCacheReservedBytes: 120 * mib}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:0"}, wantStatLogCount: ptr.To(2), wantStatLogBytes: ptr.To(int64(0)), wantLogMsgContains: []string{"MetadataStatCache: 0MiB"}},
		{name: "stat cache remainder smaller than volume count - should disable stat cache", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "zone") }, usage: PodCacheUsage{StatCacheVolumeCount: 2, StatCacheReservedBytes: 100*mib - 1}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:0"}, wantStatLogCount: ptr.To(2), wantStatLogBytes: ptr.To(int64(0)), wantLogMsgContains: []string{"MetadataStatCache: 0MiB"}},
		{name: "infinite stat cache override with finite override - should warn and split remaining budget", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "zone") }, usage: PodCacheUsage{StatCacheVolumeCount: 1, StatCacheReservedBytes: 30 * mib, HasInfiniteStatCacheOverride: true}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:70"}, wantStatLogCount: ptr.To(1), wantStatLogBytes: ptr.To(70 * mib), wantLogMsgContains: []string{"MetadataStatCache: 70MiB"}},
		{name: "zero memory budget with auto LSSD - should split only LSSD and omit statCacheVolumeCount", setup: func() *ProfileConfig {
			cfg := newTestLSSDProfileConfig(true, "region")
			cfg.scDetails.fuseMemoryAllocatableFactor = 0
			return cfg
		}, usage: PodCacheUsage{StatCacheVolumeCount: 2, LSSDVolumeCount: 2}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:0", "file-cache:max-size-mb:100"}, wantLSSDLogCount: ptr.To(2), wantLSSDLogBytes: ptr.To(100 * mib), wantLogMsgContains: []string{"FileCache: 100MiB (lssd)", "MetadataStatCache: 0MiB"}},
		{name: "stat cache override with auto LSSD - should split only LSSD and keep stat cache override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, userOpts: []string{"metadata-cache:stat-cache-max-size-mb:40"}, usage: PodCacheUsage{StatCacheVolumeCount: 2, StatCacheReservedBytes: 40 * mib, LSSDVolumeCount: 2}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:40", "file-cache:max-size-mb:100"}, wantLSSDLogCount: ptr.To(2), wantLSSDLogBytes: ptr.To(100 * mib), wantLogMsgContains: []string{"FileCache: 100MiB (lssd)", "MetadataStatCache: 40MiB (override)"}},
		{name: "auto stat cache with RAM file cache medium - should split only stat cache and keep file cache untouched", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, userOpts: []string{"file-cache-medium=ram"}, usage: PodCacheUsage{StatCacheVolumeCount: 2, LSSDVolumeCount: 2}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:50", "file-cache:max-size-mb:200", "file-cache-medium=ram"}, wantStatLogCount: ptr.To(2), wantStatLogBytes: ptr.To(50 * mib), wantLogMsgContains: []string{"MetadataStatCache: 50MiB"}},
		{name: "auto stat cache with LSSD override - should split only stat cache and keep LSSD override", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, userOpts: []string{"file-cache:max-size-mb:50"}, usage: PodCacheUsage{StatCacheVolumeCount: 2, LSSDVolumeCount: 2, LSSDReservedBytes: 50 * mib}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:50", "file-cache:max-size-mb:50"}, wantStatLogCount: ptr.To(2), wantStatLogBytes: ptr.To(50 * mib), wantLogMsgContains: []string{"FileCache: 50MiB (override)", "MetadataStatCache: 50MiB"}},
		{name: "non-positive counts - should clamp both to 1", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 0, LSSDVolumeCount: 0}, wantDeferred: true, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:100", "file-cache:max-size-mb:200"}, wantStatLogCount: ptr.To(1), wantStatLogBytes: ptr.To(100 * mib), wantLSSDLogCount: ptr.To(1), wantLSSDLogBytes: ptr.To(200 * mib), wantLogMsgContains: []string{"FileCache: 200MiB (lssd)", "MetadataStatCache: 100MiB"}},
		{name: "missing cache options - should leave options unchanged and log", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "region") }, overrideOpts: []string{"implicit-dirs"}, usage: PodCacheUsage{StatCacheVolumeCount: 2, LSSDVolumeCount: 2}, wantDeferred: true, wantOptsExact: []string{"implicit-dirs"}, wantStatLogCount: ptr.To(2), wantStatLogBytes: ptr.To(50 * mib), wantLSSDLogCount: ptr.To(2), wantLSSDLogBytes: ptr.To(100 * mib), wantLogMsgContains: []string{"FileCache: 100MiB (lssd)", "MetadataStatCache: 50MiB"}},
		{name: "V2 with stat cache override and zonal bucket - should log immediately and make split a no-op", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(true, "zone") }, userOpts: []string{"metadata-cache:stat-cache-max-size-mb:40"}, usage: PodCacheUsage{StatCacheVolumeCount: 2, LSSDVolumeCount: 2}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:40", "file-cache:max-size-mb:0"}},
		{name: "V1 LSSD - should log immediately and make split a no-op", setup: func() *ProfileConfig { return newTestLSSDProfileConfig(false, "region") }, usage: PodCacheUsage{StatCacheVolumeCount: 2, LSSDVolumeCount: 2}, wantOpts: []string{"file-cache:max-size-mb:100"}},
		{name: "nil config - should be a no-op", setup: func() *ProfileConfig { return nil }, overrideOpts: []string{"metadata-cache:stat-cache-max-size-mb:100", "file-cache:max-size-mb:200"}, usage: PodCacheUsage{StatCacheVolumeCount: 2, LSSDVolumeCount: 2}, wantOptsExact: []string{"metadata-cache:stat-cache-max-size-mb:100", "file-cache:max-size-mb:200"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.setup()
			var mountOpts []string
			if cfg != nil {
				var err error
				mergeLog := captureStdout(t, func() {
					mountOpts, err = cfg.MergeRecommendedMountOptionsOnMissingKeys(tc.userOpts)
				})
				if err != nil {
					t.Fatalf("MergeRecommendedMountOptionsOnMissingKeys() error = %v", err)
				}
				if tc.wantDeferred && mergeLog != "" {
					t.Errorf("expected deferred log, got %s", mergeLog)
				}
				if !tc.wantDeferred && mergeLog == "" {
					t.Errorf("expected immediate log, got empty stdout")
				}
			}
			if tc.overrideOpts != nil {
				mountOpts = tc.overrideOpts
			}

			origCopy := slices.Clone(mountOpts)
			var got []string
			splitLog := captureStdout(t, func() {
				got = cfg.SplitCacheBudgets(mountOpts, tc.usage)
			})
			if tc.checkIdempotent {
				var got2 []string
				splitLog2 := captureStdout(t, func() {
					got2 = cfg.SplitCacheBudgets(mountOpts, tc.usage)
				})
				if diff := cmp.Diff(got, got2); diff != "" {
					t.Errorf("repeated SplitCacheBudgets() diff (-first +second):\n%s", diff)
				}
				if splitLog != splitLog2 {
					t.Errorf("repeated SplitCacheBudgets() log mismatch:\nfirst:  %s\nsecond: %s", splitLog, splitLog2)
				}
			}

			if diff := cmp.Diff(origCopy, mountOpts); diff != "" {
				t.Errorf("SplitCacheBudgets mutated caller mountOptions (-orig +after):\n%s", diff)
			}
			if tc.wantOptsExact != nil {
				if diff := cmp.Diff(tc.wantOptsExact, got); diff != "" {
					t.Errorf("SplitCacheBudgets() diff (-want +got):\n%s", diff)
				}
			}
			for _, wantOpt := range tc.wantOpts {
				if !slices.Contains(got, wantOpt) {
					t.Errorf("expected option %q in %v", wantOpt, got)
				}
			}
			if tc.wantNoMediumFlag && slices.Contains(got, "file-cache-medium=lssd") {
				t.Errorf("expected file-cache-medium=lssd to be removed in %v", got)
			}

			if tc.wantStatLogCount == nil && tc.wantLSSDLogCount == nil {
				if splitLog != "" {
					t.Errorf("expected no log from SplitCacheBudgets, got %s", splitLog)
				}
				return
			}

			var entry GCSFuseCSIRecommendationLog
			if err := json.Unmarshal([]byte(splitLog), &entry); err != nil {
				t.Fatalf("json.Unmarshal(splitLog) error = %v, raw = %q", err, splitLog)
			}
			if diff := cmp.Diff(tc.wantStatLogCount, entry.InputSignals.StatCacheVolumeCount); diff != "" {
				t.Errorf("statCacheVolumeCount diff (-want +got):\n%s", diff)
			}
			if tc.wantStatLogBytes != nil && (entry.InputSignals.FuseBudgetMemoryBytes != *tc.wantStatLogBytes || entry.Decision.MetadataStatCacheBytes != *tc.wantStatLogBytes) {
				t.Errorf("expected memory budget and metadataStatCacheBytes %d, got budget=%d cache=%d", *tc.wantStatLogBytes, entry.InputSignals.FuseBudgetMemoryBytes, entry.Decision.MetadataStatCacheBytes)
			}
			if diff := cmp.Diff(tc.wantLSSDLogCount, entry.InputSignals.LSSDVolumeCount); diff != "" {
				t.Errorf("lssdVolumeCount diff (-want +got):\n%s", diff)
			}
			if tc.wantLSSDLogBytes != nil && (entry.InputSignals.FuseBudgetEphemeralStorageBytes != *tc.wantLSSDLogBytes || entry.Decision.FileCacheBytes != *tc.wantLSSDLogBytes) {
				t.Errorf("expected ephemeral budget and fileCacheBytes %d, got budget=%d cache=%d", *tc.wantLSSDLogBytes, entry.InputSignals.FuseBudgetEphemeralStorageBytes, entry.Decision.FileCacheBytes)
			}
			if tc.wantNoMediumFlag && entry.Decision.FileCacheMedium != "" {
				t.Errorf("expected empty fileCacheMedium when disabled, got %q", entry.Decision.FileCacheMedium)
			}
			for _, wantMsg := range tc.wantLogMsgContains {
				if !strings.Contains(entry.Message, wantMsg) {
					t.Errorf("expected log message to contain %q, got %q", wantMsg, entry.Message)
				}
			}
		})
	}
}
