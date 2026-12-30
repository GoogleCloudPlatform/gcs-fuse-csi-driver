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
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/clientset"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/storage"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/metrics"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	"golang.org/x/mod/semver"
	"golang.org/x/net/context"
	"golang.org/x/oauth2"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	mount "k8s.io/mount-utils"

	"github.com/googlecloudplatform/gcs-fuse-csi-driver/proto/mounter"
)

const (
	UmountTimeout = time.Second * 5
	// GCSFuseKernelParamsFilePollInterval is the interval at which the GCSFuse kernel
	// parameters file is polled and any changes to kernel parameter files are applied.
	GCSFuseKernelParamsFilePollInterval = time.Second * 5
	FuseMountType                       = "fuse"
	maxGCSFuseVolumesForMetrics         = 10
	unmountRetryInterval                = 100 * time.Millisecond
	unmountRetryBackoffFactor           = 2.0
	unmountRetryJitter                  = 0.1
	// Standard unmount has no built-in timeout, so we use a short timeout to fail fast.
	standardUnmountRetryTimeout = 2 * time.Second
	standardUnmountRetrySteps   = 5
	// Force unmount attempts include an initial non-force unmount with a
	// 5 second timeout (as defined in vendor/k8s.io/mount-utils/mount_linux.go).
	// We then retry force unmounting for 2 seconds.
	// Thus the full timeout is 7 seconds.
	forceUnmountRetryTimeout = 7 * time.Second
	forceUnmountRetrySteps   = 6
	bucketLocationTimeout    = 10 * time.Second
	// Machine type prefix for TPU v6e nodes where gRPC-by-default is gated on GKE nodepool version
	// and hardware GRO/LRO offloads are enabled.
	tpuV6eMachineTypePrefix = "ct6e-standard-"
	gkePrereleasePrefix     = "-gke."
	// Istio's init container that sets up iptables redirection (not injected with Istio CNI), the pod annotations
	// that exclude outbound traffic from that redirection, and the port DirectPath gRPC needs excluded.
	istioInitContainerName                 = "istio-init"
	istioExcludeOutboundPortsAnnotation    = "traffic.sidecar.istio.io/excludeOutboundPorts"
	istioExcludeOutboundIPRangesAnnotation = "traffic.sidecar.istio.io/excludeOutboundIPRanges"
	directPathHTTPSPort                    = "443"
)

// Minimum GKE nodepool versions required to enable gRPC by default on TPU v6e nodes per minor release.
// These versions map to the first GKE nodepool releases bundling COS >= cos-125-19216-395-138,
// which includes the Linux kernel HW-GRO header-split fix required for TPU v6e nodes.
var minGKEVersionByMinorForTPUv6e = map[string]string{
	"v1.34": "v1.34.9-gke.1287000",
	"v1.35": "v1.35.6-gke.1258000",
	"v1.36": "v1.36.0-gke.4681000",
	"v1.37": "v1.37.1-gke.1552000",
}

// Outbound IP ranges that a pod must exclude from Istio redirection, in addition to port 443, to keep
// DirectPath gRPC working when istio-init runs after gke-gcsfuse-sidecar: the GCE metadata server and
// the DirectPath IPv4 and IPv6 ranges listed in https://cloud.google.com/storage/docs/direct-connectivity.
// On IPv4-only pods, istio-init does not program ip6tables rules, so only the IPv4 ranges are required.
var (
	directPathIPv4ExcludeRanges = []netip.Prefix{
		netip.MustParsePrefix("169.254.169.254/32"),
		netip.MustParsePrefix("34.126.0.0/18"),
	}
	directPathDualStackExcludeRanges = []netip.Prefix{
		netip.MustParsePrefix("169.254.169.254/32"),
		netip.MustParsePrefix("34.126.0.0/18"),
		netip.MustParsePrefix("2001:4860:8040::/42"),
	}
)

// profileMounter is implemented by csi_mounter.Mounter so NodePublishVolume can pass profile info for per-Pod cache splitting.
type profileMounter interface {
	MountWithProfile(source, target, fstype string, options []string, profile *profiles.ProfileConfig) error
}

// nodeServer handles mounting and unmounting of GCS FUSE volumes on a node.
type nodeServer struct {
	csi.UnimplementedNodeServer
	driver                *GCSDriver
	storageServiceManager storage.ServiceManager
	mounter               mount.Interface
	nwMgr                 NetworkManager
	volumeLocks           *util.VolumeLocks
	k8sClients            clientset.Interface
	limiter               *rate.Limiter
	volumeStateStore      *util.VolumeStateStore
	// Serializes default NIC GRO/LRO offload enablement, preventing concurrent duplicate runs
	// and latching once EnableHWgroOnDefaultNIC succeeds while allowing retry on transient errors.
	enableHWgroMu   sync.Mutex
	enableHWgroDone atomic.Bool
	// Tracks the background GRO/LRO enablement goroutine for deterministic synchronization in tests.
	enableHWgroWg sync.WaitGroup
}

func newNodeServer(driver *GCSDriver, mounter mount.Interface) csi.NodeServer {
	return &nodeServer{
		driver:                driver,
		storageServiceManager: driver.config.StorageServiceManager,
		mounter:               mounter,
		nwMgr:                 driver.config.NetworkManager,
		volumeLocks:           util.NewVolumeLocks(),
		k8sClients:            driver.config.K8sClients,
		limiter:               rate.NewLimiter(2, 20),
		volumeStateStore:      util.NewVolumeStateStore(),
	}
}

func (s *nodeServer) NodeGetInfo(_ context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{
		NodeId: s.driver.config.NodeID,
	}, nil
}

func (s *nodeServer) NodeGetCapabilities(_ context.Context, _ *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: s.driver.nscap,
	}, nil
}

func (s *nodeServer) NodePublishVolumeForSharedMount(_ context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	// Validate arguments
	stagingPath := req.GetStagingTargetPath()
	if len(stagingPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume Staging Target Path must be provided")
	}
	targetPath := req.GetTargetPath()
	if len(targetPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume Target Path must be provided")
	}
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume Volume ID must be provided")
	}
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume Volume capability must be provided")
	}
	if err := s.driver.validateVolumeCapabilities([]*csi.VolumeCapability{req.GetVolumeCapability()}); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	publishContext := req.GetPublishContext()
	if publishContext == nil {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume Publish Context must be provided")
	}
	mounterPodNamespace := publishContext[PublishContextKeyMounterPodNamespace]
	if len(mounterPodNamespace) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume Mounter Pod Namespace must be provided")
	}
	mounterPodName := publishContext[PublishContextKeyMounterPodName]
	if len(mounterPodName) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolume Mounter Pod Name must be provided")
	}
	args, err := parseRequestArguments(req.GetVolumeId(), req.GetReadonly(), req.GetVolumeCapability(), req.GetVolumeContext())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Acquire a lock on the target path instead of volumeID, since we do not want to serialize multiple node publish calls on the same volume.
	if acquired := s.volumeLocks.TryAcquire(targetPath); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, targetPath)
	}
	defer s.volumeLocks.Release(targetPath)

	// Verify mounter pod exists.
	mounterPod, err := s.k8sClients.GetPodWithFallback(mounterPodNamespace, mounterPodName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.FailedPrecondition, "failed to get mounter pod: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "failed to get mounter pod: %v", err)
	}
	if mounterPod == nil {
		return nil, status.Errorf(codes.Internal, "mounter pod %s/%s cannot be nil", mounterPodNamespace, mounterPodName)
	}

	// Verify workload service account name matches mounter pod.
	// If neither the workload nor the mounter pod specifies a service account, the Kubernetes ServiceAccount
	// admission controller defaults both to "default", so the equality check passes as expected.
	targetDesc := "mounter pod"
	vc := req.GetVolumeContext()
	if err := webhook.ValidateServiceAccountName(vc[VolumeContextKeyServiceAccountName], mounterPod.Spec.ServiceAccountName, targetDesc); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}

	// Verify workload fsGroup matches mounter pod.
	var mounterFSGroup string
	if mounterPod.Spec.SecurityContext != nil && mounterPod.Spec.SecurityContext.FSGroup != nil {
		mounterFSGroup = strconv.FormatInt(*mounterPod.Spec.SecurityContext.FSGroup, 10)
	}
	workloadFSGroup := req.GetVolumeCapability().GetMount().GetVolumeMountGroup()
	if err := webhook.ValidateFSGroup(workloadFSGroup, mounterFSGroup, targetDesc); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}

	// Surface any GCSFuse error to the user.
	if s.driver.config.FeatureOptions == nil || s.driver.config.FeatureOptions.SharedMountOptions == nil {
		return nil, status.Error(codes.Internal, "shared mount options can't be nil")
	}
	config := s.driver.config.FeatureOptions.SharedMountOptions
	if config.EmptyDirBasePath == nil {
		return nil, status.Error(codes.Internal, "empty dir base path function can't be nil")
	}
	emptyDirPath := config.EmptyDirBasePath(string(mounterPod.UID))
	code, err := checkMounterPodErrorFile(emptyDirPath)
	if err != nil {
		return nil, status.Error(code, err.Error())
	}

	cs, err := getMounterPodContainerStatus(mounterPod)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	code, err = checkContainerStatusErr(cs)
	if code != codes.OK {
		return nil, status.Error(code, err.Error())
	}

	// We ignore the pod UID parsed from the target path, since we register the mounter pod's UID instead.
	_, volumeName, err := util.ParsePodIDVolumeFromTargetpath(targetPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to parse volume name from target path %q: %v", targetPath, err)
	}
	mounterPodUID := string(mounterPod.UID)

	// Start monitoring goroutine for new mounts.
	mounterPodImage, err := mounterPodImage(mounterPod)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get image of mounter pod %s/%s: %v", mounterPodNamespace, mounterPodName, err)
	}

	// NodePublish is guaranteed to be called after NodeStage has waited for mounter pod to become running.
	// Mounter pod not running at this stage means that the pod started and failed (e.g. killed by Kubelet
	// during OOMKILL).
	if mounterPod.Status.Phase != corev1.PodRunning {
		return nil, status.Errorf(codes.Internal, "mounter pod %s/%s was found with an unexpected status: %+v", mounterPodNamespace, mounterPodName, mounterPod.Status)
	}

	// Verify staging path mounted.
	mounted, err := s.isDirMounted(stagingPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to check if path %q is already mounted: %v", stagingPath, err)
	}
	if !mounted {
		return nil, status.Errorf(codes.Internal, "staging path %s was not found mounted", stagingPath)
	}

	// Use staging path as the volume identifier because NodePublishVolumeForSharedMount is only
	// called when the shared mount feature is being used. VolumeState stores the shared state of
	// all bind-mounted target paths from the same staging path, and is used to idempotently start
	// and re-start processes such as GCSFuse Kernel Params monitoring and metrics registration, which need to
	// be re-invoked when the driver restarts, by leveraging the node re-publish capability.
	startSharedMountProcesses := func() {
		vs, _ := s.volumeStateStore.LoadOrStore(stagingPath, &util.VolumeState{
			// Store the mounterPodUID and the volumeName, so that NodeUnstageVolume can call UnregisterMetricsCollector, since
			// these fields aren't available during node unstaging. If the driver restarts, the VolumeState will no longer
			// be in memory, so these fields will be lost, but the metrics collector will also not be running anymore, so we don't
			// need to unregister it.
			MounterPodUID: mounterPodUID,
			VolumeName:    volumeName,
		})

		s.startGcsFuseKernelParamsMonitoring(stagingPath, emptyDirPath, mounterPodUID, volumeName, mounterPodImage, args.bucketName, vs)
		if !s.enableHWgroDone.Load() && !args.disableHWGRO && s.driver.config.FeatureOptions != nil &&
			s.driver.config.FeatureOptions.EnableHWgro && !s.isHWgroDisabledByStorageClass(vc, volumeName) {
			if node, nodeErr := s.k8sClients.GetNode(s.driver.config.NodeID); nodeErr != nil {
				klog.Warningf("Failed to get node %q for HW GRO/LRO enablement: %v", s.driver.config.NodeID, nodeErr)
			} else {
				s.enableHWgroIfApplicable(node, mounterPodImage, false)
			}
		}

		if s.driver.config.MetricsManager != nil && !args.disableMetricsCollection {
			// Shared mounter pods are node-level system pods managed by the CSI controller rather
			// than a single workload controller, so ExtractK8sController resolves to ("", "") when enabled.
			var mounterControllerType, mounterControllerName string
			if s.driver.config.FeatureOptions != nil && s.driver.config.FeatureOptions.EnableGcsFuseVolumeMetricsSchema {
				mounterControllerType, mounterControllerName = metrics.ExtractK8sController(mounterPod)
			}
			klog.V(4).Infof("NodePublishVolume enabling metrics collector for staging path %q", stagingPath)
			s.driver.config.MetricsManager.RegisterMetricsCollector(stagingPath, mounterPodNamespace, mounterPodName, args.bucketName, s.driver.config.NodeID, emptyDirPath, mounterPodUID, volumeName, mounterControllerType, mounterControllerName)
		}
		return
	}

	// Succeed if the target path was already mounted.
	targetPathMounted, err := s.isDirMounted(targetPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to check if path %q is already mounted: %v", targetPath, err)
	}
	if targetPathMounted {
		klog.Infof("NodePublishVolume succeeded on staging path %q to target path %q, mount already exists.", stagingPath, targetPath)
		startSharedMountProcesses()
		return &csi.NodePublishVolumeResponse{}, nil
	}

	// Create target path dir.
	klog.Infof("NodePublishVolume attempting mkdir for target path %q", targetPath)
	if err := os.MkdirAll(targetPath, 0o750); err != nil {
		return nil, status.Errorf(codes.Internal, "mkdir failed for path %q: %v", targetPath, err)
	}

	// Prepare mount options specific to the bind mount.
	bindMountOptions := []string{"bind"}
	if req.GetReadonly() {
		bindMountOptions = append(bindMountOptions, "ro")
	}

	// Bind mount staging path to target path.
	klog.Infof("NodePublishVolume attempting to bind mount staging path %q to target path %q", stagingPath, targetPath)
	if err = s.mounter.MountSensitiveWithoutSystemd(stagingPath, targetPath, "", bindMountOptions, nil); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to bind mount staging path %q to target path %q: %v", stagingPath, targetPath, err)
	}

	startSharedMountProcesses()
	return &csi.NodePublishVolumeResponse{}, nil
}

func (s *nodeServer) populateDriverFlagsForDefaulting(node *corev1.Node, mounterImage string, emptyDirBasePath string) error {
	if node == nil {
		return fmt.Errorf("node cannot be nil")
	}
	if !util.IsSidecarVersionSupportedForGivenFeature(mounterImage, MachineTypeAutoConfigSidecarMinVersion, s.driver.config.AssumeGoodSidecarVersion) {
		return nil
	}

	shouldDisableAutoConfig := s.driver.config.DisableAutoconfig
	machineType, ok := node.Labels[clientset.MachineTypeKey]
	if !ok {
		klog.Warningf("Unable to fetch target node %v's machine type", node.Name)
		return nil
	}

	flagMap := map[string]string{
		"machine-type":       machineType,
		"disable-autoconfig": strconv.FormatBool(shouldDisableAutoConfig),
	}

	return writeDriverFlagsFile(flagMap, emptyDirBasePath)
}

func (s *nodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	// Validate the target path.
	targetPath := req.GetTargetPath()
	if len(targetPath) == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "NodePublishVolume target path must be provided")
	}

	// Switch to shared mount logic if the volume context indicates that shared mount is enabled.
	vc := req.GetVolumeContext()
	if s.driver.sharedMount(vc) {
		return s.NodePublishVolumeForSharedMount(ctx, req)
	}

	// Validate the bucket name before fetching the Pod or building profile config
	// so malformed bucket names fail fast with InvalidArgument without unnecessary
	// lookups or an Internal error from missing profile scan annotations.
	if _, err := extractAndValidateBucketName(req.GetVolumeId(), vc); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Get the Pod object.
	pod, err := s.k8sClients.GetPodWithFallback(vc[VolumeContextKeyPodNamespace], vc[VolumeContextKeyPodName])
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "failed to get pod: %v", err)
	}
	sidecarInjected, isInitContainer := webhook.ValidatePodHasSidecarContainerInjected(pod)
	gcsFuseSidecarImage := gcsFuseSidecarContainerImage(pod)

	// Recommend VolumeAttributes if the gcsfuse profiles feature is enabled.
	profilesEnabled := s.driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled
	profilesV2Enabled := profilesEnabled && s.driver.config.FeatureOptions.FeatureGCSFuseProfiles.EnableProfilesV2
	var profile *profiles.ProfileConfig
	if profilesEnabled {
		klog.V(4).Infof("NodePublishVolume gcsfuse profiles feature is enabled for pod %s/%s", pod.Namespace, pod.Name)
		profile, err = profiles.BuildProfileConfig(&profiles.BuildProfileConfigParams{
			TargetPath:          targetPath,
			ContainerName:       webhook.GcsFuseSidecarName,
			Clientset:           s.k8sClients,
			VolumeAttributeKeys: transformKeysToSet(volumeAttributesToMountOptionsMapping),
			NodeName:            s.driver.config.NodeID,
			IsInitContainer:     isInitContainer,
			Pod:                 pod,
			EnableProfilesV2:    profilesV2Enabled,
			VolumeContext:       vc,
			IsEphemeral:         vc[VolumeContextKeyEphemeral] == util.TrueStr,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to build profile config: %w", err)
		}
		if profile != nil {
			// Merge profile VolumeAttributes into the VolumeContext, respecting pre-existing keys.
			vc = profile.MergeVolumeAttributesOnRecommendedMissingKeys(vc)
		}
	}

	// Validate arguments
	args, err := parseRequestArguments(req.GetVolumeId(), req.GetReadonly(), req.GetVolumeCapability(), vc)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	klog.V(6).Infof("NodePublishVolume on volume %q has skipBucketAccessCheck %t", args.bucketName, args.skipCSIBucketAccessCheck)

	if err := s.driver.validateVolumeCapabilities([]*csi.VolumeCapability{req.GetVolumeCapability()}); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Acquire a lock on the target path instead of volumeID, since we do not want to serialize multiple node publish calls on the same volume.
	if acquired := s.volumeLocks.TryAcquire(targetPath); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, targetPath)
	}
	defer s.volumeLocks.Release(targetPath)

	// Use target path as an volume identifier because it corresponds to Pods and volumes.
	// Pods may belong to different namespaces and would need their own bucket access check.
	// We initialize volumeState if bucket name is NOT "_", I.e. It's not a dynamic mount.
	var vs *util.VolumeState
	if args.bucketName != "_" {
		var ok bool
		if vs, ok = s.volumeStateStore.Load(targetPath); !ok {
			vs = &util.VolumeState{}
			s.volumeStateStore.Store(targetPath, vs)
		}
	}
	// volumeState is safe to access if its not nil for remaining of function since volumeLock prevents
	// Node Publish/Unpublish Volume calls from running more than once at a time per volume.

	// Check if the given Service Account has the access to the GCS bucket, and the bucket exists.
	// skip check if it has ever succeeded
	storageEndpoint := storageEndpointFromUniverseDomain(s.driver.config.UniverseDomain)
	if vs != nil && !args.skipCSIBucketAccessCheck {
		if !vs.BucketAccessCheckPassed {
			// Rate limit the bucket access check. It calls remote APIs (the Kubernetes API, STS and GCS).
			// The result is kept in memory per target path, so republish calls skip the check once it has passed and do not wait here.
			if err := s.limiter.Wait(ctx); err != nil {
				return nil, status.Errorf(codes.Aborted, "NodePublishVolume request is aborted due to rate limit: %v", err)
			}
			storageService, err := s.prepareStorageService(ctx, vc, storageEndpoint)
			if err != nil {
				return nil, status.Errorf(codes.Unauthenticated, "failed to prepare storage service: %v", err)
			}
			defer storageService.Close()

			locationType, err := storageService.BucketLocationType(ctx, &storage.ServiceBucket{Name: args.bucketName})
			if err != nil {
				return nil, status.Errorf(storage.ParseErrCode(err), "failed to get GCS bucket %q: %v", args.bucketName, err)
			}

			vs.BucketAccessCheckPassed = true
			vs.BucketLocationType = locationType
		}
	}

	s.populateTokenAndBucketAccessCheckOptions(pod, gcsFuseSidecarImage, vc, &args, vc[VolumeContextKeyPodNamespace], vc[VolumeContextKeyServiceAccountName])
	args.fuseMountOptions = s.appendCloudProfilerOptions(gcsFuseSidecarImage, args.enableCloudProfilerForSidecar, vc[VolumeContextKeyPodName], string(pod.UID), args.fuseMountOptions)
	args.fuseMountOptions = s.appendAutoGoMemLimitOptions(gcsFuseSidecarImage, args.fuseMountOptions)

	node, err := s.k8sClients.GetNode(s.driver.config.NodeID)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "failed to get node: %v", err)
	}

	if err := s.checkWINodeLabel(node, pod.Spec.HostNetwork); err != nil {
		return nil, err
	}

	// Since the webhook mutating ordering is not definitive,
	// the sidecar position is not checked in the ValidatePodHasSidecarContainerInjected func.
	shouldInjectedByWebhook := strings.ToLower(pod.Annotations[webhook.GcsFuseVolumeEnableAnnotation]) == util.TrueStr
	if !sidecarInjected {
		if shouldInjectedByWebhook {
			return nil, status.Error(codes.Internal, "the webhook failed to inject the sidecar container into the Pod spec")
		}

		return nil, status.Error(codes.FailedPrecondition, "failed to find the sidecar container in Pod spec")
	}

	// Register metrics collector.
	// It is idempotent to register the same collector in node republish calls.
	podUID, volumeName, err := util.ParsePodIDVolumeFromTargetpath(targetPath)
	if err != nil {
		klog.Warningf("Failed to parse pod ID and volume name from target path %q: %v.", targetPath, err)
	}
	emptyDirBasePath, err := util.PrepareEmptyDir(targetPath, true)
	if err != nil {
		if util.IsSymlinkError(err) {
			return nil, status.Errorf(codes.PermissionDenied, "refusing to publish volume with symlink in emptyDir path %q: %v", targetPath, err)
		}
		klog.Warningf("Failed to prepare empty dir from target path %q: %v.", targetPath, err)
	}
	if s.driver.config.MetricsManager != nil && !args.disableMetricsCollection {
		schemaEnabled := s.driver.config.FeatureOptions != nil && s.driver.config.FeatureOptions.EnableGcsFuseVolumeMetricsSchema
		var gcsFuseVolumeCount int
		var countErr error
		if !schemaEnabled {
			gcsFuseVolumeCount, countErr = s.countGcsFuseVolumes(pod)
		}

		if !schemaEnabled && countErr != nil {
			klog.Errorf("Metrics collection is disabled for Pod %s/%s as counting the number of GCS FUSE volumes failed with error: %v", pod.Namespace, pod.Name, countErr)
		} else if !schemaEnabled && gcsFuseVolumeCount > maxGCSFuseVolumesForMetrics {
			klog.Warningf("Metrics collection is disabled for Pod %s/%s as the number of GCS FUSE volumes is %d, which is greater than the limit of %d.", pod.Namespace, pod.Name, gcsFuseVolumeCount, maxGCSFuseVolumesForMetrics)
		} else if podUID != "" && volumeName != "" && emptyDirBasePath != "" {
			var controllerType, controllerName string
			if schemaEnabled {
				controllerType, controllerName = metrics.ExtractK8sController(pod)
			}
			klog.V(4).Infof("NodePublishVolume enabling metrics collector for target path %q", targetPath)
			s.driver.config.MetricsManager.RegisterMetricsCollector(targetPath, pod.Namespace, pod.Name, args.bucketName, s.driver.config.NodeID, emptyDirBasePath, podUID, volumeName, controllerType, controllerName)
		}
	}

	// Check if the sidecar container is still required,
	// if not, put an exit file to the emptyDir path to
	// notify the sidecar container to exit.
	if !isInitContainer {
		if err := putExitFile(pod, targetPath); err != nil {
			return nil, status.Error(symlinkOrInternalCode(err), err.Error())
		}
	}

	// Check if the target path is already mounted
	mounted, err := s.isDirMounted(targetPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to check if path %q is already mounted: %v", targetPath, err)
	}

	// Skip mount if the mount on target path already exists.
	if mounted {
		// Check if there is any error from the gcsfuse
		// We only check for sidecar liveliness if the path is reported as mounted.
		// This indicates the initial kernel mount is complete, and gcsfuse is ready to proceed.
		// With this approach, NodePublishVolume will still report an error if gcsfuse itself fails.
		code, err := checkGcsFuseErr(isInitContainer, pod, targetPath)
		if code != codes.OK {
			if code == codes.Canceled {
				klog.V(4).Infof("NodePublishVolume on volume %q to target path %q is not needed because the gcsfuse has terminated.", args.bucketName, targetPath)

				return &csi.NodePublishVolumeResponse{}, nil
			}

			return nil, status.Error(code, err.Error())
		}

		// Check if there is any error from the sidecar container
		cs, err := getSidecarContainerStatus(isInitContainer, pod)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		code, err = checkContainerStatusErr(cs)
		if code != codes.OK {
			return nil, status.Error(code, err.Error())
		}

		// TODO: Check if the socket listener timed out

		// Restart monitoring goroutine if the driver restarts for existing mounts.
		if podUID != "" && volumeName != "" && emptyDirBasePath != "" {
			s.startGcsFuseKernelParamsMonitoring(targetPath, emptyDirBasePath, podUID, volumeName, gcsFuseSidecarImage, args.bucketName, vs)
		}
		s.enableHWgroIfApplicable(node, gcsFuseSidecarImage, args.disableHWGRO)

		klog.V(4).Infof("NodePublishVolume succeeded on volume %q to target path %q, mount already exists.", args.bucketName, targetPath)

		return &csi.NodePublishVolumeResponse{}, nil
	}

	// Only pass mountOptions flags for defaulting if mounter pod container is managed and satisfies min version requirement
	if emptyDirBasePath != "" {
		if err := s.populateDriverFlagsForDefaulting(node, gcsFuseSidecarImage, filepath.Dir(emptyDirBasePath)); err != nil {
			return nil, status.Error(symlinkOrInternalCode(err), err.Error())
		}
	}

	// Unlike other features, we'll assume multi NIC can be used unless we know for certain we have a version mismatch.
	canUseMultiNIC := !util.IsManagedSidecarImage(gcsFuseSidecarImage) || util.IsSidecarVersionSupportedForGivenFeature(gcsFuseSidecarImage, MultiNICMinVersion, s.driver.config.AssumeGoodSidecarVersion)
	if err := s.setupMultiNIC(&args, pod, canUseMultiNIC); err != nil {
		return nil, err
	}

	klog.V(4).Infof("NodePublishVolume attempting mkdir for path %q", targetPath)
	if err := os.MkdirAll(targetPath, 0o750); err != nil {
		return nil, status.Errorf(codes.Internal, "mkdir failed for path %q: %v", targetPath, err)
	}

	if profilesEnabled && profile != nil {
		if args.bucketName != "_" && profile.NeedsBucketLocationType(args.fuseMountOptions) {
			if vs != nil && vs.BucketLocationType != "" {
				profile.SetBucketLocationType(vs.BucketLocationType)
			} else {
				// Rate limit the bucket location lookup. It calls remote APIs too, and it never runs on republish calls of a mounted volume.
				// A failed wait aborts the call so that kubelet retries it. A mount without the lookup would not use the Local SSD file cache.
				if err := s.limiter.Wait(ctx); err != nil {
					return nil, status.Errorf(codes.Aborted, "NodePublishVolume request is aborted due to rate limit: %v", err)
				}
				if locationType, err := s.bucketLocationType(ctx, pod, vc, &args, profile.MergeSCMountOptionsOnMissingKeys(args.fuseMountOptions), storageEndpoint); err != nil {
					klog.Warningf("Failed to get bucket location type for bucket %q and Pod %s/%s: %v", args.bucketName, pod.Namespace, pod.Name, err)
				} else {
					profile.SetBucketLocationType(locationType)
					if vs != nil {
						vs.BucketLocationType = locationType
					}
				}
			}
		}
		// Merge the recommended mount options with user's mount options if the profiles feature
		// is enabled. This operation respects the user's mount options if they are duplicated.
		args.fuseMountOptions, err = profile.MergeRecommendedMountOptionsOnMissingKeys(args.fuseMountOptions)
		if err != nil {
			return nil, fmt.Errorf("failed to recommend mount options: %w", err)
		}
	}

	args.fuseMountOptions = s.appendGrpcByDefaultOptions(pod, node, gcsFuseSidecarImage, args.fuseMountOptions)

	// Pass kernel params file flag to GCSFuse iff GCSFuse Kernel Params feature is supported.
	if s.isGcsFuseKernelParamsFeatureSupported(gcsFuseSidecarImage, args.bucketName) {
		// Note: enable-gcsfuse-kernel-params *must* be delimeted with an "=" sign, since it's an internal CSI flag.
		args.fuseMountOptions = joinMountOptions(args.fuseMountOptions, []string{util.EnableGCSFuseKernelParams + "=true"})
	}

	disallowedFlags := s.driver.generateDisallowedFlagsMap(gcsFuseSidecarImage)
	args.fuseMountOptions = removeDisallowedMountOptions(args.fuseMountOptions, disallowedFlags)

	// Pass the universe-aware storage endpoint if the sidecar version supports it.
	if util.IsSidecarVersionSupportedForGivenFeature(gcsFuseSidecarImage, StorageEndpointInternalMinVersion, s.driver.config.AssumeGoodSidecarVersion) {
		args.fuseMountOptions = overrideStorageEndpointInternal(args.fuseMountOptions, storageEndpoint)
	}

	// Start to mount. Pass profiles with auto or non-zero override caches so csi_mounter
	// can split the Pod's stat-cache and LSSD budgets once the sidecar connects.
	if pm, ok := s.mounter.(profileMounter); ok && profilesV2Enabled && profile != nil && profile.NeedsPodCacheTracking() {
		err = pm.MountWithProfile(args.bucketName, targetPath, FuseMountType, args.fuseMountOptions, profile)
	} else {
		err = s.mounter.Mount(args.bucketName, targetPath, FuseMountType, args.fuseMountOptions)
	}
	if err != nil {
		return nil, status.Errorf(symlinkOrInternalCode(err), "failed to mount volume %q to target path %q: %v", args.bucketName, targetPath, err)
	}

	// Enable default NIC GRO/LRO offloads on TPU v6e nodes after a successful mount.
	s.enableHWgroIfApplicable(node, gcsFuseSidecarImage, args.disableHWGRO)

	// Start monitoring goroutine for new mounts.
	if podUID != "" && volumeName != "" && emptyDirBasePath != "" {
		s.startGcsFuseKernelParamsMonitoring(targetPath, emptyDirBasePath, podUID, volumeName, gcsFuseSidecarImage, args.bucketName, vs)
	}
	klog.V(4).Infof("NodePublishVolume succeeded on volume %q to target path %q", args.bucketName, targetPath)

	return &csi.NodePublishVolumeResponse{}, nil
}

// startGcsFuseKernelParamsMonitoring starts a single long lived goroutine to monitor the
// GCSFuse kernel parameters file per mount point if the feature is enabled and supported.
// It uses sync.Once to ensure the monitor is started only once.
func (s *nodeServer) startGcsFuseKernelParamsMonitoring(mountPoint, emptyDirBasePath, podUID, volumeName, gcsFuseContainerImage, bucketName string, vs *util.VolumeState) {
	if vs != nil && s.isGcsFuseKernelParamsFeatureSupported(gcsFuseContainerImage, bucketName) {
		vs.GCSFuseKernelMonitorState.StartKernelParamsFileMonitorOnce.Do(func() {
			ctx, cancel := context.WithCancel(context.Background())
			vs.GCSFuseKernelMonitorState.CancelFunc = cancel
			logPrefix := fmt.Sprintf("Kernel Params Monitor[Pod %v, Volume %v]", podUID, volumeName)

			// Fire kernel params monitoring goroutine.
			go util.MonitorKernelParamsFile(ctx, mountPoint, emptyDirBasePath, logPrefix, GCSFuseKernelParamsFilePollInterval)
		})
	}
}

// isGcsFuseKernelParamsFeatureSupported returns true if the GCSFuse kernel parameters feature is enabled and supported by sidecar/mounter version.
// GCSFuse Kernel Params feature is not applicable for dynamic mounts as a single kernel parameter setting doesn’t apply for different type
// of buckets that a dynamic mount serves. This feature is only applicable for non-dynamic mounts.
func (s *nodeServer) isGcsFuseKernelParamsFeatureSupported(gcsFuseContainerImage, bucketName string) bool {
	return bucketName != "_" &&
		s.driver.config.FeatureOptions != nil &&
		s.driver.config.FeatureOptions.EnableGCSFuseKernelParams &&
		util.IsSidecarVersionSupportedForGivenFeature(gcsFuseContainerImage, GCSFuseKernelParamsMinVersion, s.driver.config.AssumeGoodSidecarVersion)
}

func (s *nodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	// Validate arguments
	targetPath := req.GetTargetPath()
	if len(targetPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeUnpublishVolume target path must be provided")
	}

	// Acquire a lock on the target path instead of volumeID, since we do not want to serialize multiple node unpublish calls on the same volume.
	if acquired := s.volumeLocks.TryAcquire(targetPath); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, targetPath)
	}
	defer s.volumeLocks.Release(targetPath)

	// Unregister metrics collector.
	// It is idempotent to unregister the same collector.
	if s.driver.config.MetricsManager != nil {
		podUID, volumeName, err := util.ParsePodIDVolumeFromTargetpath(targetPath)
		if err != nil {
			klog.Warningf("Failed to parse pod ID and volume name from target path %q: %v.", targetPath, err)
		} else {
			s.driver.config.MetricsManager.UnregisterMetricsCollector(targetPath, s.driver.config.NodeID, podUID, volumeName)
		}
	}

	// Stop GCSFuse Kernel Params monitoring.
	if vs, ok := s.volumeStateStore.Load(targetPath); ok && vs != nil {
		if vs.GCSFuseKernelMonitorState.CancelFunc != nil {
			vs.GCSFuseKernelMonitorState.CancelFunc()
		}
		s.volumeStateStore.Delete(targetPath)
	}

	if c, ok := s.mounter.(interface{ CleanupSocket(string) }); ok {
		c.CleanupSocket(targetPath)
	}

	// Check if the target path is already mounted
	if mounted, err := s.isDirMounted(targetPath); mounted || err != nil {
		if err != nil {
			klog.Errorf("failed to check if path %q is already mounted: %v", targetPath, err)
		}
		// Force unmount the target path
		// Try to do force unmount firstly because if the file descriptor was not closed,
		// mount.CleanupMountPoint() call will hang.
		forceUnmounter, ok := s.mounter.(mount.MounterForceUnmounter)
		if ok {
			if err = s.unmountWithRetry(ctx, targetPath, forceUnmountRetryTimeout, forceUnmountRetrySteps, func() error {
				return forceUnmounter.UnmountWithForce(targetPath, UmountTimeout)
			}); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to force unmount target path %q: %v", targetPath, err)
			}
		} else {
			klog.Warningf("failed to cast the mounter to a forceUnmounter, proceed with the default mounter Unmount")
			if err = s.unmountWithRetry(ctx, targetPath, standardUnmountRetryTimeout, standardUnmountRetrySteps, func() error {
				return s.mounter.Unmount(targetPath)
			}); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to unmount target path %q: %v", targetPath, err)
			}
		}
	}

	// Cleanup the mount point
	if err := mount.CleanupMountPoint(targetPath, s.mounter, false /* bind mount */); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to cleanup the mount point %q: %v", targetPath, err)
	}

	klog.V(4).Infof("NodeUnpublishVolume succeeded on target path %q", targetPath)

	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// isDirMounted checks if the path is already a mount point.
func (s *nodeServer) isDirMounted(targetPath string) (bool, error) {
	mps, err := s.mounter.List()
	if err != nil {
		return false, err
	}
	for _, m := range mps {
		if m.Path == targetPath {
			return true, nil
		}
	}

	return false, nil
}

// unmountWithRetry retries the unmount operation using exponential backoff.
// It uses a child context with a timeout to limit the total retry duration,
// in addition to being limited to the defined number of steps.
//
// If the OS unmount system call itself hangs, this function will block
// on the hung call. It won't be able to interrupt the hung call until the Kubelet cancels the parent
// context (NodeUnpublishVolume context) and retries the entire operation.
func (s *nodeServer) unmountWithRetry(ctx context.Context, targetPath string, timeout time.Duration, steps int, unmountFn func() error) error {
	var lastErr error
	childCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	backoff := wait.Backoff{
		Duration: unmountRetryInterval,
		Factor:   unmountRetryBackoffFactor,
		Jitter:   unmountRetryJitter,
		Steps:    steps,
	}

	pollErr := wait.ExponentialBackoffWithContext(childCtx, backoff, func(ctx context.Context) (bool, error) {
		lastErr = unmountFn()
		if lastErr == nil {
			return true, nil
		}
		klog.Warningf("Retrying failed unmount of %q: %v", targetPath, lastErr)
		return false, nil
	})

	if pollErr != nil {
		if lastErr != nil {
			return lastErr
		}
		return pollErr
	}
	return nil
}

// setupMultiNIC updates args with options for multi NIC configuration.
func (s *nodeServer) setupMultiNIC(args *requestArgs, pod *corev1.Pod, sidecarSupport bool) error {
	if args.multiNICIndex < 0 {
		klog.V(4).Infof("No multi NIC to configure")
		return nil
	}

	if !sidecarSupport {
		// Error rather than silently ignore to avoid difficult performance regressions.
		s.driver.RecordEventf(pod, corev1.EventTypeWarning, "MultiNICError", "multi NIC not supported by gcs fuse sidecar version")
		return fmt.Errorf("multi NIC request, but not supported by gcs fuse sidecar version")
	}

	device, message, err := GetDeviceForNumaNode(s.nwMgr, args.multiNICIndex)
	if err != nil {
		s.driver.RecordEventf(pod, corev1.EventTypeWarning, "MultiNICIgnored", "No device found for numa index %d, ignoring multi-NIC (%s): %v", args.multiNICIndex, message, err)
		klog.Errorf("No device found for numa index %d, ignoring: %s %v", args.multiNICIndex, message, err)
		return nil // just ignore rather than block mount
	}
	klog.V(4).Infof("Multi NIC %d chose %s: %s", args.multiNICIndex, device, message)
	source, err := AddSourceRouteForDevice(s.nwMgr, device)
	if err != nil {
		s.driver.RecordEventf(pod, corev1.EventTypeWarning, "MultiNICIgnored", "Not able to add source route, ignoring multi-NIC: %v", err)
		klog.Errorf("Not able to add source route. Will ignore multi-nic configuration: %v", err)
		return nil
	}

	args.fuseMountOptions = joinMountOptions(args.fuseMountOptions, []string{
		fmt.Sprintf("%s=%s", LocalSocketAddressArg, source),
		fmt.Sprintf("%s=%d", util.GCSFuseNumaNodeArg, args.multiNICIndex),
	})

	return nil
}

// prepareStorageService prepares the GCS Storage Service using the Kubernetes Service Account from VolumeContext.
func (s *nodeServer) prepareStorageService(ctx context.Context, vc map[string]string, customEndpoint string) (storage.Service, error) {
	ts := s.driver.config.TokenManager.GetTokenSourceFromK8sServiceAccount(vc[VolumeContextKeyPodNamespace], vc[VolumeContextKeyServiceAccountName], vc[VolumeContextKeyServiceAccountToken], "" /*audience*/, false)
	storageService, err := s.storageServiceManager.SetupService(ctx, ts, customEndpoint)
	if err != nil {
		return nil, fmt.Errorf("storage service manager failed to setup service: %w", err)
	}

	return storageService, nil
}

// bucketLocationType looks up the bucket's location type without initial token polling.
func (s *nodeServer) bucketLocationType(ctx context.Context, pod *corev1.Pod, vc map[string]string, args *requestArgs, mountOptions []string, storageEndpoint string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, bucketLocationTimeout)
	defer cancel()
	withoutAuth := isAnonymousAccess(mountOptions)
	var ts oauth2.TokenSource
	if !withoutAuth {
		ts = s.bucketLocationTokenSource(pod, vc, args)
	}
	storageService, err := s.storageServiceManager.SetupStorageControlService(ctx, ts, storageEndpoint, withoutAuth)
	if err != nil {
		return "", err
	}
	defer storageService.Close()
	return storageService.BucketLocationType(ctx, &storage.ServiceBucket{
		Name:   args.bucketName,
		Prefix: onlyDirPrefix(mountOptions),
	})
}

// bucketLocationTokenSource returns the Pod KSA token source, or nil to use default credentials
// when Workload Identity is not used for the Pod.
func (s *nodeServer) bucketLocationTokenSource(pod *corev1.Pod, vc map[string]string, args *requestArgs) oauth2.TokenSource {
	if s.driver.config.TokenManager == nil || s.driver.config.TokenManager.GetIdentityPool() == "" || s.driver.config.TokenManager.GetIdentityProvider() == "" {
		return nil
	}
	userSpecifiedIDP := args.userSpecifiedIdentityProvider
	if userSpecifiedIDP == "" {
		userSpecifiedIDP = vc[util.TokenServerIdentityProviderConst]
	}
	audience := ""
	if pod != nil && pod.Spec.HostNetwork {
		if !s.shouldPopulateIdentityProvider(pod, args.optInHostnetworkKSA, userSpecifiedIDP != "") {
			return nil
		}
		if userSpecifiedIDP != "" {
			if util.IsGKEIdentityProvider(userSpecifiedIDP) {
				audience = fmt.Sprintf("identitynamespace:%s:%s", s.driver.config.TokenManager.GetIdentityPool(), userSpecifiedIDP)
			} else {
				audience = userSpecifiedIDP
			}
		}
	}
	return s.driver.config.TokenManager.GetTokenSourceFromK8sServiceAccount(vc[VolumeContextKeyPodNamespace], vc[VolumeContextKeyServiceAccountName], vc[VolumeContextKeyServiceAccountToken], audience, false)
}

func (s *nodeServer) shouldPopulateIdentityProvider(pod *corev1.Pod, optInHnwKSA bool, userInput bool) bool {
	if !optInHnwKSA {
		return false
	}

	if !pod.Spec.HostNetwork {
		return false
	}

	tokenVolumeInjected := false
	for _, vol := range pod.Spec.Volumes {
		if vol.Name == webhook.SidecarContainerSATokenVolumeName {
			klog.V(6).Infof("Service Account Token Injection feature is turned on from webhook")

			tokenVolumeInjected = true

			break
		}
	}
	var sidecarVersionSupported bool

	for _, container := range pod.Spec.InitContainers {
		if container.Name == webhook.GcsFuseSidecarName {
			sidecarVersionSupported = util.IsSidecarVersionSupportedForGivenFeature(container.Image, TokenServerSidecarMinVersion, s.driver.config.AssumeGoodSidecarVersion)

			break
		}
	}
	for _, container := range pod.Spec.Containers {
		if strings.HasPrefix(container.Name, util.MounterPodNamePrefix) {
			sidecarVersionSupported = util.IsSidecarVersionSupportedForGivenFeature(container.Image, TokenServerSidecarMinVersion, s.driver.config.AssumeGoodSidecarVersion)

			break
		}
	}

	return tokenVolumeInjected && (sidecarVersionSupported || userInput)
}

// populateTokenAndBucketAccessCheckOptions populates fuseMountOptions with token server identity provider
// for host network workloads and bucket access check parameters for both sidecar and shared mount modes.
func (s *nodeServer) populateTokenAndBucketAccessCheckOptions(pod *corev1.Pod, image string, vc map[string]string, args *requestArgs, podNamespace, serviceAccountName string) {
	sidecarCheckVal := getInternalMountOptionValue(args.fuseMountOptions, util.EnableSidecarBucketAccessCheckConst)
	userExplicitlyEnabled := sidecarCheckVal == util.TrueStr
	userExplicitlyDisabled := sidecarCheckVal == util.FalseStr
	enableBucketAccessCheckForVersion := util.IsSidecarVersionSupportedForGivenFeature(image, SidecarBucketAccessCheckMinVersion, s.driver.config.AssumeGoodSidecarVersion) &&
		(userExplicitlyEnabled || (s.driver.config.EnableSidecarBucketAccessCheck && !userExplicitlyDisabled))
	identityProvider := ""
	userSpecifiedIDP := args.userSpecifiedIdentityProvider
	if userSpecifiedIDP == "" {
		userSpecifiedIDP = vc[util.TokenServerIdentityProviderConst]
	}
	if s.shouldPopulateIdentityProvider(pod, args.optInHostnetworkKSA, userSpecifiedIDP != "") {
		if userSpecifiedIDP != "" {
			identityProvider = userSpecifiedIDP
		} else {
			identityProvider = s.driver.config.TokenManager.GetIdentityProvider()
		}
		klog.V(6).Infof("Populating identity provider %q in mount options", identityProvider)
		args.fuseMountOptions = joinMountOptions(args.fuseMountOptions, []string{util.OptInHnw + "=true", util.TokenServerIdentityProviderConst + "=" + identityProvider})
	} else if enableBucketAccessCheckForVersion && !userExplicitlyEnabled {
		// Enable sidecar bucket access check only for Workload Identity workloads. This feature consumes additional quota for Host Network pods as we do not have token caching.
		args.fuseMountOptions = joinMountOptions(args.fuseMountOptions, []string{util.EnableSidecarBucketAccessCheckConst + "=true"})
	}

	if enableBucketAccessCheckForVersion {
		if identityProvider == "" {
			identityProvider = s.driver.config.TokenManager.GetIdentityProvider()
			args.fuseMountOptions = joinMountOptions(args.fuseMountOptions, []string{util.TokenServerIdentityProviderConst + "=" + identityProvider})
		}
		klog.Infof("Got identity provider %s", identityProvider)

		identityPool := s.driver.config.TokenManager.GetIdentityPool()
		args.fuseMountOptions = joinMountOptions(args.fuseMountOptions, []string{
			util.PodNamespaceConst + "=" + podNamespace,
			util.ServiceAccountNameConst + "=" + serviceAccountName,
			util.TokenServerIdentityPoolConst + "=" + identityPool})
	}
}

// appendCloudProfilerOptions evaluates and appends enable-cloud-profiler-for-sidecar, pod-name, and pod-uid
// mount options if enabled in driver options and supported by the container image.
func (s *nodeServer) appendCloudProfilerOptions(mounterImage string, enableCloudProfiler bool, podName string, podUID string, mountOptions []string) []string {
	if !enableCloudProfiler || !util.IsSidecarVersionSupportedForGivenFeature(mounterImage, SidecarCloudProfilerMinVersion, s.driver.config.AssumeGoodSidecarVersion) {
		return mountOptions
	}
	if podName == "" {
		klog.Warning("Pod name is empty, skipping cloud profiler mount options")
		return mountOptions
	}
	if podUID == "" {
		klog.Warning("Pod UID is empty, skipping cloud profiler mount options")
		return mountOptions
	}
	return joinMountOptions(mountOptions, []string{
		util.EnableCloudProfilerForSidecarConst + "=true",
		util.PodNameConst + "=" + podName,
		util.PodUIDConst + "=" + podUID,
	})
}

// appendAutoGoMemLimitOptions evaluates and appends enable-auto-gomemlimit and auto-gomemlimit-ratio
// mount options if supported by the container image and enabled in driver options, unless explicitly overridden.
func (s *nodeServer) appendAutoGoMemLimitOptions(mounterImage string, mountOptions []string) []string {
	// Check if the user explicitly provided GOMEMLIMIT flags in their
	// volume's mountOptions.
	userProvidedAutoMemLimit := false
	userProvidedRatio := false
	for _, opt := range mountOptions {
		if opt == util.EnableAutoGoMemLimitConst || strings.HasPrefix(opt, util.EnableAutoGoMemLimitConst+"=") {
			userProvidedAutoMemLimit = true
		}
		if strings.HasPrefix(opt, util.AutoGoMemLimitRatioConst+"=") {
			userProvidedRatio = true
		}
	}

	// Inject driver defaults if the sidecar supports the GOMEMLIMIT feature.
	// We evaluate the ratio independently so users who manually opt-in via
	// mountOptions without specifying a ratio still receive the driver's
	// default.
	if util.IsSidecarVersionSupportedForGivenFeature(mounterImage, SidecarAutoGoMemLimitMinVersion, s.driver.config.AssumeGoodSidecarVersion) {
		var extraOpts []string
		enableAutoGoMemLimit := s.driver.config.FeatureOptions != nil && s.driver.config.FeatureOptions.GoMemLimitOptions != nil && s.driver.config.FeatureOptions.GoMemLimitOptions.EnableAutoGoMemLimit
		if enableAutoGoMemLimit && !userProvidedAutoMemLimit {
			extraOpts = append(extraOpts, util.EnableAutoGoMemLimitConst+"=true")
		}
		// We check this to prevent injecting the ratio and adding unnecessary
		// noise to the mount options when the feature is completely disabled.
		sidecarFeatureWillBeEnabled := enableAutoGoMemLimit || userProvidedAutoMemLimit
		if !userProvidedRatio && sidecarFeatureWillBeEnabled && s.driver.config.FeatureOptions != nil && s.driver.config.FeatureOptions.GoMemLimitOptions != nil {
			autoGoMemLimitRatio := s.driver.config.FeatureOptions.GoMemLimitOptions.AutoGoMemLimitRatio
			extraOpts = append(extraOpts, util.AutoGoMemLimitRatioConst+"="+strconv.FormatFloat(autoGoMemLimitRatio, 'f', -1, 64))
		}

		if len(extraOpts) > 0 {
			return joinMountOptions(mountOptions, extraOpts)
		}
	}
	return mountOptions
}

// appendGrpcByDefaultOptions evaluates and appends the enable-grpc-by-default
// mount option when supported by the sidecar container image, unless already
// specified in mountOptions:
//   - If the node does not support gRPC by default (e.g., TPU v6e node running an
//     unsupported GKE nodepool version, or missing machine-type label), or if the pod
//     runs non-native Istio (istio-init after gke-gcsfuse-sidecar) without the required
//     DirectPath outbound exclusions, it appends enable-grpc-by-default=false so GCSFuse
//     uses HTTP/1.
//   - If EnableGrpcByDefault is true in driver options (e.g., new GKE clusters),
//     it appends enable-grpc-by-default=true so GCSFuse uses gRPC across all VM types.
//   - Otherwise (existing or OSS cluster with EnableGrpcByDefault=false on a supported node
//     and pod), it returns mount options unmodified so GCSFuse applies its machine-type
//     optimization.
func (s *nodeServer) appendGrpcByDefaultOptions(pod *corev1.Pod, node *corev1.Node, mounterImage string, mountOptions []string) []string {
	if s.driver.config.FeatureOptions == nil ||
		!util.IsSidecarVersionSupportedForGivenFeature(mounterImage, SidecarGrpcByDefaultMinVersion, s.driver.config.AssumeGoodSidecarVersion) {
		return mountOptions
	}
	for _, opt := range mountOptions {
		if opt == util.EnableGrpcByDefaultConst || strings.HasPrefix(opt, util.EnableGrpcByDefaultConst+"=") {
			return mountOptions
		}
	}
	// Unsupported ct6e-* node (or missing machine-type label) or non-native Istio pod missing DirectPath exclusions
	// on any cluster (new, existing, or OSS) -> pass enable-grpc-by-default=false
	if !s.isNodeSupportedForGrpcByDefault(node) || !isPodSupportedForGrpcByDefault(pod, node) {
		return joinMountOptions(mountOptions, []string{util.EnableGrpcByDefaultConst + "=false"})
	}
	// Supported node and pod on a new cluster (--enable-grpc-by-default=true) -> pass enable-grpc-by-default=true
	if s.driver.config.FeatureOptions.EnableGrpcByDefault {
		return joinMountOptions(mountOptions, []string{util.EnableGrpcByDefaultConst + "=true"})
	}
	// Supported node and pod on an existing or OSS cluster (--enable-grpc-by-default=false) -> leave unset so GCSFuse runs machine optimization
	return mountOptions
}

// isPodSupportedForGrpcByDefault returns false if istio-init runs after gke-gcsfuse-sidecar in the pod's
// init containers (Istio with neither native sidecars nor Istio CNI) and the pod does not exclude port 443
// and the applicable DirectPath IP ranges (exact or wider containing CIDRs) from Istio redirection. In that
// order gcsfuse verifies DirectPath before istio-init installs its iptables rules, so DirectPath traffic is
// only intercepted after the mount has succeeded. On IPv4-only pods, istio-init installs no ip6tables rules,
// so only the IPv4 ranges are required; otherwise (dual-stack, IPv6, host-network, or unknown node CIDRs)
// it fails closed and requires the IPv6 range as well. It also fails closed (returns false) if the pod is nil.
func isPodSupportedForGrpcByDefault(pod *corev1.Pod, node *corev1.Node) bool {
	if pod == nil {
		return false
	}
	sidecarIdx := -1
	istioInitIdx := -1
	for i, c := range pod.Spec.InitContainers {
		switch c.Name {
		case webhook.GcsFuseSidecarName:
			sidecarIdx = i
		case istioInitContainerName:
			istioInitIdx = i
		}
	}
	// The exclusions only matter if both are init containers and istio-init runs after gke-gcsfuse-sidecar.
	if sidecarIdx < 0 || istioInitIdx < sidecarIdx {
		return true
	}

	requiredRanges := directPathDualStackExcludeRanges
	if isIPv4OnlyPod(pod, node) {
		requiredRanges = directPathIPv4ExcludeRanges
	}

	if excludesDirectPathHTTPSPort(pod.Annotations[istioExcludeOutboundPortsAnnotation]) &&
		excludesAllCIDRs(pod.Annotations[istioExcludeOutboundIPRangesAnnotation], requiredRanges) {
		return true
	}

	klog.Warningf("Disabling enable-grpc-by-default for pod %s/%s: %s runs after %s and the pod does not set %s containing %q and %s covering %v",
		pod.Namespace, pod.Name, istioInitContainerName, webhook.GcsFuseSidecarName,
		istioExcludeOutboundPortsAnnotation, directPathHTTPSPort,
		istioExcludeOutboundIPRangesAnnotation, requiredRanges)
	return false
}

// isIPv4OnlyPod reports whether pod can only receive IPv4 pod addresses, in which case istio-init leaves
// ENABLE_INBOUND_IPV6=false and installs no ip6tables rules. It fails closed (returns false) for host-network
// pods or when the node's pod CIDRs are unavailable or unparseable.
//
// The answer is inferred from the node's pod CIDRs, because the pod has no IP addresses yet when its volumes
// are mounted. That matches GKE's default networking. A CNI with its own IPAM that hands out IPv6 pod addresses
// while the node lists only IPv4 pod CIDRs is not detected, and the IPv6 range is then not required for the pod.
func isIPv4OnlyPod(pod *corev1.Pod, node *corev1.Node) bool {
	if pod == nil || pod.Spec.HostNetwork || node == nil {
		return false
	}
	cidrs := node.Spec.PodCIDRs
	if len(cidrs) == 0 && node.Spec.PodCIDR != "" {
		cidrs = []string{node.Spec.PodCIDR}
	}
	if len(cidrs) == 0 {
		return false
	}
	for _, cidr := range cidrs {
		p, err := netip.ParsePrefix(cidr)
		if err != nil || !p.Addr().Is4() {
			return false
		}
	}

	return true
}

// excludesDirectPathHTTPSPort reports whether the comma-separated port list contains port 443.
func excludesDirectPathHTTPSPort(ports string) bool {
	if ports == "" {
		return false
	}
	for _, entry := range strings.Split(ports, ",") {
		if strings.TrimSpace(entry) == directPathHTTPSPort {
			return true
		}
	}

	return false
}

// excludesAllCIDRs reports whether every prefix in required is covered by at least one valid CIDR
// in the comma-separated list (an exact match or a wider containing prefix).
func excludesAllCIDRs(cidrList string, required []netip.Prefix) bool {
	if cidrList == "" {
		return len(required) == 0
	}
	parts := strings.Split(cidrList, ",")
	excluded := make([]netip.Prefix, 0, len(parts))
	for _, entry := range parts {
		p, err := netip.ParsePrefix(strings.TrimSpace(entry))
		if err != nil {
			continue
		}
		excluded = append(excluded, p)
	}
	for _, want := range required {
		if !cidrSliceCovers(excluded, want) {
			return false
		}
	}

	return true
}

func cidrSliceCovers(excluded []netip.Prefix, want netip.Prefix) bool {
	for _, p := range excluded {
		if p.Bits() <= want.Bits() && p.Contains(want.Addr()) {
			return true
		}
	}

	return false
}

// isNodeSupportedForGrpcByDefault checks if the node's machine type and GKE nodepool version
// support gRPC by default. It fails closed (returns false) if the node is nil or if the node's
// machine-type label ("node.kubernetes.io/instance-type") is missing or empty. On TPU v6e nodes
// (machine type prefix "ct6e-standard-"), it checks that the GKE nodepool version meets the
// minimum supported version per minor release.
func (s *nodeServer) isNodeSupportedForGrpcByDefault(node *corev1.Node) bool {
	if node == nil {
		return false
	}
	machineType := node.Labels[clientset.MachineTypeKey]
	if machineType == "" {
		klog.Warningf("Disabling enable-grpc-by-default on node %q: missing %q label", node.Name, clientset.MachineTypeKey)
		return false
	}
	// Non-TPU v6e machine types do not require a minimum GKE nodepool version check because
	// the gRPC CPU performance regression is specific to TPU v6e's CPU architecture, and the
	// HW-GRO mitigation (which requires COS >= cos-125-19216-395-138 to avoid a kernel bug)
	// is only enabled on TPU v6e nodes.
	if !strings.HasPrefix(machineType, tpuV6eMachineTypePrefix) {
		return true
	}

	kubeletVersion := node.Status.NodeInfo.KubeletVersion
	if !isGKENodePoolVersionSupportedForTPUv6e(kubeletVersion) {
		klog.Infof("Disabling enable-grpc-by-default on node %q (machine type %q): GKE nodepool version %q does not meet minimum required version", node.Name, machineType, kubeletVersion)
		return false
	}
	return true
}

// isGKENodePoolVersionSupportedForTPUv6e returns true if the given kubeletVersion is a valid GKE
// version (carrying a "-gke." prerelease suffix) that meets the minimum GKE nodepool version
// required to enable gRPC by default on TPU v6e nodes:
//   - 1.34: >= 1.34.9-gke.1287000
//   - 1.35: >= 1.35.6-gke.1258000
//   - 1.36: >= 1.36.0-gke.4681000
//   - 1.37: >= 1.37.1-gke.1552000
//   - 1.38+: all GKE versions supported
func isGKENodePoolVersionSupportedForTPUv6e(kubeletVersion string) bool {
	v := strings.TrimSpace(kubeletVersion)
	if v == "" {
		return false
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if !semver.IsValid(v) || !strings.HasPrefix(semver.Prerelease(v), gkePrereleasePrefix) {
		return false
	}
	majorMinor := semver.MajorMinor(v)
	if minVer, ok := minGKEVersionByMinorForTPUv6e[majorMinor]; ok {
		return semver.Compare(v, minVer) >= 0
	}
	return semver.Compare(majorMinor, "v1.38") >= 0
}

func gcsFuseSidecarContainerImage(pod *corev1.Pod) string {
	for _, container := range pod.Spec.InitContainers {
		if container.Name == webhook.GcsFuseSidecarName {
			return container.Image
		}
	}
	for _, container := range pod.Spec.Containers {
		if container.Name == webhook.GcsFuseSidecarName {
			return container.Image
		}
	}
	return ""
}

// countGcsFuseVolumes returns the number of GCSFuse CSI Ephemeral volumes or
// PersistentVolumeClaims in the given Pod spec. We intentionally do not
// check to see if the PVC is a GCSFuseCSI PVC because that requires additional
// API calls or a PVC informer which previously made the node driver OOM.
// We may end up counting some non-GCSFuse volumes, but that is acceptable
// since this is only used to determine whether to enable metrics collection
// on a given pod.
// TODO(amacaskill): Make sure the PVC is a GCSFuseCSI PVC, without
// causing an OOM in the node driver at scale.
func (s *nodeServer) countGcsFuseVolumes(pod *corev1.Pod) (int, error) {
	gcsFuseVolumeCount := 0

	if pod.Spec.Volumes == nil {
		return gcsFuseVolumeCount, nil
	}

	for _, v := range pod.Spec.Volumes {
		// Count ephemeral gcsfuse volumes
		if v.CSI != nil && v.CSI.Driver == s.driver.config.Name {
			gcsFuseVolumeCount++
			continue
		}

		if v.PersistentVolumeClaim != nil {
			gcsFuseVolumeCount++
			continue
		}
	}

	return gcsFuseVolumeCount, nil
}

func (s *nodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	// Validate arguments.
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume Request cannot be nil")
	}
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume Volume ID must be provided")
	}
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume Volume capability must be provided")
	}
	if err := s.driver.validateVolumeCapabilities([]*csi.VolumeCapability{req.GetVolumeCapability()}); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	stagingPath := req.GetStagingTargetPath()
	if len(stagingPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolume Staging Target Path must be provided")
	}
	// Skip NodeStageVolume for sidecar mounted volumes.
	if !s.driver.sharedMount(req.GetVolumeContext()) {
		return &csi.NodeStageVolumeResponse{}, nil
	}
	publishContext := req.GetPublishContext()
	if publishContext == nil {
		return nil, status.Error(codes.InvalidArgument, "publishContext must be provided")
	}

	podName, ok := publishContext[PublishContextKeyMounterPodName]
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "publishContext must contain mounter pod name")
	}
	if podName == "" {
		return nil, status.Error(codes.InvalidArgument, "mounter pod name in publishContext cannot be empty")
	}

	podNamespace, ok := publishContext[PublishContextKeyMounterPodNamespace]
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "publishContext must contain mounter pod namespace")
	}
	if podNamespace == "" {
		return nil, status.Error(codes.InvalidArgument, "mounter pod namespace in publishContext cannot be empty")
	}

	// Acquire a lock on the staging path.
	if acquired := s.volumeLocks.TryAcquire(stagingPath); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, stagingPath)
	}
	defer s.volumeLocks.Release(stagingPath)

	resp, err := s.executeNodeStageVolume(ctx, req)

	if err != nil {
		klog.Errorf("NodeStageVolume failed on staging path %q for volume %q: %v, cleaning up", stagingPath, volumeID, err)
		if cleanupErr := s.cleanupStagingPath(stagingPath); cleanupErr != nil {
			klog.Errorf("Failed to clean up staging path %q for volume %q, err: %v", stagingPath, volumeID, cleanupErr)
		}
	}

	return resp, err
}

func (s *nodeServer) executeNodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	if s.driver.config.FeatureOptions == nil ||
		s.driver.config.FeatureOptions.SharedMountOptions == nil ||
		s.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath == nil {
		return nil, status.Errorf(codes.Internal, "shared mount options are not fully configured")
	}

	stagingPath := req.GetStagingTargetPath()

	// Validate staging path and mounter pod information from the request.
	publishContext := req.GetPublishContext()
	podName := publishContext[PublishContextKeyMounterPodName]
	podNamespace := publishContext[PublishContextKeyMounterPodNamespace]

	klog.Infof("Executing NodeStageVolume. Mounter pod: %s/%s, node: %q, volume: %q, staging path: %q", podNamespace, podName, s.driver.config.NodeID, req.GetVolumeId(), stagingPath)

	// Verify mounter pod exists.
	pod, err := s.k8sClients.GetPodWithFallback(podNamespace, podName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.FailedPrecondition, "mounter pod %s/%s expected to exist but was not found", podNamespace, podName)
		}
		return nil, status.Errorf(codes.Internal, "failed to get mounter pod %s/%s: %v", podNamespace, podName, err)
	}
	if pod == nil {
		return nil, status.Errorf(codes.Internal, "mounter pod %s/%s can't be nil", podNamespace, podName)
	}

	node, err := s.k8sClients.GetNode(s.driver.config.NodeID)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "failed to get node: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "failed to get node: %v", err)
	}
	if err := s.checkWINodeLabel(node, pod.Spec.HostNetwork); err != nil {
		return nil, err
	}

	volumeID := req.GetVolumeId()
	vc := req.GetVolumeContext()
	pvName := vc[util.VolumeContextKeyPVName]
	if pvName == "" {
		return nil, status.Errorf(codes.Internal, "PV name not found in VolumeContext (key %q)", util.VolumeContextKeyPVName)
	}

	// Validate the bucket name before building profile config so malformed
	// bucket names fail fast with InvalidArgument instead of hitting an Internal
	// error from missing profile scan annotations.
	if _, err := extractAndValidateBucketName(volumeID, vc); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to parse request arguments: %v", err)
	}

	// Build profile config and merge recommended mount options if storage profiles are enabled.
	profilesEnabled := s.driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled
	var profile *profiles.ProfileConfig
	if profilesEnabled {
		klog.V(4).Infof("NodeStageVolume gcsfuse profiles feature is enabled for mounter pod %s/%s", podNamespace, podName)
		profile, err = profiles.BuildProfileConfig(&profiles.BuildProfileConfigParams{
			VolumeName:          pvName,
			Clientset:           s.k8sClients,
			ContainerName:       util.MounterPodNamePrefix,
			VolumeAttributeKeys: transformKeysToSet(volumeAttributesToMountOptionsMapping),
			NodeName:            s.driver.config.NodeID,
			Pod:                 pod,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to build profile config: %w", err)
		}
		if profile != nil {
			// Merge profile VolumeAttributes into the VolumeContext, respecting pre-existing keys.
			vc = profile.MergeVolumeAttributesOnRecommendedMissingKeys(vc)
		}
	}

	// Validate arguments
	args, err := parseRequestArguments(volumeID, false /* readOnly */, req.GetVolumeCapability(), vc)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to parse request arguments: %v", err)
	}

	if profile != nil {
		args.fuseMountOptions, err = profile.MergeRecommendedMountOptionsOnMissingKeys(args.fuseMountOptions)
		if err != nil {
			return nil, fmt.Errorf("failed to recommend mount options: %w", err)
		}
	}

	podImage, err := mounterPodImage(pod)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get image of mounter pod %s/%s: %v", podNamespace, podName, err)
	}

	s.populateTokenAndBucketAccessCheckOptions(pod, podImage, vc, &args, podNamespace, pod.Spec.ServiceAccountName)
	args.fuseMountOptions = s.appendCloudProfilerOptions(podImage, args.enableCloudProfilerForSidecar, podName, string(pod.UID), args.fuseMountOptions)
	args.fuseMountOptions = s.appendAutoGoMemLimitOptions(podImage, args.fuseMountOptions)

	podUID := string(pod.UID)
	emptyDirBasePath := s.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath(podUID)

	// Check if the staging path is already mounted.
	mounted, err := s.isDirMounted(stagingPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to check if path %q is already mounted: %v", stagingPath, err)
	}

	if mounted {
		s.enableHWgroIfApplicable(node, podImage, args.disableHWGRO)
		klog.Infof("NodeStageVolume succeeded on staging path %q for volume %q, mount already exists.", stagingPath, req.GetVolumeId())
		return &csi.NodeStageVolumeResponse{}, nil
	}

	args.fuseMountOptions = s.appendGrpcByDefaultOptions(pod, node, podImage, args.fuseMountOptions)

	// Unlike other features, we'll assume multi NIC can be used unless we know for certain we have a version mismatch.
	canUseMultiNIC := !util.IsManagedSidecarImage(podImage) || util.IsSidecarVersionSupportedForGivenFeature(podImage, MultiNICMinVersion, s.driver.config.AssumeGoodSidecarVersion)
	if err := s.setupMultiNIC(&args, pod, canUseMultiNIC); err != nil {
		return nil, err
	}

	// Pass kernel params file flag to GCSFuse iff GCSFuse Kernel Params feature is supported.
	if s.isGcsFuseKernelParamsFeatureSupported(podImage, args.bucketName) {
		args.fuseMountOptions = joinMountOptions(args.fuseMountOptions, []string{util.EnableGCSFuseKernelParams + "=true"})
	}

	disallowedFlags := s.driver.generateDisallowedFlagsMap(podImage)
	args.fuseMountOptions = removeDisallowedMountOptions(args.fuseMountOptions, disallowedFlags)

	// Make the staging path.
	klog.Infof("NodeStageVolume attempting mkdir for staging path %q", stagingPath)
	if err := os.MkdirAll(stagingPath, 0750); err != nil {
		return nil, status.Errorf(codes.Internal, "mkdir failed for path %q: %v", stagingPath, err)
	}

	// Only pass mountOptions flags for defaulting if mounter pod container is managed and satisfies min version requirement
	if err := s.populateDriverFlagsForDefaulting(node, podImage, emptyDirBasePath); err != nil {
		return nil, status.Error(symlinkOrInternalCode(err), err.Error())
	}

	// Wait for the mounter pod grpc server to be ready.
	if err := waitForMounterServer(ctx, s.k8sClients, podNamespace, podName, podUID, s.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath); err != nil {
		return nil, err
	}

	// Prepare mount options specifically for shared node mount architecture before sending to mounter pod.
	gcsfuseMO, sysfsBDI, fuseMaxPagesLimit, err := util.PrepareSharedMountOptions(args.fuseMountOptions)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to prepare mount options: %v", err)
	}

	logPrefix := fmt.Sprintf("[Pod %v, Volume %v, Bucket %v]", podUID, pvName, args.bucketName)
	mountFn := func() error {
		klog.V(4).Infof("%v sending mount request to mounter pod for volume %q", logPrefix, volumeID)
		return s.mountToNode(ctx, podUID, stagingPath, volumeID, gcsfuseMO)
	}

	// Send GRPC to mounter pod to start GCSFuse.
	isKernelReaderEnabled := util.CheckForKernelReader(args.fuseMountOptions)
	shouldMountUsingElevatedFuseMaxPagesLimit := util.FuseMaxMaxPagesUpdateSupported() && fuseMaxPagesLimit > 0 && isKernelReaderEnabled
	if shouldMountUsingElevatedFuseMaxPagesLimit {
		err = util.MountUsingElevatedFuseMaxPagesLimit(fuseMaxPagesLimit, logPrefix, mountFn)
	} else {
		err = mountFn()
	}

	if err != nil {
		klog.Errorf("Failed to mount volume %q to staging path %q: %v", volumeID, stagingPath, err)
		if code, fileErr := checkMounterPodErrorFile(emptyDirBasePath); fileErr != nil {
			return nil, status.Error(code, fileErr.Error())
		}
		cs, csErr := func() (*corev1.ContainerStatus, error) {
			// Re-fetch the mounter pod to get the updated container termination status
			// (e.g. OOMKilled or crash) that occurred during mountToNode.
			mounterPod, getErr := s.k8sClients.GetPod(podNamespace, podName)
			if getErr != nil {
				return nil, fmt.Errorf("failed to get mounter pod %s/%s: %w", podNamespace, podName, getErr)
			}
			if mounterPod == nil {
				return nil, fmt.Errorf("mounter pod %s/%s cannot be nil", podNamespace, podName)
			}
			return getMounterPodContainerStatus(mounterPod)
		}()
		if csErr != nil {
			klog.Warningf("Failed to inspect mounter pod container status: %v", csErr)
		} else if code, cErr := checkContainerStatusErr(cs); code != codes.OK {
			return nil, status.Error(code, cErr.Error())
		}
		return nil, err
	}

	// Enable default NIC GRO/LRO offloads on TPU v6e nodes after a successful shared mount.
	s.enableHWgroIfApplicable(node, podImage, args.disableHWGRO)

	util.ApplySysfsConfig(stagingPath, sysfsBDI, args.fuseMountOptions, logPrefix)

	klog.Infof("Mounter pod %s/%s is running and staging path %s is mounted", podNamespace, podName, stagingPath)

	klog.Infof("NodeStageVolume succeeded on staging path %q for volume %q", stagingPath, req.GetVolumeId())
	return &csi.NodeStageVolumeResponse{}, nil
}

// mountToNode connects to the mounter server, at which point it initializes the GCSFuse process.
func (s *nodeServer) mountToNode(ctx context.Context, podUID, stagingPath, volumeID string, mountOptions []string) error {
	if s.driver.config.FeatureOptions == nil || s.driver.config.FeatureOptions.SharedMountOptions == nil {
		return status.Errorf(codes.Internal, "shared mount options are not fully configured")
	}

	if s.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath == nil {
		return status.Errorf(codes.Internal, "empty dir base path must be provided for shared mount")
	}
	emptyDirBasePath := s.driver.config.FeatureOptions.SharedMountOptions.EmptyDirBasePath(podUID)
	socketFile := filepath.Join(emptyDirBasePath, MounterPodSocketFile)

	// Create a symlink to bypass the 108-character limit for Unix domain sockets
	// when dialing the connection from the Node Server.
	if s.driver.config.FeatureOptions.SharedMountOptions.FuseSocketDir == "" {
		return status.Errorf(codes.Internal, "fuse socket dir must be provided for shared mount")
	}
	symlink := filepath.Join(s.driver.config.FeatureOptions.SharedMountOptions.FuseSocketDir, mounterPodSocketDir, podUID)
	if err := os.MkdirAll(filepath.Dir(symlink), 0750); err != nil {
		return status.Errorf(codes.Internal, "failed to create dir for symlink %q: %v", symlink, err)
	}

	// Clear stale files from a previous mount attempt.
	if err := util.CheckAndDeleteStaleFile(emptyDirBasePath, util.ErrorFileName); err != nil {
		return status.Errorf(symlinkOrInternalCode(err), "failed to check and delete stale error file: %v", err)
	}
	// Clear stale symlink from a previous mount attempt. os.Remove operates on symlinks, so it will not remove the target file if the symlink is stale.
	if err := os.Remove(symlink); err != nil && !os.IsNotExist(err) {
		return status.Errorf(codes.Internal, "failed to remove stale symlink %q: %v", symlink, err)
	}

	if err := os.Symlink(socketFile, symlink); err != nil {
		return status.Errorf(codes.Internal, "failed to create symlink to %q: %v", socketFile, err)
	}
	defer os.Remove(symlink)

	// Connect to the socket using the short symlink path.
	socketPath := fmt.Sprintf("unix:%s", symlink)
	conn, err := grpc.NewClient(socketPath, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		klog.Errorf("Failed to connect to the server: %v", err)
		return status.Errorf(codes.Internal, "failed to connect to the mounter pod grpc server: %v", err)
	}
	klog.Infof("Connected to MounterServer at %s", socketPath)
	defer conn.Close()

	c := mounter.NewMounterClient(conn)
	if _, err := c.Mount(ctx, &mounter.MountRequest{
		MountPoint:   stagingPath,
		VolumeId:     volumeID,
		MountOptions: mountOptions,
	}); err != nil {
		return err
	}

	klog.Infof("Mount succeeded at staging target path %s", stagingPath)
	return nil
}

func (s *nodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	// Validate arguments.
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "NodeUnstageVolume Request cannot be nil")
	}
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeUnstageVolume Volume ID must be provided")
	}
	stagingPath := req.GetStagingTargetPath()
	if len(stagingPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeUnstageVolume Staging Target Path must be provided")
	}

	// Acquire a lock on the staging path instead of volumeID, since we do not want to serialize multiple node unstage calls on the same volume.
	if acquired := s.volumeLocks.TryAcquire(stagingPath); !acquired {
		return nil, status.Errorf(codes.Aborted, util.VolumeOperationAlreadyExistsFmt, stagingPath)
	}
	defer s.volumeLocks.Release(stagingPath)

	// If the driver restarted after NodeStageVolume and before NodeUnstageVolume, and before the next node re-publish,
	// VolumeStateStore will be nil, and UnregisterMetricsCollector and vs.GCSFuseKernelMonitorState.CancelFunc
	// will not be invoked. This is acceptable, since this implies that the metrics collector process and the
	// GCSFuse Kernel Params monitoring go routine are no longer running anymore, meaning they don't need to be stopped.
	if vs, ok := s.volumeStateStore.Load(stagingPath); ok {
		// Unregister metrics collector.
		// It is idempotent to unregister the same collector.
		if s.driver.config.MetricsManager != nil {
			s.driver.config.MetricsManager.UnregisterMetricsCollector(stagingPath, s.driver.config.NodeID, vs.MounterPodUID, vs.VolumeName)
			if s.driver.config.FeatureOptions != nil && s.driver.config.FeatureOptions.SharedMountOptions != nil {
				fuseSocketDir := s.driver.config.FeatureOptions.SharedMountOptions.FuseSocketDir
				if vs.MounterPodUID != "" && vs.VolumeName != "" && fuseSocketDir != "" {
					socketBasePath := util.GetSocketBasePath(vs.MounterPodUID, vs.VolumeName, fuseSocketDir)
					if err := os.Remove(socketBasePath); err != nil && !os.IsNotExist(err) {
						klog.Errorf("failed to remove metrics collector symlink %q: %v", socketBasePath, err)
					}
				} else {
					// TODO(yaozile): Implement a long-term solution to prevent leaking metrics collector
					// symlinks when NodeUnstageVolume is called after a driver restart
					klog.Errorf("failed to remove metrics collector symlink for staging path %q: empty podUID, volumeName, or fuseSocketDir, symlink leaked", stagingPath)
				}
			}
		}

		// Stop GCSFuse Kernel Params monitoring.
		if vs.GCSFuseKernelMonitorState.CancelFunc != nil {
			vs.GCSFuseKernelMonitorState.CancelFunc()
		}

		s.volumeStateStore.Delete(stagingPath)
	}

	if err := s.cleanupStagingPath(stagingPath); err != nil {
		return nil, err
	}

	klog.Infof("NodeUnstageVolume succeeded on staging path %q for volume %q", stagingPath, req.GetVolumeId())
	return &csi.NodeUnstageVolumeResponse{}, nil
}

func (s *nodeServer) cleanupStagingPath(stagingPath string) error {
	// Unmount staging path.
	mounted, err := s.isDirMounted(stagingPath)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to check if path %q is already mounted: %v", stagingPath, err)
	}

	if mounted {
		if err = s.mounter.Unmount(stagingPath); err != nil {
			return status.Errorf(codes.Internal, "failed to unmount staging path %q: %v", stagingPath, err)
		}
	} else {
		klog.Infof("staging path %q was already unmounted", stagingPath)
	}

	// Cleanup the mount point.
	if err := mount.CleanupMountPoint(stagingPath, s.mounter, false /* bind mount */); err != nil {
		return status.Errorf(codes.Internal, "failed to cleanup the mount point %q: %v", stagingPath, err)
	}

	return nil
}

func (s *nodeServer) checkWINodeLabel(node *corev1.Node, isHostNetwork bool) error {
	if node == nil {
		return status.Errorf(codes.Internal, "Node %q not found", s.driver.config.NodeID)
	}
	if !s.driver.config.WINodeLabelCheck {
		return nil
	}

	val, ok := node.Labels[clientset.GkeMetaDataServerKey]
	// If Workload Identity is not enabled, the key should be missing; the check for "val == false" is just for extra caution
	isWorkloadIdentityDisabled := val != "true" || !ok
	if isWorkloadIdentityDisabled && !isHostNetwork {
		return status.Errorf(codes.FailedPrecondition, "Workload Identity Federation is not enabled on node. Please make sure this is enabled on both cluster and node pool level (https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity)")
	}

	return nil
}

// isHWgroDisabledByStorageClass checks whether disableHWGRO is set to true in the volume's
// StorageClass parameters when GCSFuse profiles is enabled and disableHWGRO is not already
// explicitly specified in the volume context. It resolves the StorageClass (from
// gke-gcsfuse/storage-class-name in the volume context first when profiles v2 is enabled, otherwise
// pv.Spec.StorageClassName) without validating PV scanner annotations so shared-mount
// publishes and periodic republishes cannot fail on profile scanner checks.
func (s *nodeServer) isHWgroDisabledByStorageClass(vc map[string]string, defaultPVName string) bool {
	if s.k8sClients == nil || s.driver.config.FeatureOptions == nil ||
		s.driver.config.FeatureOptions.FeatureGCSFuseProfiles == nil ||
		!s.driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled {
		return false
	}
	for k := range vc {
		if strings.EqualFold(k, VolumeContextKeyDisableHWGRO) {
			return false
		}
	}
	var scName string
	if s.driver.config.FeatureOptions.FeatureGCSFuseProfiles.EnableProfilesV2 {
		scName = strings.TrimSpace(vc[webhook.GcsfuseStorageClassNameVolumeAttribute])
	}
	if scName == "" {
		pvName := vc[util.VolumeContextKeyPVName]
		if pvName == "" {
			pvName = defaultPVName
		}
		if pvName == "" {
			return false
		}
		pv, err := s.k8sClients.GetPV(pvName)
		if err != nil || pv == nil || pv.Spec.StorageClassName == "" {
			if err != nil && !apierrors.IsNotFound(err) {
				klog.Warningf("Failed to get PV %q for HW GRO/LRO StorageClass check: %v", pvName, err)
			}
			return false
		}
		scName = pv.Spec.StorageClassName
	}
	sc, err := s.k8sClients.GetSC(scName)
	if err != nil || sc == nil {
		if err != nil && !apierrors.IsNotFound(err) {
			klog.Warningf("Failed to get StorageClass %q for HW GRO/LRO check: %v", scName, err)
		}
		return false
	}
	for k, v := range sc.Parameters {
		if strings.EqualFold(k, VolumeContextKeyDisableHWGRO) {
			disabled, parseErr := strconv.ParseBool(v)
			if parseErr != nil {
				klog.Warningf("Ignoring invalid %s value %q in StorageClass %q: %v", VolumeContextKeyDisableHWGRO, v, sc.Name, parseErr)
				return false
			}
			return disabled
		}
	}
	return false
}

// enableHWgroIfApplicable enables hardware GRO (rx-gro-hw) and Large Receive Offload (rx-lro)
// on the node's COS default NIC (eth0) when --enable-hw-gro is enabled, disableHWGRO is false,
// the sidecar/mounter image supports gRPC by default, and the node is a TPU v6e (ct6e-standard-*)
// machine running a supported GKE nodepool version (regardless of whether --enable-grpc-by-default
// is true or false, since GCSFuse 4.0+ uses gRPC on supported TPU v6e nodes even when the flag is unset).
func (s *nodeServer) enableHWgroIfApplicable(node *corev1.Node, mounterImage string, disableHWGRO bool) {
	if disableHWGRO || s.enableHWgroDone.Load() || s.nwMgr == nil ||
		s.driver.config.FeatureOptions == nil ||
		!util.IsSidecarVersionSupportedForGivenFeature(mounterImage, SidecarGrpcByDefaultMinVersion, s.driver.config.AssumeGoodSidecarVersion) ||
		!s.isNodeSupportedForGrpcByDefault(node) ||
		!s.driver.config.FeatureOptions.EnableHWgro ||
		!strings.HasPrefix(node.Labels[clientset.MachineTypeKey], tpuV6eMachineTypePrefix) {
		return
	}

	// NIC offload tuning is host-wide and best-effort: run it in a background
	// goroutine so that volume mounts are never blocked if SIOCETHTOOL ioctls
	// contend on the kernel's global rtnl_lock or stall during NIC reconfiguration.
	if !s.enableHWgroMu.TryLock() {
		return
	}
	if s.enableHWgroDone.Load() {
		s.enableHWgroMu.Unlock()
		return
	}

	s.enableHWgroWg.Add(1)
	go func() {
		defer s.enableHWgroWg.Done()
		defer s.enableHWgroMu.Unlock()
		if err := s.nwMgr.EnableHWgroOnDefaultNIC(); err != nil {
			klog.Errorf("Failed to enable rx-gro-hw and rx-lro on default NIC for node %q: %v", node.Name, err)
			return
		}
		s.enableHWgroDone.Store(true)
	}()
}
