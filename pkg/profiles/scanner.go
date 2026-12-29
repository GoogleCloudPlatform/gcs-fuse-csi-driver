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

package profiles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/googleapis/gax-go/v2"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/auth"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/clientset"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/metrics"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/gcfg.v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	"cloud.google.com/go/storage"
	"cloud.google.com/go/storage/dataflux"
	"google.golang.org/genproto/googleapis/api/metric"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	monitoringpb "cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	control "cloud.google.com/go/storage/control/apiv2"
	controlpb "cloud.google.com/go/storage/control/apiv2/controlpb"
	profilesutil "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles/util"
	compute "google.golang.org/api/compute/v1"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	typedv1 "k8s.io/client-go/kubernetes/typed/core/v1"
)

const (
	scannerComponentName = "gke-gcsfuse-scanner"
	csiDriverName        = "gcsfuse.csi.storage.gke.io"
	leaseName            = "gke-gcsfuse-scanner-leader"

	// PV Volume Attributes / SC Params used by the scanner
	scanTimeoutKey                  = "bucketScanTimeout"
	scanResyncPeriodKey             = "bucketScanResyncPeriod"
	anywhereCacheAdmissionPolicyKey = "anywhereCacheAdmissionPolicy"
	anywhereCacheTTLKey             = "anywhereCacheTTL"
	anywhereCacheZonesKey           = "anywhereCacheZones"
	useBucketMetricsKey             = "useBucketMetrics"

	// Default values for PV / SC keys.
	defaultScanTimeoutVal                  = "2m"
	defaultScanResyncPeriodVal             = "168h" // 7 days
	defaultUseBucketMetricsVal             = "false"
	defaultAnywhereCacheZonesVal           = "none"
	defaultAnywhereCacheAdmissionPolicyVal = "admit-on-first-miss"
	defaultAnywhereCacheTTLVal             = "1h"

	// Event reasons
	reasonScanOperationStartError     = "ScanOperationStartError"
	reasonScanOperationStartSucceeded = "ScanOperationStartSucceeded"
	reasonScanOperationFailed         = "ScanOperationFailed"
	reasonScanOperationWarning        = "ScanOperationWarning"
	reasonScanOperationSucceeded      = "ScanOperationSucceeded"
	reasonScanOperationTimedOut       = "ScanOperationTimedOut"
	reasonAnywhereCacheSyncError      = "AnywhereCacheSyncError"
	reasonAnywhereCacheSyncWarning    = "AnywhereCacheSyncWarning"
	reasonAnywhereCacheSyncSucceeded  = "AnywhereCacheSyncSucceeded"
	reasonAnywhereCacheSyncInfo       = "AnywhereCacheSyncInfo"

	// Bucket scan status values
	scanCompleted = "completed"
	scanTimeout   = "timeout"

	// Key prefixes for workqueue
	pvPrefix  = "pv/"
	podPrefix = "pod/"

	// Scheduling Gate
	schedulingGateName = "gke-gcsfuse/bucket-scan-pending"

	// Label for filtering Pods
	profileManagedLabelKey   = "gke-gcsfuse/profile-managed"
	profileManagedLabelValue = "true"

	// Cloud Monitoring metrics
	objectCountMetric = "storage.googleapis.com/storage/object_count"
	totalBytesMetric  = "storage.googleapis.com/storage/v2/total_bytes"

	// Anywhere Cache API constants
	anywhereCacheAPIAdmitOnFirstMiss  = "admit-on-first-miss"
	anywhereCacheAPIAdmitOnSecondMiss = "admit-on-second-miss"
	anywhereCacheAPITTL               = "ttl"
	anywhereCacheAPIAdmissionPolicy   = "admission_policy"
	anywhereCacheAPIRunning           = "running"
	anywhereCacheAPICreating          = "creating"
	anywhereCacheAPIUpdating          = "updating"

	// Zonal bucket constants
	bucketLocationTypeZoneKey = "zone"

	// AI suffix for zones
	aiZoneToken = "ai"
)

var (
	// To allow mocking time in tests
	timeNow = time.Now

	// Fake error to signal worker to re-queue the object without emitting an error log.
	errRequeueNeeded = errors.New("operation in progress")

	bucketAttrs            = defaultBucketAttrs
	scanBucketWithMetrics  = defaultScanBucketWithMetrics
	scanBucketWithDataflux = defaultScanBucketWithDataflux

	// Used for testing
	utilGetZonesForClusterLocation = util.GetZonesForALocation

	// The amount of time to wait before checking if there are any
	// PVs that should be scanned.
	trackedPVsPeriodicInterval = 15 * time.Second
)

// stringPtr returns a pointer to the passed string.
func stringPtr(s string) *string { return &s }

// int64Ptr returns a pointer to the string representation of the passed int64.
func int64Ptr(i int64) *string { return stringPtr(strconv.FormatInt(i, 10)) }

type ConfigFile struct {
	Global ConfigGlobal `gcfg:"global"`
}

type ConfigGlobal struct {
	TokenURL  string `gcfg:"token-url"`
	TokenBody string `gcfg:"token-body"`
}

// DatafluxConfig holds the configuration for the Dataflux lister.
type DatafluxConfig struct {
	Parallelism          int
	BatchSize            int
	SkipDirectoryObjects bool
}

// ScannerConfig holds the configuration for the Scanner.
type ScannerConfig struct {
	K8SClients                       clientset.Interface // Kubernetes clientset.
	CloudConfigPath                  string
	RateLimiter                      workqueue.TypedRateLimiter[string]
	DatafluxConfig                   *DatafluxConfig
	LeaderElection                   bool
	LeaderElectionNamespace          string
	LeaderElectionLeaseDuration      time.Duration
	LeaderElectionRenewDeadline      time.Duration
	LeaderElectionRetryPeriod        time.Duration
	LeaderElectionHealthCheckTimeout time.Duration
	ClusterLocation                  string
	ProjectNumber                    string
	HTTPEndpoint                     string
	EnableProfilesV2                 bool
}

// bucketInfo holds the results of a bucket scan.
// isOverride will be true if the PV is using the "override" status.
type bucketInfo struct {
	name           string
	dir            string
	projectNumber  string
	numObjects     int64
	totalSizeBytes int64
	isOverride     bool
	locationType   string
	hnsEnabled     bool
}

// syncInfo holds information relevant to the PV resync.
type syncInfo struct {
	lastSuccessfulScan                  time.Time
	nextScan                            time.Time
	lastEvent                           *EventInfo
	deprecatedScanParamsWarned          bool
	deprecatedOverrideAnnotationsWarned bool
}

// EventInfo holds information relevant to a PV event.
type EventInfo struct {
	pv        *corev1.PersistentVolume
	eventType string
	reason    string
	message   string
}

// Scanner is the main controller structure.
type Scanner struct {
	queue                workqueue.TypedRateLimitingInterface[string]
	eventRecorder        record.EventRecorder
	datafluxConfig       *DatafluxConfig
	gcsClient            *storage.Client
	metricClient         *monitoring.MetricClient
	config               *ScannerConfig
	computeService       *compute.Service
	storageControlClient storageControlClient
	metricManager        metrics.PrometheusMetricManager
	mux                  *http.ServeMux

	// scanBucket is a function to scan the bucket, can be overridden in tests.
	scanBucketImpl func(scanner *Scanner, ctx context.Context, bucketI *bucketInfo, scanTimeout time.Duration, pv *v1.PersistentVolume, sc *storagev1.StorageClass) error

	// pvMutex protects pvMutex.
	pvMutex sync.RWMutex
	// Map to track the last successful scan time for each PV in this instance.
	// This is required because there exists a non-zero time window where a PV
	// patch may not be reflected in the informer's cache after syncPV processes
	// and removes the key from trackedPVs, potentially resulting in multiple
	// scans not seeing the PV's annotationLastUpdatedTime.
	trackedPVs map[string]syncInfo

	// Identity of this controller, generated at creation time and not persisted
	// across restarts. Useful only for debugging, for seeing the source of events.
	id string
}

// anywhereCacheSyncResult holds information relevant to the sync
// result of an Anywhere Cache.
type anywhereCacheSyncResult struct {
	err     error
	message string
	done    bool
}

// storageControlClient defines the interface that the real and mock clients satisfy.
// This allows us to swap the real client with a mock one during tests.
type storageControlClient interface {
	CreateAnywhereCache(context.Context, *controlpb.CreateAnywhereCacheRequest, ...gax.CallOption) (*control.CreateAnywhereCacheOperation, error)
	GetAnywhereCache(context.Context, *controlpb.GetAnywhereCacheRequest, ...gax.CallOption) (*controlpb.AnywhereCache, error)
	UpdateAnywhereCache(context.Context, *controlpb.UpdateAnywhereCacheRequest, ...gax.CallOption) (*control.UpdateAnywhereCacheOperation, error)
	Close() error
}

// buildKubeConfig creates a Kubernetes rest.Config for the client.
func buildKubeConfig(kubeconfigPath string) (*rest.Config, error) {
	if kubeconfigPath != "" {
		cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
		if err != nil {
			return nil, fmt.Errorf("error building kubeconfig from path %q: %w", kubeconfigPath, err)
		}
		klog.Infof("Using Kubeconfig: %q", kubeconfigPath)
		return cfg, nil
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("error building in-cluster kubeconfig: %w", err)
	}
	klog.Info("Using In-Cluster Kubeconfig")
	return cfg, nil
}

func generateTokenSource(ctx context.Context, configFile *ConfigFile) (oauth2.TokenSource, error) {
	// If configFile.Global.TokenURL is defined use AltTokenSource
	if configFile != nil && configFile.Global.TokenURL != "" && configFile.Global.TokenURL != "nil" {
		tokenSource := auth.NewAltTokenSource(ctx, configFile.Global.TokenURL, configFile.Global.TokenBody)
		klog.Infof("Using AltTokenSource with token url %q", configFile.Global.TokenURL)
		return tokenSource, nil
	}

	// Use DefaultTokenSource
	tokenSource, err := google.DefaultTokenSource(
		ctx,
		compute.CloudPlatformScope)

	// DefaultTokenSource relies on GOOGLE_APPLICATION_CREDENTIALS env var being set.
	if gac, ok := os.LookupEnv("GOOGLE_APPLICATION_CREDENTIALS"); ok {
		klog.Infof("GOOGLE_APPLICATION_CREDENTIALS env var set %v", gac)
	} else {
		klog.Warningf("GOOGLE_APPLICATION_CREDENTIALS env var not set")
	}
	klog.Info("Using DefaultTokenSource")

	return tokenSource, err
}

func buildCloudConfig(configPath string) (*ConfigFile, error) {
	if configPath == "" {
		return nil, nil
	}

	reader, err := os.Open(configPath)
	if err != nil {
		return nil, fmt.Errorf("couldn't open cloud provider configuration at %s: %w", configPath, err)
	}
	defer reader.Close()

	cfg := &ConfigFile{}
	if err := gcfg.FatalOnly(gcfg.ReadInto(cfg, reader)); err != nil {
		return nil, fmt.Errorf("couldn't read cloud provider configuration at %s: %w", configPath, err)
	}
	klog.Infof("Config file read with token url %q", cfg.Global.TokenURL)
	return cfg, nil
}

// NewScanner creates a new Scanner instance.
func NewScanner(config *ScannerConfig) (*Scanner, error) {
	if config == nil {
		return nil, errors.New("config must not be nil")
	}
	if config.K8SClients == nil {
		return nil, errors.New("K8SClients must be provided in ScannerConfig")
	}

	// Add a uniquifier so that two processes on the same host don't accidentally both become active.
	hostname, err := os.Hostname()
	if err != nil {
		klog.Errorf("Failed to get hostname for scanner controller: %v", err)
		return nil, err
	}
	id := hostname + "_" + string(uuid.NewUUID())

	rateLimiter := config.RateLimiter
	if rateLimiter == nil {
		rateLimiter = workqueue.DefaultTypedControllerRateLimiter[string]()
	}

	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartStructuredLogging(0)
	eventBroadcaster.StartRecordingToSink(&typedv1.EventSinkImpl{Interface: config.K8SClients.K8sClient().CoreV1().Events("")})
	eventRecorder := eventBroadcaster.NewRecorder(scheme.Scheme, v1.EventSource{Component: scannerComponentName})
	mux := http.NewServeMux()

	scanner := &Scanner{
		queue:          workqueue.NewTypedRateLimitingQueue(rateLimiter),
		trackedPVs:     make(map[string]syncInfo),
		eventRecorder:  eventRecorder,
		datafluxConfig: config.DatafluxConfig,
		scanBucketImpl: defaultScanBucket,
		config:         config,
		id:             id,
		metricManager:  metrics.NewPrometheusMetricManager(config.HTTPEndpoint, mux),
		mux:            mux,
	}

	return scanner, nil
}

// run is the main function of the Scanner. It initializes necessary clients,
// starts Kubernetes informers, waits for caches to sync, and then runs the worker loop.
// This function blocks until the context is cancelled.
func (s *Scanner) run(ctx context.Context) {
	defer utilruntime.HandleCrash()
	defer s.queue.ShutDown()

	cloudConfig, err := buildCloudConfig(s.config.CloudConfigPath)
	if err != nil {
		klog.Errorf("Failed to build cloudconfig: %v", err)
		return
	}

	tokenSource, err := generateTokenSource(ctx, cloudConfig)
	if err != nil {
		klog.Errorf("Failed to generate token source: %v", err)
		return
	}

	gcsClient, err := storage.NewClient(ctx, option.WithTokenSource(tokenSource))
	if err != nil {
		klog.Errorf("Failed to create GCS client: %v", err)
		return
	}
	s.gcsClient = gcsClient
	defer func() {
		if err := gcsClient.Close(); err != nil {
			klog.Errorf("Failed to close gcs client: %v", err)
		}
	}()

	// V2 does not scan buckets, so skip creating the metric client.
	if !s.config.EnableProfilesV2 {
		metricClient, err := monitoring.NewMetricClient(ctx, option.WithTokenSource(tokenSource))
		if err != nil {
			klog.Errorf("Failed to create metric client: %v", err)
			return
		}
		s.metricClient = metricClient
		defer func() {
			if err := metricClient.Close(); err != nil {
				klog.Errorf("Failed to close metric client: %v", err)
			}
		}()
	}

	computeService, err := compute.NewService(ctx, option.WithScopes(compute.ComputeReadonlyScope), option.WithTokenSource(tokenSource))
	if err != nil {
		klog.Errorf("Failed to create compute service: %v", err)
		return
	}
	s.computeService = computeService

	storageControlClient, err := control.NewStorageControlClient(ctx, option.WithTokenSource(tokenSource))
	if err != nil {
		klog.Errorf("Failed to create storage control client: %v", err)
		return
	}
	s.storageControlClient = storageControlClient
	defer func() {
		if err := storageControlClient.Close(); err != nil {
			klog.Errorf("Failed to close storage control client: %v", err)
		}
	}()

	stopCh := ctx.Done()

	klog.Info("Starting worker")
	go wait.Until(func() { s.runWorker(ctx) }, time.Second, ctx.Done())

	// V2 never rescans PVs periodically.
	if !s.config.EnableProfilesV2 {
		klog.Infof("Starting periodic enqueuer for tracked PVs with interval %s", trackedPVsPeriodicInterval)
		go s.runPeriodicEnqueuer(ctx, trackedPVsPeriodicInterval)
	}

	klog.Info("Scanner started")
	<-stopCh
	klog.Info("Scanner shutting down")
}

// runPeriodicEnqueuer runs a loop that ticks at the given interval
// and calls enqueueTrackedPVs. It respects context cancellation.
func (s *Scanner) runPeriodicEnqueuer(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			klog.Info("Stopping periodic enqueuer for tracked PVs")
			return
		case <-ticker.C:
			klog.V(6).Info("Periodic enqueuer tick, checking tracked PVs")
			s.enqueueTrackedPVs()
		}
	}
}

// runWithLeaderElection wraps the run function with leader election logic.
// It ensures that only one instance of the Scanner is active in the cluster.
// The scanner's main logic (s.run) is executed only if this instance becomes the leader.
// This function blocks until leader election fails or the context is cancelled.
func (s *Scanner) runWithLeaderElection(ctx context.Context, cancel context.CancelFunc) {
	rl, err := resourcelock.New(
		resourcelock.LeasesResourceLock,
		s.config.LeaderElectionNamespace,
		leaseName,
		nil,
		s.config.K8SClients.K8sClient().CoordinationV1(),
		resourcelock.ResourceLockConfig{
			Identity: s.id,
		})
	if err != nil {
		klog.Fatalf("Error creating resourcelock: %v", err)
	}

	healthCheck := leaderelection.NewLeaderHealthzAdaptor(s.config.LeaderElectionHealthCheckTimeout)
	s.mux.Handle("/healthz/leader-election", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := healthCheck.Check(r)
		if err != nil {
			http.Error(w, fmt.Sprintf("internal server error: %v", err), http.StatusInternalServerError)
		} else {
			fmt.Fprint(w, "ok")
		}
	}))

	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Name:          scannerComponentName,
		Lock:          rl,
		LeaseDuration: s.config.LeaderElectionLeaseDuration,
		RenewDeadline: s.config.LeaderElectionRenewDeadline,
		RetryPeriod:   s.config.LeaderElectionRetryPeriod,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				klog.Infof("Scanner controller %q started leading", s.id)
				s.run(ctx)
			},
			OnStoppedLeading: func() {
				klog.Errorf("%q is no longer the leader, shutting down", s.id)
				cancel() // Trigger graceful shutdown.
			},
		},
		WatchDog: healthCheck,
	})
}

// Start begins the Scanner process in a new goroutine.
// It will use leader election if s.config.LeaderElection is true,
// otherwise it starts the scanner directly.
func (s *Scanner) Start(ctx context.Context, cancel context.CancelFunc) {
	// Start HTTP server for metrics and leader election health checks
	// (if leader election is enabled).
	s.metricManager.InitializeHTTPHandler()

	if s.config.LeaderElection {
		s.runWithLeaderElection(ctx, cancel)
	} else {
		s.run(ctx)
	}
}

// runWorker runs a worker thread that processes items from the queue.
func (s *Scanner) runWorker(ctx context.Context) {
	for s.processNextWorkItem(ctx) {
	}
	klog.Info("Worker shutting down")
}

// processNextWorkItem retrieves and processes the next item from the work queue.
func (s *Scanner) processNextWorkItem(ctx context.Context) bool {
	key, quit := s.queue.Get()
	if quit {
		return false
	}
	defer s.queue.Done(key)

	var err error
	syncType := "Unknown"
	itemKey := key

	// Process the queued item based on its key prefix.
	// The prefix determines the item type (e.g., Pod, PV) and dictates
	// the synchronization logic to be applied.
	switch {
	case strings.HasPrefix(key, podPrefix):
		syncType = "Pod"
		itemKey = strings.TrimPrefix(key, podPrefix)
		klog.V(6).Infof("Processing %q %q", syncType, itemKey)
		err = s.syncPod(ctx, itemKey)
		if errors.Is(err, errRequeueNeeded) {
			// errRequeueNeeded is not a real error, so don't count it as a failure.
			s.metricManager.RecordSyncPodMetric(nil)
		} else {
			s.metricManager.RecordSyncPodMetric(err)
		}
	case strings.HasPrefix(key, pvPrefix):
		syncType = "PV"
		itemKey = strings.TrimPrefix(key, pvPrefix)
		klog.V(6).Infof("Processing %q %q", syncType, itemKey)
		err = s.syncPV(ctx, itemKey)
		if errors.Is(err, errRequeueNeeded) {
			// errRequeueNeeded is not a real error, so don't count it as a failure.
			s.metricManager.RecordSyncPVMetric(nil)
		} else {
			s.metricManager.RecordSyncPVMetric(err)
		}
	default:
		klog.Errorf("Unknown key prefix for %q", key)
		s.queue.Forget(key)
		return true
	}

	// Handle the result of the sync operation.
	// Based on the error, an item is either removed from the queue,
	// re-queued for a later retry, or logged as a permanent failure.
	switch {
	case err == nil:
		s.queue.Forget(key)
		klog.V(6).Infof("Successfully synced %q %q", syncType, itemKey)
	case errors.Is(err, errRequeueNeeded):
		// Specific requeue signal for Pods waiting on PV scans or PVC binds.
		// This is not a "true" error, so it doesn't need to be logged as such.
		klog.Infof("Requeuing %q %q: %v", syncType, itemKey, err)
		s.queue.AddRateLimited(key)
	default:
		klog.Errorf("Error syncing %q %q: %v", syncType, itemKey, err)
		if status.Code(err) != codes.InvalidArgument {
			// Don't re-queue InvalidArgument  errors since these are fixed
			// until the user fixes their spec and re-deploys.
			// All other errors will be requeued with exponential back-off,
			// e.g. Kubernetes API server or internal errors.
			s.queue.AddRateLimited(key)
		}
	}

	return true
}

// syncPod is the core reconciliation function for a Pod. It checks if any of the
// Pod's PVs require scanning and removes the Pod's scheduling gate:
//  1. If any PV requires scanning, the Pod is requeued to be
//     handled later. This eventually results in the PV being scanned by syncPV,
//     and the Pod's scheduling gate being removed by syncPod (step #2).
//  2. If none of the PVs require scanning, the Pod's scheduling gate is removed,
//     allowing the Kubernetes scheduler to find a Node for the Pod.
//
// The function returns the error `errRequeueNeeded` if the Pod should be requeued
// but the error doesn't need to be logged, for example: If the PVC is unbound
// or the volumes are not scanned yet.
// When EnableProfilesV2 is true, syncPod skips PVC/PV lookups and removes any
// legacy scheduling gate immediately.
func (s *Scanner) syncPod(ctx context.Context, key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		// Return internal error, since the key is formatted by the controller.
		return status.Errorf(codes.Internal, "failed to split meta namespace key %q: %v", key, err)
	}

	pod, err := s.config.K8SClients.GetPod(namespace, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			klog.Infof("Pod %q in namespace %q has been deleted", name, namespace)
			return nil
		}
		// API server error, retry with backoff.
		return status.Errorf(codes.Internal, "failed to get Pod %q in namespace %q: %v", name, namespace, err)
	}

	klog.Infof("Syncing Pod: %q/%q", pod.Namespace, pod.Name)

	// V2 does not wait for bucket scans, so remove any legacy scheduling gate right away without PVC/PV lookups.
	if s.config.EnableProfilesV2 {
		if err := s.removeSchedulingGate(ctx, pod); err != nil {
			return status.Errorf(codes.Internal, "failed to remove scheduling gate from Pod %s/%s: %v", pod.Namespace, pod.Name, err)
		}
		return nil
	}

	unscannedPVs := []string{}
	var needsRequeue bool

	for _, vol := range pod.Spec.Volumes {
		if vol.PersistentVolumeClaim == nil {
			continue
		}

		pvcName := vol.PersistentVolumeClaim.ClaimName
		pvc, err := s.config.K8SClients.GetPVC(namespace, pvcName)
		if err != nil {
			if apierrors.IsNotFound(err) {
				klog.Warningf("PVC %q/%q for Pod %q not found, will recheck Pod later", namespace, pvcName, key)
				needsRequeue = true
				continue
			}
			// API server error, retry with backoff.
			return status.Errorf(codes.Internal, "failed to get PVC %q/%q: %v", namespace, pvcName, err)
		}

		pvName := pvc.Spec.VolumeName
		if pvName == "" {
			klog.Infof("PVC %q/%q for Pod %q is not bound to a PV yet, requeue Pod to evaluate later", namespace, pvcName, key)
			needsRequeue = true
			continue
		}

		pv, err := s.config.K8SClients.GetPV(pvName)
		if err != nil {
			if apierrors.IsNotFound(err) {
				klog.Warningf("PV %q (from PVC %q/%q) for Pod %q not found, this should not happen if PVC is bound", pvName, namespace, pvcName, key)
				// This state is unexpected, but treat as transient.
				needsRequeue = true
				continue
			}
			// API server error, retry with backoff
			return status.Errorf(codes.Internal, "failed to get PV %q: %v", pvName, err)
		}

		sc, err := s.getStorageClass(pv)
		if err != nil {
			return err
		}

		bucketI, _, err := s.checkPVRelevance(ctx, pv, sc)
		if err != nil {
			return fmt.Errorf("error checking PV %q relevance for Pod %q: %w", pvName, key, err)
		}
		if bucketI != nil {
			_, ok, err := s.calculateLastScanTime(pv, sc)
			if err != nil {
				return fmt.Errorf("failed to calculate last scan time for PV %q: %w", pvName, err)
			}
			if !ok {
				// The PV is relevant, but hasn't been scanned (no last scan timestamp).
				// The "override" case is included here, since controller stamps the PV
				// with the timestamp until the manual annotations have been validated.
				unscannedPVs = append(unscannedPVs, pvName)
			}
		}
	}

	if len(unscannedPVs) > 0 {
		klog.Infof("Pod %q uses one or more unscanned and relevant PVs: %+v, will recheck Pod later to ensure scans complete", key, unscannedPVs)
		return fmt.Errorf("%w: waiting for PV scans to complete for Pod %q, unscanned PVs: %+v", errRequeueNeeded, key, unscannedPVs)
	}

	if needsRequeue {
		klog.Infof("Pod %q has unbound or missing PVCs, will recheck Pod later", key)
		return fmt.Errorf("%w: waiting for PVCs to be ready for Pod %q", errRequeueNeeded, key)
	}

	// If all relevant PVs have been scanned and no other reason to requeue, remove the scheduling gate
	if err := s.removeSchedulingGate(ctx, pod); err != nil {
		return status.Errorf(codes.Internal, "failed to remove scheduling gate from Pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	return nil
}

func (s *Scanner) removeSchedulingGate(ctx context.Context, pod *v1.Pod) error {
	var newGates []v1.PodSchedulingGate
	gateFound := false
	for _, gate := range pod.Spec.SchedulingGates {
		if gate.Name == schedulingGateName {
			gateFound = true
		} else {
			newGates = append(newGates, gate)
		}
	}

	if !gateFound {
		klog.V(6).Infof("Scheduling gate %q not found on Pod %q/%q", schedulingGateName, pod.Namespace, pod.Name)
		return nil // Nothing to do
	}

	klog.Infof("Removing scheduling gate %q from Pod %q/%q", schedulingGateName, pod.Namespace, pod.Name)

	patchData := map[string]any{
		"spec": map[string]any{
			"schedulingGates": newGates,
		},
	}
	patchBytes, err := json.Marshal(patchData)
	if err != nil {
		return fmt.Errorf("failed to marshal patch data for Pod %q/%q: %w", pod.Namespace, pod.Name, err)
	}

	_, err = s.config.K8SClients.K8sClient().CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			klog.Warningf("Failed to patch Pod %q/%q because it was not found", pod.Namespace, pod.Name)
			return nil
		}
		return fmt.Errorf("failed to patch Pod %q/%q to remove scheduling gate: %w", pod.Namespace, pod.Name, err)
	}

	klog.Infof("Successfully removed scheduling gate %q from Pod %q/%q", schedulingGateName, pod.Namespace, pod.Name)
	return nil
}

func (s *Scanner) getDurationAttribute(pv *v1.PersistentVolume, sc *storagev1.StorageClass, attributeKey, defaultVal string) (time.Duration, error) {
	durationStr := profilesutil.AttributeWithSCFallback(pvVolumeAttributes(pv), sc, attributeKey, defaultVal)
	parsedDuration, err := time.ParseDuration(durationStr)
	if err != nil {
		return time.Duration(0), fmt.Errorf("invalid duration format for %q: %q, error: %w", attributeKey, durationStr, err)
	}
	if parsedDuration <= 0 {
		return time.Duration(0), fmt.Errorf("non-positive duration for %q: %q", attributeKey, durationStr)
	}
	return parsedDuration, nil
}

// bypassScanForOverride handles a PV with the override mode set.
// No actual scan is performed. It uses the pre-validated bucketInfo to patch the PV
// with the user-provided data and record a corresponding event.
func (s *Scanner) bypassScanForOverride(ctx context.Context, pv *v1.PersistentVolume, sc *storagev1.StorageClass, key string, bucketI *bucketInfo) error {
	klog.Infof("PV %q is set to 'override' mode. Bypassing bucket scan and applying user-provided annotations.", key)

	// The status annotation is already "override", but we patch it here along with
	// the timestamp to mark the operation as complete and update the in-memory map.
	s.eventRecorder.Eventf(pv, v1.EventTypeNormal, reasonScanOperationSucceeded, "Override mode detected for PV %q. Bypassing scan and using user-provided values: %d objects, %d bytes", pv.Name, bucketI.numObjects, bucketI.totalSizeBytes)
	if patchErr := s.updatePVScanResult(ctx, pv, sc, bucketI, profilesutil.ScanOverride); patchErr != nil {
		return patchErr
	}
	return nil // Remove from queue since this is considered a complete and successful "scan" (bypass).
}

// warnDeprecatedScanParams emits a one-time Warning event on the PV when deprecated V1 scan parameters are set.
func (s *Scanner) warnDeprecatedScanParams(pv *v1.PersistentVolume, sc *storagev1.StorageClass) {
	if pv == nil {
		return
	}
	var deprecated []string
	for _, key := range []string{scanResyncPeriodKey, scanTimeoutKey} {
		var inPV, inSC bool
		if pv.Spec.CSI != nil {
			_, inPV = pv.Spec.CSI.VolumeAttributes[key]
		}
		if sc != nil {
			_, inSC = sc.Parameters[key]
		}
		if inPV || inSC {
			deprecated = append(deprecated, key)
		}
	}
	if len(deprecated) == 0 {
		return
	}

	s.pvMutex.Lock()
	info := s.trackedPVs[pv.Name]
	alreadyWarned := info.deprecatedScanParamsWarned
	info.deprecatedScanParamsWarned = true
	s.trackedPVs[pv.Name] = info
	s.pvMutex.Unlock()
	if alreadyWarned {
		return
	}

	params := strings.Join(deprecated, ", ")
	klog.Warningf("PV %q: parameters [%s] are deprecated and will be ignored", pv.Name, params)
	s.eventRecorder.Eventf(pv, v1.EventTypeWarning, reasonScanOperationWarning, "Parameters [%s] are deprecated and will be ignored", params)
}

// warnDeprecatedOverrideAnnotations emits a one-time Warning event on the PV when bucket scan override annotations are set.
func (s *Scanner) warnDeprecatedOverrideAnnotations(pv *v1.PersistentVolume) {
	// Only check when status is "override"; otherwise PVs with leftover completed/timeout scan results would get false warnings.
	if pv == nil || pv.Annotations[profilesutil.AnnotationStatus] != profilesutil.ScanOverride {
		return
	}
	deprecated := profilesutil.PvAnnotationIntersection(pv, []string{
		profilesutil.AnnotationStatus,
		profilesutil.AnnotationNumObjects,
		profilesutil.AnnotationTotalSize,
	})

	s.pvMutex.Lock()
	info := s.trackedPVs[pv.Name]
	alreadyWarned := info.deprecatedOverrideAnnotationsWarned
	info.deprecatedOverrideAnnotationsWarned = true
	s.trackedPVs[pv.Name] = info
	s.pvMutex.Unlock()
	if alreadyWarned {
		return
	}

	annotations := strings.Join(deprecated, ", ")
	klog.Warningf("PV %q: annotations [%s] are deprecated and will be ignored", pv.Name, annotations)
	s.eventRecorder.Eventf(pv, v1.EventTypeWarning, reasonScanOperationWarning, "Annotations [%s] are deprecated and will be ignored", annotations)
}

// emitCachedEvent filters out duplicate events for the same PV to prevent
// event flooding during cases like "anywhere cache" creation period (which can
// take up to 1 hour). It only emits and updates the cache if the event
// reason or message has changed.
func (s *Scanner) emitCachedEvent(cur *EventInfo) error {
	if cur == nil || cur.pv == nil {
		return fmt.Errorf("invalid event info")
	}

	s.pvMutex.RLock()
	syncInfo, ok := s.trackedPVs[cur.pv.Name]
	s.pvMutex.RUnlock()

	if !ok {
		return fmt.Errorf("PV %q not found in tracked PVs", cur.pv.Name)
	}

	last := syncInfo.lastEvent
	if last != nil && last.reason == cur.reason && last.message == cur.message {
		return nil
	}

	s.eventRecorder.Event(cur.pv, cur.eventType, cur.reason, cur.message)

	s.pvMutex.Lock()
	defer s.pvMutex.Unlock()

	// Re-fetch to ensure we don't overwrite other changes made
	// during the RUnlock/Lock gap
	if info, exists := s.trackedPVs[cur.pv.Name]; exists {
		info.lastEvent = cur
		s.trackedPVs[cur.pv.Name] = info
	}

	return nil
}

// syncPV is the core reconciliation function for a PersistentVolume.
// It checks if the PV is relevant and if a scan is required, performs the bucket scan, and updates the PV annotations.
func (s *Scanner) syncPV(ctx context.Context, key string) error {
	syncStartTime := timeNow()
	klog.Infof("Started syncing PV %q", key)

	pv, err := s.config.K8SClients.GetPV(key)
	if err != nil {
		// The PV may have already been deleted. This is normal and we should remove it from tracking.
		if apierrors.IsNotFound(err) {
			klog.Infof("PV %q has been deleted, removing from tracking", key)
			return nil
		}
		// Internal API error, retry with exponential back-off.
		return status.Errorf(codes.Internal, "failed to get PV %q: %v", key, err)
	}

	sc, err := s.getStorageClass(pv)
	if err != nil {
		return err
	}
	// Skip PVs that are not relevant, e.g. PVs that don't use the gcsfuse profiles feature or
	// that have been scanned too recently.
	bucketI, isScanPending, err := s.checkPVRelevance(ctx, pv, sc)
	if err != nil {
		s.eventRecorder.Eventf(pv, v1.EventTypeWarning, reasonScanOperationStartError, "Relevance check failed: %v", err)
		return fmt.Errorf("relevance check failed for PV %q: %w", pv.Name, err)
	}
	pvRelevant := bucketI != nil
	if !pvRelevant {
		klog.V(6).Infof("PV %q is not relevant, skipping sync", key)
		// Remove irrelevant PV from queue.
		return nil
	}

	klog.Infof("PV %q is relevant, bucket: %q, dir: %q", key, bucketI.name, bucketI.dir)

	// ----- At this stage, the PV has been considered eligible for a scan. -----

	if bucketI.isOverride {
		// Bypass the scanner if the override mode is set.
		err = s.bypassScanForOverride(ctx, pv, sc, key, bucketI)
		if err != nil {
			return err
		}
	}

	if isScanPending {
		// Get the bucket scan timeout limit. This may have been overriden by the customer.
		currentScanTimeout, err := s.getDurationAttribute(pv, sc, scanTimeoutKey, defaultScanTimeoutVal)
		if err != nil {
			s.eventRecorder.Eventf(pv, v1.EventTypeWarning, reasonScanOperationStartError, "Bucket scan timeout configuration error: %v", err)
			return status.Errorf(codes.InvalidArgument, "bucket scan timeout configuration error: %v", err)
		}

		s.eventRecorder.Eventf(pv, v1.EventTypeNormal, reasonScanOperationStartSucceeded, "Started bucket scan for PV %q, bucket %q, directory %q, with timeout %s", pv.Name, bucketI.name, bucketI.dir, currentScanTimeout)
		klog.Infof("Bucket scan operation starting for PV %q, bucket %q, dir %q, timeout %q", pv.Name, bucketI.name, bucketI.dir, currentScanTimeout)

		err = s.scanBucket(ctx, bucketI, currentScanTimeout, pv, sc)

		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				// A bucket scan timeout is benign and expected if the bucket has a large number of objects.
				// We send a warning only to inform the customer about the timeout.
				duration := timeNow().Sub(syncStartTime)
				s.eventRecorder.Eventf(pv, v1.EventTypeWarning, reasonScanOperationTimedOut, "Bucket scan timed out after %s for bucket %q, directory %q (%v). Updating with partial results: %d objects, %d bytes", currentScanTimeout, bucketI.name, bucketI.dir, duration.Round(time.Second), bucketI.numObjects, bucketI.totalSizeBytes)
				if patchErr := s.updatePVScanResult(ctx, pv, sc, bucketI, scanTimeout); patchErr != nil {
					return fmt.Errorf("failed to patch PV %q after timeout, err: %w", pv.Name, patchErr)
				}
			} else {
				// For any other error, re-queue.
				klog.Errorf("Error scanning bucket for PV %q: %v", pv.Name, err)
				s.eventRecorder.Eventf(pv, v1.EventTypeWarning, reasonScanOperationFailed, "Bucket scan failed for bucket %q, directory %q: %v", bucketI.name, bucketI.dir, err)
				return fmt.Errorf("error scanning bucket for PV %q: %w", pv.Name, err)
			}
		} else {
			// The scan has been successful and complete results have been used.
			duration := timeNow().Sub(syncStartTime)
			if patchErr := s.updatePVScanResult(ctx, pv, sc, bucketI, scanCompleted); patchErr != nil {
				return fmt.Errorf("failed to patch PV %q results, err: %w", pv.Name, patchErr)
			}
			s.eventRecorder.Eventf(pv, v1.EventTypeNormal, reasonScanOperationSucceeded, "Bucket scan completed successfully for bucket %q, directory %q (%v): %d objects, %d bytes", bucketI.name, bucketI.dir, duration.Round(time.Second), bucketI.numObjects, bucketI.totalSizeBytes)
		}
	}

	if s.config.EnableProfilesV2 {
		s.warnDeprecatedScanParams(pv, sc)
		s.warnDeprecatedOverrideAnnotations(pv)
	}

	// Check if the PV uses an Anywhere Cache enabled StorageClass.
	anywhereCacheProvidedZones, shouldEnableAnywhereCache := anywhereCacheZonesVal(pv, sc)

	if s.config.EnableProfilesV2 && shouldEnableAnywhereCache {
		// V2 never scans, so nothing else adds the PV to trackedPVs, and emitCachedEvent drops events for PVs that are not in it.
		s.pvMutex.Lock()
		if _, ok := s.trackedPVs[pv.Name]; !ok {
			s.trackedPVs[pv.Name] = syncInfo{}
		}
		s.pvMutex.Unlock()

		// V2 skips bucketAttrs in checkPVRelevance, so fetch LocationType here to check if the bucket is zonal.
		attrs, err := bucketAttrs(ctx, s.gcsClient, bucketI.name)
		if err != nil || attrs == nil {
			if err == nil {
				err = fmt.Errorf("bucket attributes are nil for %q", bucketI.name)
			}
			if emitErr := s.emitCachedEvent(&EventInfo{
				pv:        pv,
				eventType: v1.EventTypeWarning,
				reason:    reasonAnywhereCacheSyncError,
				message:   fmt.Sprintf("Anywhere Cache sync failed for PV %q: %v", pv.Name, err),
			}); emitErr != nil {
				klog.Errorf("failed to emit event: %v", emitErr)
			}
			return err
		}
		bucketI.locationType = attrs.LocationType
	}

	// Skip Anywhere Cache sync if it's disabled, or if the bucket is zonal, as it's not supported.
	if !shouldEnableAnywhereCache || isZonalBucket(bucketI.locationType) {
		return nil
	}
	syncResults, err := s.syncAnywhereCache(ctx, pv, sc, anywhereCacheProvidedZones)
	if err != nil {
		s.eventRecorder.Eventf(pv, v1.EventTypeWarning, reasonAnywhereCacheSyncError, "Anywhere Cache sync failed for PV %q: %v", pv.Name, err)
		return err
	}

	// Sort the final cache zones so that messages are deterministic, attempting
	// to iterate through the unordered map will cause the emitCachedEvent function to
	// not deduplicate properly.
	sortedZones := make([]string, 0, len(syncResults))
	for k := range syncResults {
		sortedZones = append(sortedZones, k)
	}
	slices.Sort(sortedZones)

	// Map each error to a category for processing in the next step.
	var retriableFailures, nonRetriableFailures, pendingOperations error
	var messages []string
	for _, zone := range sortedZones {
		result := syncResults[zone]
		if result.err != nil {
			zoneErr := fmt.Errorf("%s:[%w]", zone, result.err)
			messages = append(messages, zoneErr.Error())
			if status.Code(result.err) == codes.InvalidArgument {
				nonRetriableFailures = errors.Join(nonRetriableFailures, zoneErr)
			} else {
				retriableFailures = errors.Join(retriableFailures, zoneErr)
			}
		} else {
			messages = append(messages, fmt.Sprintf("%s:[%s]", zone, result.message))
			if !result.done {
				pendingOperations = errors.Join(pendingOperations, fmt.Errorf("%w: %s", errRequeueNeeded, result.message))
			}
		}
	}
	message := strings.Join(messages, ",")

	// Handle each error category. Retriable failures (e.g. internal errors) have the highest precedence and will
	// cause the PV to re-sync. Pending operations also cause the PV to re-sync, but the event is logged as informational.
	// Non-retriable errors (e.g. invalid zone or invalid arguments) are not retried, since it won't help. No errors is
	// considered a success.

	if retriableFailures != nil {
		if err := s.emitCachedEvent(&EventInfo{
			pv:        pv,
			eventType: v1.EventTypeWarning,
			reason:    reasonAnywhereCacheSyncError,
			message:   fmt.Sprintf("Anywhere Cache sync failed for PV %q: %+v", pv.Name, message),
		}); err != nil {
			klog.Errorf("failed to emit event: %v", err)
		}
		// Return retriable failures first, as they are the highest priority.
		return retriableFailures
	}

	if pendingOperations != nil {
		// Caches can take several minutes, up to hours in worst cases, to be created.
		// Cache the event to prevent repeated messages from flooding the customer's PV.
		if err := s.emitCachedEvent(&EventInfo{
			pv:        pv,
			eventType: v1.EventTypeNormal,
			reason:    reasonAnywhereCacheSyncInfo,
			message:   fmt.Sprintf("Anywhere Cache sync in progress for PV %q: %+v", pv.Name, message),
		}); err != nil {
			klog.Errorf("failed to emit event: %v", err)
		}
		// Return pending operations that require retries.
		return pendingOperations
	}

	if nonRetriableFailures != nil {
		// These failures may be because if invalid arguments (e.g. invalid zones or invalid parameters). Avoid retrying, since
		// the state won't change.
		if err := s.emitCachedEvent(&EventInfo{
			pv:        pv,
			eventType: v1.EventTypeWarning,
			reason:    reasonAnywhereCacheSyncWarning,
			message:   fmt.Sprintf("Anywhere Cache sync warning for PV %q: %+v", pv.Name, message),
		}); err != nil {
			klog.Errorf("failed to emit event: %v", err)
		}
	}

	// If we reach this point, there are no failures or pending operations, so we log success.
	s.eventRecorder.Eventf(pv, v1.EventTypeNormal, reasonAnywhereCacheSyncSucceeded, "Anywhere Cache sync succeeded for PV %q: %+v", pv.Name, message)
	return nil
}

// isCacheConfigSynced checks if the existing Anywhere Cache configuration (gotAC)
// matches the desired configuration (wantAC). It compares the admission policy
// and TTL (both seconds and nanoseconds).
// Returns true if the configurations are synced, false otherwise.
func (s *Scanner) isCacheConfigSynced(gotAC, wantAC *controlpb.AnywhereCache) bool {
	policyMatch := strings.EqualFold(gotAC.GetAdmissionPolicy(), wantAC.GetAdmissionPolicy())
	ttlMatch := gotAC.GetTtl().GetSeconds() == wantAC.GetTtl().GetSeconds() &&
		gotAC.GetTtl().GetNanos() == wantAC.GetTtl().GetNanos()
	return policyMatch && ttlMatch
}

// syncAnywhereCacheForZone synchronizes the state of the Anywhere Cache for a single zone.
// It retrieves the current cache state. If the cache does not exist, it creates it.
// If it exists, it checks if the state is RUNNING and if the configuration matches the desired state.
// If the configuration differs, it updates the cache.
// Returns errRequeueNeeded if an asynchronous operation (create/update) was started.
func (s *Scanner) syncAnywhereCacheForZone(ctx context.Context, bucketName string, wantAC *controlpb.AnywhereCache) *anywhereCacheSyncResult {
	gotAC, err := s.storageControlClient.GetAnywhereCache(ctx, &controlpb.GetAnywhereCacheRequest{Name: wantAC.GetName()})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			if createErr := s.createAnywhereCache(ctx, bucketName, wantAC); createErr != nil {
				return &anywhereCacheSyncResult{
					err: createErr,
				}
			}
			return &anywhereCacheSyncResult{
				message: anywhereCacheAPICreating,
			}
		}
		return &anywhereCacheSyncResult{
			err: fmt.Errorf("failed to get cache: %w", err),
		}
	}

	klog.Infof("Found cache %s/%s in state %q", bucketName, wantAC.GetZone(), gotAC.GetState())
	switch strings.ToLower(gotAC.GetState()) {
	case anywhereCacheAPICreating:
		// Retry until the cache reaches a more stable state.
		return &anywhereCacheSyncResult{
			message: anywhereCacheAPICreating,
		}
	case anywhereCacheAPIRunning:
		if gotAC.GetPendingUpdate() {
			return &anywhereCacheSyncResult{
				message: anywhereCacheAPIUpdating,
			}
		}

		if s.isCacheConfigSynced(gotAC, wantAC) {
			return &anywhereCacheSyncResult{
				message: anywhereCacheAPIRunning,
				done:    true,
			}
		}

		if updateErr := s.updateAnywhereCache(ctx, bucketName, gotAC, wantAC); updateErr != nil {
			return &anywhereCacheSyncResult{
				err: updateErr,
			}
		}
		return &anywhereCacheSyncResult{
			message: anywhereCacheAPIUpdating,
		}
	default:
		// These states (PAUSED, DISABLED) were likely set by user manually.
		// We should treat them as final states. Avoid retrying, since a paused
		// cache can potentially stay paused forever and waste API calls.
		return &anywhereCacheSyncResult{
			message: gotAC.GetState(),
			done:    true,
		}
	}
}

// createAnywhereCache sends a request to create a new Anywhere Cache instance.
// It returns errRequeueNeeded to indicate that the creation process has been initiated
// and the caller should check back later.
func (s *Scanner) createAnywhereCache(ctx context.Context, bucketName string, wantAC *controlpb.AnywhereCache) error {
	klog.Infof("Anywhere Cache not found for bucket %q in zone %q, creating.", bucketName, wantAC.GetZone())
	_, err := s.storageControlClient.CreateAnywhereCache(ctx, &controlpb.CreateAnywhereCacheRequest{
		Parent:        fmt.Sprintf(`projects/_/buckets/%s`, bucketName),
		AnywhereCache: wantAC,
	})
	if err != nil {
		return fmt.Errorf("failed to create cache: %w", err)
	}
	return nil
}

// updateAnywhereCache sends a request to update an existing Anywhere Cache instance
// to match the desired configuration (wantAC).
// It checks for pending updates before issuing a new update request.
// Returns errRequeueNeeded to indicate that the update process has been initiated.
func (s *Scanner) updateAnywhereCache(ctx context.Context, bucketName string, gotAC, wantAC *controlpb.AnywhereCache) error {
	klog.Infof("Cache %s/%s exists (ttl:%v, admission_policy:%q), but want (ttl:%v, admission_policy:%q), updating.",
		bucketName, wantAC.GetZone(), gotAC.GetTtl(), gotAC.GetAdmissionPolicy(), wantAC.GetTtl(), wantAC.GetAdmissionPolicy())

	_, err := s.storageControlClient.UpdateAnywhereCache(ctx, &controlpb.UpdateAnywhereCacheRequest{
		AnywhereCache: wantAC,
		UpdateMask:    &fieldmaskpb.FieldMask{Paths: []string{anywhereCacheAPITTL, anywhereCacheAPIAdmissionPolicy}},
	})
	if err != nil {
		return fmt.Errorf("failed to update cache: %w", err)
	}
	return nil
}

// syncAnywhereCache ensures that a Google Cloud Storage Anywhere Cache is
// configured for the bucket associated with the given PersistentVolume (pv) in
// all zones within the cluster's region.
// It extracts the desired TTL and admission policy from the PV's annotations.
// For each zone, it calls syncAnywhereCacheForZone to create or update the cache as needed.
// The function is idempotent and aggregates errors from all zonal operations.
// It returns an error if any zone failed to sync (and isn't just pending),
// or errRequeueNeeded if any zone has operations in progress.
func (s *Scanner) syncAnywhereCache(ctx context.Context, pv *v1.PersistentVolume, sc *storagev1.StorageClass, anywhereCacheProvidedZones []string) (map[string]*anywhereCacheSyncResult, error) {
	if pv == nil || pv.Spec.CSI == nil {
		return nil, status.Error(codes.InvalidArgument, "persistent volume CSI spec cannot be nil")
	}
	bucketName := util.ParseVolumeID(pv.Spec.CSI.VolumeHandle)
	if err := util.ValidateBucketName(bucketName); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid bucket name for PV %q: %v", pv.Name, err)
	}
	anywhereCacheTTL, err := anywhereCacheTTLVal(pv, sc)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to get anywhere cache ttl for PV %q: %v", pv.Name, err)
	}
	anywhereCacheAdmissionPolicy, err := anywhereCacheAdmissionPolicyVal(pv, sc)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to get anywhere cache admission policy for PV %q: %v", pv.Name, err)
	}

	zones, err := utilGetZonesForClusterLocation(ctx, s.config.ProjectNumber, s.computeService, s.config.ClusterLocation)
	if err != nil {
		return nil, fmt.Errorf("failed to get zones for location %q: %w", s.config.ClusterLocation, err)
	}
	if len(zones) == 0 {
		return nil, fmt.Errorf("got empty zones for location %q: %w", s.config.ClusterLocation, err)
	}
	if s.storageControlClient == nil {
		return nil, status.Errorf(codes.Internal, "storage control client should not be nil")
	}

	// If specific zones are requested, validate them.
	if len(anywhereCacheProvidedZones) > 0 {
		invalidZones := []string{}
		for _, providedZone := range anywhereCacheProvidedZones {
			if !slices.Contains(zones, providedZone) {
				invalidZones = append(invalidZones, providedZone)
			}
		}
		if len(invalidZones) > 0 {
			return nil, status.Errorf(codes.InvalidArgument, "invalid anywhere cache zones for PV %q: %v, valid zones are: %v", pv.Name, invalidZones, zones)
		}
		zones = anywhereCacheProvidedZones
	} else { // User did not provide specific zones, use all available except ai zones.
		isStandardZone := func(zone string) bool {
			parts := strings.Split(zone, "-")
			suffix := parts[len(parts)-1]
			return !strings.HasPrefix(suffix, aiZoneToken)
		}
		filtered := []string{}
		for _, zone := range zones {
			if isStandardZone(zone) {
				filtered = append(filtered, zone)
			}
		}
		zones = filtered
	}

	results := make(map[string]*anywhereCacheSyncResult)
	for _, zone := range zones {
		wantAC := &controlpb.AnywhereCache{
			Name:            fmt.Sprintf("projects/_/buckets/%s/anywhereCaches/%s", bucketName, zone),
			Ttl:             anywhereCacheTTL,
			Zone:            zone,
			AdmissionPolicy: anywhereCacheAdmissionPolicy,
		}
		results[zone] = s.syncAnywhereCacheForZone(ctx, bucketName, wantAC)
	}

	return results, nil
}

func anywhereCacheZonesVal(pv *v1.PersistentVolume, sc *storagev1.StorageClass) ([]string, bool) {
	zonesStr := profilesutil.AttributeWithSCFallback(pvVolumeAttributes(pv), sc, anywhereCacheZonesKey, defaultAnywhereCacheZonesVal)
	zonesStr = strings.ReplaceAll(zonesStr, " ", "")
	if strings.ToLower(zonesStr) == "none" {
		// Disable Anywhere Cache if the key is not found or explicitly disabled.
		return []string{}, false
	}
	klog.Infof("Retrieved anywhere cache zones string: %q", zonesStr)
	if zonesStr == "" || zonesStr == "*" {
		// Enable Anywhere Cache on all cluster zones if the key is present but is empty or has the wildcard character.
		return []string{}, true
	}
	// Enable Anywhere Cache on user specified zones.
	return strings.Split(zonesStr, ","), true
}

// anywhereCacheTTLVal returns the value of 'anywhereCacheTTL', defaults to 1h for no value or error if invalid value is present.
func anywhereCacheTTLVal(pv *v1.PersistentVolume, sc *storagev1.StorageClass) (*durationpb.Duration, error) {
	ttl := profilesutil.AttributeWithSCFallback(pvVolumeAttributes(pv), sc, anywhereCacheTTLKey, defaultAnywhereCacheTTLVal)
	ttlAsDuration, err := time.ParseDuration(ttl)
	if err != nil {
		return nil, err
	}

	return durationpb.New(ttlAsDuration), nil
}

// anywhereCacheAdmissionPolicyVal returns the value of 'anywhereCacheAdmissionPolicy', defaulting to 'admit-on-first-miss' if no value is provided.
func anywhereCacheAdmissionPolicyVal(pv *v1.PersistentVolume, sc *storagev1.StorageClass) (string, error) {
	admissionPolicy := profilesutil.AttributeWithSCFallback(pvVolumeAttributes(pv), sc, anywhereCacheAdmissionPolicyKey, defaultAnywhereCacheAdmissionPolicyVal)
	switch admissionPolicy {
	case anywhereCacheAPIAdmitOnFirstMiss, anywhereCacheAPIAdmitOnSecondMiss:
		return admissionPolicy, nil
	default:
		return "", fmt.Errorf("invalid anywhere cache admission policy provided provided: %s, valid values are %q or %q", admissionPolicy, anywhereCacheAPIAdmitOnFirstMiss, anywhereCacheAPIAdmitOnSecondMiss)
	}
}

func (s *Scanner) scanBucket(ctx context.Context, bucketI *bucketInfo, scanTimeout time.Duration, pv *v1.PersistentVolume, sc *storagev1.StorageClass) error {
	return s.scanBucketImpl(s, ctx, bucketI, scanTimeout, pv, sc)
}

func defaultBucketAttrs(ctx context.Context, gcsClient *storage.Client, bucketName string) (*storage.BucketAttrs, error) {
	attrs, err := gcsClient.Bucket(bucketName).Attrs(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get bucket attributes for %q: %w", bucketName, err)
	}
	return attrs, nil
}

// defaultScanBucket performs a bucket scan.
// It collects the number of objects, total size.
// This function respects the provided context and the scanTimeout.
// It returns partial results if the timeout is reached (context.DeadlineExceeded).
//
// Behavior based on `only-dir` and `useBucketMetrics`:
// 1. If a directory is specified:
//   - The scan will ALWAYS use the GCS Dataflux client library for the specified directory.
//   - The `useBucketMetrics` option is IGNORED, and a warning is logged if it was true,
//     because bucket metrics cannot be scoped to a directory.
//
// 2. If no directory is specified (bucketI.dir == ""):
//   - If `useBucketMetrics` is true:
//   - Attempts to use Google Cloud Metrics first.
//   - If metrics fail or are unavailable, it falls back to scanning the ENTIRE bucket using the GCS Dataflux client library.
//   - If `useBucketMetrics` is false:
//   - Scans the ENTIRE bucket using the GCS Dataflux client library.
func defaultScanBucket(s *Scanner, ctx context.Context, bucketI *bucketInfo, scanTimeout time.Duration, pv *v1.PersistentVolume, sc *storagev1.StorageClass) error {
	useBucketMetricsStr := profilesutil.AttributeWithSCFallback(pvVolumeAttributes(pv), sc, useBucketMetricsKey, defaultUseBucketMetricsVal)
	useBucketMetrics := false
	var err error
	useBucketMetrics, err = util.ParseBool(useBucketMetricsStr)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "failed to parse bool %q for PV %q, err: %v", useBucketMetricsStr, pv.Name, err)
	}

	// Use Cloud Storage metrics if no directory is specified and bucket metrics are requested, since bucket metrics can't
	// be scoped to a target directory.
	directorySpecified := bucketI.dir != ""
	if !directorySpecified && useBucketMetrics {
		klog.Infof("PV %q: %q is true. Attempting scan with GCS Bucket Metrics first for bucket %q.", pv.Name, useBucketMetricsKey, bucketI.name)
		err := scanBucketWithMetrics(ctx, s.metricClient, bucketI)
		if err == nil {
			klog.Infof("Successfully scanned bucket %q using GCS Bucket Metrics: %d objects, %d bytes", bucketI.name, bucketI.numObjects, bucketI.totalSizeBytes)
			return nil
		}
		klog.Warningf("PV %q: Unable to scan bucket %q using GCS Bucket Metrics, falling back to Dataflux: %v", pv.Name, bucketI.name, err)
		s.eventRecorder.Eventf(pv, v1.EventTypeWarning, reasonScanOperationWarning, "Unable to scan bucket %q using GCS Bucket Metrics, falling back to Dataflux: %v", bucketI.name, err)
	}

	// Log a warning if a target directory was specified and bucket metrics were requested. Fallback to Dataflux.
	if directorySpecified && useBucketMetrics {
		klog.Warningf("PV %q: %q is true, but a specific directory %q is also specified. Bucket metrics apply to the entire bucket and cannot be scoped. Ignoring %q and scanning only the directory %q with Dataflux.", pv.Name, useBucketMetricsKey, bucketI.dir, useBucketMetricsKey, bucketI.dir)
		s.eventRecorder.Eventf(pv, v1.EventTypeWarning, reasonScanOperationWarning, "Option %q is true, but a directory %q is specified. Metrics are for the whole bucket. Scanning only directory %q with Dataflux.", useBucketMetricsKey, bucketI.dir, bucketI.dir)
	}

	// Scan the bucket with Dataflux if bucket metrics were not requested, or bucket metrics were requested, but
	// they failed or a target directory was specified.
	err = scanBucketWithDataflux(ctx, s.gcsClient, bucketI, scanTimeout, s.datafluxConfig)
	if err != nil {
		klog.Errorf("Dataflux scan failed for bucket %q, dir %q: %v", bucketI.name, bucketI.dir, err)
		return err
	}
	klog.Infof("Successfully scanned bucket %q, dir %q using Dataflux.", bucketI.name, bucketI.dir)
	return nil
}

// defaultScanBucketWithMetrics fetches bucket size and object count from Cloud Monitoring.
func defaultScanBucketWithMetrics(ctx context.Context, metricClient *monitoring.MetricClient, bucketI *bucketInfo) error {
	klog.V(6).Infof("Fetching metrics for bucket %q in project %q", bucketI.name, bucketI.projectNumber)

	objectCount, err := fetchMetricValue(ctx, metricClient, bucketI.projectNumber, bucketI, objectCountMetric)
	if err != nil {
		return fmt.Errorf("failed to fetch object count metric: %w", err)
	}

	totalBytes, err := fetchMetricValue(ctx, metricClient, bucketI.projectNumber, bucketI, totalBytesMetric)
	if err != nil {
		return fmt.Errorf("failed to fetch total bytes metric: %w", err)
	}

	bucketI.numObjects = objectCount
	bucketI.totalSizeBytes = totalBytes
	return nil
}

// fetchMetricValue retrieves the latest value for a given metric type from Cloud Monitoring.
func fetchMetricValue(ctx context.Context, metricClient *monitoring.MetricClient, projectNumber string, bucketI *bucketInfo, metricType string) (int64, error) {
	if metricClient == nil {
		return 0, status.Error(codes.Internal, "metric client is nil")
	}
	filter := fmt.Sprintf(`metric.type="%s" AND resource.type="gcs_bucket" AND resource.labels.bucket_name="%s"`, metricType, bucketI.name)

	now := time.Now()
	// Metrics are published daily, look back up to 48 hours to be safe.
	startTime := now.Add(-48 * time.Hour)
	interval := &monitoringpb.TimeInterval{
		EndTime:   timestamppb.New(now),
		StartTime: timestamppb.New(startTime),
	}

	req := &monitoringpb.ListTimeSeriesRequest{
		Name:     fmt.Sprintf("projects/%s", projectNumber),
		Filter:   filter,
		Interval: interval,
		Aggregation: &monitoringpb.Aggregation{
			AlignmentPeriod:  durationpb.New(24 * time.Hour), // Align over a day
			PerSeriesAligner: monitoringpb.Aggregation_ALIGN_NEXT_OLDER,
		},
	}

	it := metricClient.ListTimeSeries(ctx, req)
	if it == nil {
		return 0, status.Errorf(codes.Internal, "ListTimeSeries returned nil iterator for metric %q", metricType)
	}

	resp, err := it.Next()
	if err == iterator.Done {
		return 0, status.Errorf(codes.NotFound, "no time series data found for metric %q in bucket %q", metricType, bucketI.name)
	}
	if err != nil {
		return 0, status.Errorf(codes.Internal, "error iterating over time series for metric %q: %v", metricType, err)
	}

	if len(resp.Points) == 0 {
		return 0, status.Errorf(codes.NotFound, "no points found in time series for metric %q in bucket %q", metricType, bucketI.name)
	}

	latestPoint := resp.Points[0]
	if resp.ValueType == metric.MetricDescriptor_INT64 {
		return latestPoint.Value.GetInt64Value(), nil
	}
	if resp.ValueType == metric.MetricDescriptor_DOUBLE {
		return int64(latestPoint.Value.GetDoubleValue()), nil
	}

	return 0, status.Errorf(codes.Internal, "unsupported value type for metric %q: %v", metricType, resp.ValueType)
}

// defaultScanBucketWithDataflux performs a bucket scan using the GCS Dataflux library.
func defaultScanBucketWithDataflux(ctx context.Context, gcsClient *storage.Client, bucketI *bucketInfo, scanTimeout time.Duration, datafluxConfig *DatafluxConfig) error {
	klog.Infof("Starting Dataflux scan for bucket: %q, dir: %q, timeout: %q", bucketI.name, bucketI.dir, scanTimeout)
	scanCtx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()

	if datafluxConfig == nil {
		return status.Errorf(codes.Internal, "datafluxConfig is nil")
	}

	dfInput := &dataflux.ListerInput{
		BucketName:           bucketI.name,
		Parallelism:          datafluxConfig.Parallelism,
		BatchSize:            datafluxConfig.BatchSize,
		Query:                storage.Query{},
		SkipDirectoryObjects: datafluxConfig.SkipDirectoryObjects,
	}

	// Optimize resource consumption by filtering only relevant fields.
	dfInput.Query.SetAttrSelection([]string{"Name", "Size"})

	// Only scan for objects under this directory, if defined.
	if bucketI.dir != "" {
		// Ensure that the directory name ends with "/" to avoid picking up
		// files with prefixes of other directories, since GCS "nested"
		// objects are just file names with "/" in the names.
		dfInput.Query.Prefix = strings.TrimSuffix(bucketI.dir, "/") + "/"
	}

	klog.Infof("Dataflux ListerInput created: %+v", dfInput)
	df := dataflux.NewLister(gcsClient, dfInput)
	defer df.Close()

	var numObjects int64
	var totalSizeBytes int64

	accumulate := func(objects []*storage.ObjectAttrs) {
		numObjects += int64(len(objects))
		for _, obj := range objects {
			totalSizeBytes += obj.Size
		}
	}

	startTime := timeNow()
	for {
		objects, err := df.NextBatch(scanCtx)
		switch {
		case errors.Is(err, iterator.Done):
			// The scan is completed. Accumulate the last batch.
			accumulate(objects)
			klog.Infof("Dataflux listing complete for bucket %q, dir %q. Found %d objects, total size %d bytes in %q", bucketI.name, bucketI.dir, numObjects, totalSizeBytes, time.Since(startTime).Round(time.Millisecond))
			bucketI.numObjects = numObjects
			bucketI.totalSizeBytes = totalSizeBytes
			return nil
		case errors.Is(err, context.DeadlineExceeded):
			// The scan has timed out. Accumulate the last batch.
			accumulate(objects)
			klog.Warningf("Scan for bucket %q, dir %q timed out after %q: %v. Returning partial results: %d objects, %d bytes", bucketI.name, bucketI.dir, time.Since(startTime).Round(time.Millisecond), err, numObjects, totalSizeBytes)
			bucketI.numObjects = numObjects
			bucketI.totalSizeBytes = totalSizeBytes
			return context.DeadlineExceeded
		case err == nil:
			// The scan is not yet finished. Continue accumulating metadata.
			accumulate(objects)
			klog.V(6).Infof("Bucket %q, dir %q: Scanned %d objects, total size %d bytes so far", bucketI.name, bucketI.dir, numObjects, totalSizeBytes)
		default:
			return status.Errorf(codes.Internal, "error getting next batch from dataflux for bucket %q, dir %q: %v", bucketI.name, bucketI.dir, err)
		}
	}
}

// ensurePVTrackingLabel applies the PV tracking label if it's currently missing.
func (s *Scanner) ensurePVTrackingLabel(ctx context.Context, pv *v1.PersistentVolume) error {
	if err := ctx.Err(); err != nil {
		return status.Errorf(codes.Canceled, "context cancelled: %v", err)
	}
	if pv == nil {
		return status.Error(codes.Internal, "persistent volume is nil")
	}
	if _, hasTrackedLabel := pv.Labels[profileManagedLabelKey]; hasTrackedLabel {
		return nil
	}

	patchData := map[string]any{
		"metadata": map[string]any{"labels": map[string]string{profileManagedLabelKey: util.TrueStr}},
	}
	patchBytes, marshalErr := json.Marshal(patchData)
	if marshalErr != nil {
		return status.Errorf(codes.Internal, "failed to marshal label patch data for PV %q: %v", pv.Name, marshalErr)
	}
	klog.V(6).Infof("PV %q is missing the tracking label. Patching it with: %q", pv.Name, string(patchBytes))
	_, patchErr := s.config.K8SClients.K8sClient().CoreV1().PersistentVolumes().Patch(ctx, pv.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	if patchErr != nil {
		if apierrors.IsNotFound(patchErr) {
			klog.Warningf("Failed to patch PV %q because it was not found", pv.Name)
			return nil
		}
		return status.Errorf(codes.Internal, "failed to patch PV %q with label: %v", pv.Name, patchErr)
	}

	klog.V(6).Infof("Successfully added %s=%s label to PV %q", profileManagedLabelKey, util.TrueStr, pv.Name)
	return nil
}

// patchPVAnnotations updates the annotations for a given PV.
// annotationsToUpdate should contain the desired state of the annotations to be patched.
func (s *Scanner) patchPVAnnotations(ctx context.Context, pvName string, annotationsToUpdate map[string]*string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context cancelled: %w", err)
	}
	patchData := map[string]any{
		"metadata": map[string]any{"annotations": annotationsToUpdate},
	}
	patchBytes, err := json.Marshal(patchData)
	if err != nil {
		return status.Errorf(codes.Internal, "failed to marshal annotation patch data for PV %q: %v", pvName, err)
	}
	klog.V(6).Infof("Patching PV %q annotations with: %q", pvName, string(patchBytes))
	_, err = s.config.K8SClients.K8sClient().CoreV1().PersistentVolumes().Patch(ctx, pvName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			klog.Warningf("Failed to patch PV %q because it was not found", pvName)
			return nil
		}
		return status.Errorf(codes.Internal, "failed to patch PV %q annotations: %v", pvName, err)
	}
	klog.V(6).Infof("Successfully patched annotations for PV %q", pvName)
	return nil
}

// updatePVScanResult updates the PV annotations with the results of a bucket scan.
// It sets the status, number of objects, total size, and last updated time.
// It also updates the in-memory lastSuccessfulScan map.
func (s *Scanner) updatePVScanResult(ctx context.Context, pv *v1.PersistentVolume, sc *storagev1.StorageClass, bucketI *bucketInfo, scanStatus string) error {
	currentTime := timeNow()
	annotationsToUpdate := map[string]*string{
		profilesutil.AnnotationStatus:          stringPtr(scanStatus),
		profilesutil.AnnotationNumObjects:      int64Ptr(bucketI.numObjects),
		profilesutil.AnnotationTotalSize:       int64Ptr(bucketI.totalSizeBytes),
		profilesutil.AnnotationLastUpdatedTime: stringPtr(currentTime.UTC().Format(time.RFC3339)),
		profilesutil.AnnotationLocationType:    stringPtr(bucketI.locationType),
		profilesutil.AnnotationHNSEnabled:      stringPtr(fmt.Sprintf("%t", bucketI.hnsEnabled)),
	}
	klog.Infof("Updating PV %q with scan result: %+v, status: %q", pv.Name, bucketI, scanStatus)
	err := s.patchPVAnnotations(ctx, pv.Name, annotationsToUpdate)
	if err != nil {
		return fmt.Errorf("failed to update annotations on PV %q with status %q: %w", pv.Name, scanStatus, err)
	}
	klog.Infof("Successfully updated annotations on PV %q with status %q", pv.Name, scanStatus)
	if err := s.updateLastSuccessfulScanInMemory(pv, sc, currentTime); err != nil {
		return status.Errorf(codes.InvalidArgument, "failed to update lastSuccessfulScan in-memory map for PV %q: %v", pv.Name, err)
	}
	return nil
}

// updateLastSuccessfulScanInMemory updates the trackedPVs map for the given PersistentVolume.
// It records the lastScanTime and calculates the next scan time based on the resync period
// configured in the PV or StorageClass. This operation is thread-safe.
func (s *Scanner) updateLastSuccessfulScanInMemory(pv *corev1.PersistentVolume, sc *storagev1.StorageClass, lastScanTime time.Time) error {
	resyncPeriod, err := s.getDurationAttribute(pv, sc, scanResyncPeriodKey, defaultScanResyncPeriodVal)
	if err != nil {
		return fmt.Errorf("bucket scan resync period configuration error: %v", err)
	}
	s.pvMutex.Lock()
	s.trackedPVs[pv.Name] = syncInfo{
		lastSuccessfulScan: lastScanTime,
		nextScan:           lastScanTime.Add(resyncPeriod),
	}
	s.pvMutex.Unlock()
	klog.V(6).Infof("Updated lastSuccessfulScan in-memory map for PV %q to %q, next scan: %q", pv.Name, lastScanTime, lastScanTime.Add(resyncPeriod))
	return nil
}

// isZonalBucket returns a boolean, indicating whether the location type is zonal.
func isZonalBucket(locationType string) bool {
	return strings.EqualFold(locationType, bucketLocationTypeZoneKey)
}

// checkPVRelevance determines if a PersistentVolume is relevant for gcsfuse profiles and whether there is a scan pending.
// returns (bucketInfo, isScanPending, error)
// A PV is relevant if it uses the gcsfuse CSI driver and its StorageClass
// has a profile label.
// The PV is pending a scan if the current time - last scan time >= resync period or it hasn't been scanned yet, and the status is not "override"..
// This function returns a bucketInfo with the bucket name and the directory if
// relevant, otherwise, it will return nil and any error.
func (s *Scanner) checkPVRelevance(ctx context.Context, pv *v1.PersistentVolume, sc *storagev1.StorageClass) (*bucketInfo, bool, error) {
	if sc == nil || pv == nil || pv.Spec.CSI == nil || pv.Spec.CSI.Driver != csiDriverName || pv.Spec.CSI.VolumeHandle == "" {
		return nil, false, nil
	}

	scParams := sc.Parameters
	if scParams == nil {
		return nil, false, nil
	}
	if !profilesutil.IsProfile(sc) {
		klog.Warningf("profile label was not found in StorageClass %q for PV %q", sc.Name, pv.Name)
		return nil, false, nil
	}

	// Validate the bucket name before patching the PV tracking label so malformed
	// PVs are rejected without mutating cluster state or entering the node PV cache.
	bucketName := util.ParseVolumeID(pv.Spec.CSI.VolumeHandle)
	if err := util.ValidateBucketName(bucketName); err != nil {
		return nil, false, status.Errorf(codes.InvalidArgument, "invalid bucket name for PV %q: %v", pv.Name, err)
	}

	// We intentionally only patch the tracking label onto PVs that utilize the GCS Fuse Profiles feature.
	// This ensures that the Node driver (which filters its informer cache based on this label)
	// only loads precisely the metadata it needs for profiling, preventing OOM crashes in large clusters
	// that have thousands of generic GCS Fuse PVs or PDCSI PVs.
	if err := s.ensurePVTrackingLabel(ctx, pv); err != nil {
		return nil, false, fmt.Errorf("failed to ensure tracking label for PV %q: %w", pv.Name, err)
	}

	// ---- At this stage, there is clearly a customer intent to use the scanner feature, so we start logging warnings -----

	var dir string
	for _, mountOption := range pv.Spec.MountOptions {
		if val, ok := onlyDirValue(mountOption); ok {
			dir = val
			break
		}
	}

	if s.config.EnableProfilesV2 {
		// V2 does not scan buckets, so the PV needs no bucket metadata, override or rescan checks.
		return &bucketInfo{name: bucketName, dir: dir}, false, nil
	}

	bucketAttrs, err := bucketAttrs(ctx, s.gcsClient, bucketName)
	if err != nil {
		return nil, false, fmt.Errorf("failed to get bucket attributes for %q: %w", bucketName, err)
	}

	bucketI := bucketInfo{
		name:          bucketName,
		dir:           dir,
		projectNumber: fmt.Sprint(bucketAttrs.ProjectNumber),
		locationType:  bucketAttrs.LocationType,
		hnsEnabled:    bucketAttrs.HierarchicalNamespace != nil && bucketAttrs.HierarchicalNamespace.Enabled,
	}

	// Handle the override annotation, if set.
	if bucketStatus, ok := pv.Annotations[profilesutil.AnnotationStatus]; ok && bucketStatus == profilesutil.ScanOverride {
		// Enforce required annotations for override mode and validate formats.
		numObjects, totalSizeBytes, err := profilesutil.ParseOverrideStatus(pv)
		if err != nil {
			return nil, false, fmt.Errorf("failed to validate arguments for PV %q with override mode: %v", pv.Name, err)
		}

		// The PV is considered relevant but this directs syncPV and syncPod to the bypass logic.
		klog.Infof("PV %q: Override mode detected. Bypassing scan.", pv.Name)
		overrideI := bucketI
		overrideI.numObjects = numObjects
		overrideI.totalSizeBytes = totalSizeBytes
		overrideI.isOverride = true
		return &overrideI, false, nil
	}

	lastScanTime, found, err := s.calculateLastScanTime(pv, sc)
	if err != nil {
		return nil, false, fmt.Errorf("failed to calculate last scan time: %w", err)
	}

	if found {
		resyncPeriod, err := s.getDurationAttribute(pv, sc, scanResyncPeriodKey, defaultScanResyncPeriodVal)
		if err != nil {
			return nil, false, status.Errorf(codes.InvalidArgument, "bucket scan resync period configuration error: %v", err)
		}

		elapsed := timeNow().Sub(lastScanTime)

		if elapsed < resyncPeriod {
			klog.Infof("PV %q: Skipping scan, only %q elapsed since last scan, which is less than resync period %q", pv.Name, elapsed.Round(time.Second), resyncPeriod)
			return &bucketI, false, nil
		}
		klog.V(6).Infof("PV %q: Proceeding with scan, %q elapsed since last scan, resync period is %q", pv.Name, elapsed.Round(time.Second), resyncPeriod)
		return &bucketI, true, nil
	}

	// If the PV is relevant but doesn't yet have a last scan time, it hasn't been scanned yet.
	// It is unexpected that the PV has scanner annotations unless the override mode is enabled,
	// which has already been verified in the mutating webhook and verified above. This should be flagged to the user to avoid
	// unexpected behavior.
	if annotationsUsed := profilesutil.PvAnnotationIntersection(pv, []string{
		profilesutil.AnnotationStatus,
		profilesutil.AnnotationNumObjects,
		profilesutil.AnnotationTotalSize,
	}); len(annotationsUsed) > 0 {
		return nil, false, status.Errorf(codes.InvalidArgument, "scanner annotations for PV %q found in non-override mode: %+v", pv.Name, annotationsUsed)
	}

	klog.V(6).Infof("PV %q: No last scan time found in memory or annotations. Proceeding with scan", pv.Name)
	return &bucketI, true, nil
}

// calculateLastScanTime returns the last successful scan of a PV. If it doesn't exist in
// memory (e.g. first time scanning the PV), it checks the PV annotatins. The function
// returns a boolean to indicate if the value was found, otherwise, it returns an error.
func (s *Scanner) calculateLastScanTime(pv *v1.PersistentVolume, sc *storagev1.StorageClass) (time.Time, bool, error) {
	// Check if the last scan time appears in memory first.
	s.pvMutex.RLock()
	info, ok := s.trackedPVs[pv.Name]
	s.pvMutex.RUnlock()
	if ok {
		klog.V(6).Infof("PV %q: Found last scan time in memory: %v, next scan: %v", pv.Name, info.lastSuccessfulScan, info.nextScan)
		return info.lastSuccessfulScan, true, nil
	}

	// Check if the last scan time appears in the PV annotations. This
	// can happen if the controller restarted and lost the in-memory state.
	lastScanTimeFromAnnotation, ok := pv.Annotations[profilesutil.AnnotationLastUpdatedTime]
	if !ok {
		return time.Time{}, false, nil
	}
	parsedTime, err := time.Parse(time.RFC3339, lastScanTimeFromAnnotation)
	if err != nil {
		return time.Time{}, false, status.Errorf(codes.Internal, "PV %q: Failed to parse annotation %q value %q: %v", pv.Name, profilesutil.AnnotationLastUpdatedTime, lastScanTimeFromAnnotation, err)
	}
	klog.V(6).Infof("PV %q: Found last scan time in annotation: %q", pv.Name, lastScanTimeFromAnnotation)
	if err := s.updateLastSuccessfulScanInMemory(pv, sc, parsedTime); err != nil {
		return time.Time{}, false, status.Errorf(codes.InvalidArgument, "failed to update lastSuccessfulScan in-memory map for PV %q: %v", pv.Name, err)

	}
	return parsedTime, true, nil
}

// onlyDirValue parses a mount option string to extract the value of "only-dir".
// It returns the directory value and true if the prefix is found, otherwise empty string and false.
// The directory value is trimmed to exclude trailing '/'.
func onlyDirValue(s string) (string, bool) {
	prefix := "only-dir"
	// Split the string by comma to handle multiple mount options
	options := strings.Split(s, ",")

	for _, opt := range options {
		opt = strings.TrimSpace(opt)
		for _, delim := range []string{"=", ":"} {
			if strings.HasPrefix(opt, prefix+delim) {
				val := strings.TrimPrefix(opt, prefix+delim)
				return strings.TrimSuffix(val, "/"), true
			}
		}
	}
	return "", false
}

// enqueuePV enqueues a PersistentVolume.
func (s *Scanner) enqueuePV(pv *v1.PersistentVolume) {
	key, err := cache.MetaNamespaceKeyFunc(pv)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("couldn't get key for object %#v: %w", pv, err))
		return
	}
	klog.V(6).Infof("Enqueuing PV %q", key)
	s.queue.Add(pvPrefix + key)
}

// AddPV is the add event handler for PersistentVolumes.
func (s *Scanner) AddPV(obj any) {
	pv, ok := obj.(*v1.PersistentVolume)
	if !ok {
		klog.Errorf("AddFunc PV: Expected PersistentVolume but got %T", obj)
		return
	}
	klog.V(6).Infof("AddFunc PV: PV ADDED: %q", pv.Name)
	s.enqueuePV(pv)
}

// DeletePV is the event handler for PersistentVolume Delete events.
// It removes the PV from the workqueue and the internal tracking map.
func (s *Scanner) DeletePV(obj any) {
	pv, ok := obj.(*v1.PersistentVolume)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			klog.Errorf("DeleteFunc PV: Expected PV or Tombstone but got %T", obj)
			return
		}
		pv, ok = tombstone.Obj.(*v1.PersistentVolume)
		if !ok {
			klog.Errorf("DeleteFunc PV: Expected PV in Tombstone but got %T", tombstone.Obj)
			return
		}
		klog.V(6).Infof("DeleteFunc PV: PV TOMBSTONE: %q", pv.Name)
	} else {
		klog.V(6).Infof("DeleteFunc PV: PV DELETED: %q", pv.Name)
	}

	key, err := cache.MetaNamespaceKeyFunc(pv)
	if err != nil {
		klog.Errorf("DeleteFunc PV: Error mapping key from object: %v", err)
	} else {
		s.pvMutex.Lock()
		delete(s.trackedPVs, key)
		s.pvMutex.Unlock()

		klog.V(6).Infof("Removed PV %q from lastSuccessfulScan map", key)
		s.queue.Forget(pvPrefix + key)
	}
}

// enqueueTrackedPVs periodically adds all currently tracked PVs to the queue.
func (s *Scanner) enqueueTrackedPVs() {
	s.pvMutex.RLock()
	for pvName, info := range s.trackedPVs {
		// Skip entries without a scheduled next scan (a zero time would otherwise re-sync on every tick).
		if info.nextScan.IsZero() {
			continue
		}
		klog.V(6).Infof("Periodic scan: PV %q, next scan: %v, now: %v", pvName, info.nextScan, time.Now())
		if !info.nextScan.After(time.Now()) {
			klog.V(4).Infof("Periodic scan: Enqueuing tracked PV %q", pvName)
			s.queue.Add(pvPrefix + pvName)
		}
	}
	s.pvMutex.RUnlock()
}

// addPod is the add event handler for Pods.
func (s *Scanner) AddPod(obj any) {
	pod, ok := obj.(*v1.Pod)
	if !ok || pod == nil {
		klog.Errorf("AddFunc Pod: Expected Pod but got %T", obj)
		return
	}
	klog.V(6).Infof("AddFunc Pod: Pod ADDED: %q/%q", pod.Namespace, pod.Name)
	s.enqueuePod(pod)
}

// deletePod is the event handler for Pod Delete events.
func (s *Scanner) DeletePod(obj any) {
	pod, ok := obj.(*v1.Pod)
	if !ok || pod == nil {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			klog.Errorf("DeleteFunc Pod: Expected Pod or Tombstone but got %T", obj)
			return
		}
		pod, ok = tombstone.Obj.(*v1.Pod)
		if !ok {
			klog.Errorf("DeleteFunc Pod: Expected Pod in Tombstone but got %T", tombstone.Obj)
			return
		}
		klog.V(6).Infof("DeleteFunc Pod: Pod TOMBSTONE: %q/%q", pod.Namespace, pod.Name)
	} else {
		klog.V(6).Infof("DeleteFunc Pod: Pod DELETED: %q/%q", pod.Namespace, pod.Name)
	}

	key, err := cache.MetaNamespaceKeyFunc(pod)
	if err != nil {
		klog.Errorf("DeleteFunc Pod: Error mapping key from object: %v", err)
		return
	}
	klog.V(6).Infof("DeleteFunc Pod: Forgetting Pod %q from queue", key)
	s.queue.Forget(podPrefix + key)
}

// enqueuePod enqueues a Pod.
func (s *Scanner) enqueuePod(pod *v1.Pod) {
	key, err := cache.MetaNamespaceKeyFunc(pod)
	if err != nil {
		utilruntime.HandleError(fmt.Errorf("couldn't get key for object %#v: %w", pod, err))
		return
	}
	klog.V(6).Infof("Enqueuing Pod %q", key)
	s.queue.Add(podPrefix + key)
}

func (s *Scanner) getStorageClass(pv *v1.PersistentVolume) (*storagev1.StorageClass, error) {
	if pv == nil || pv.Spec.CSI == nil || pv.Spec.CSI.Driver != csiDriverName || pv.Spec.CSI.VolumeHandle == "" {
		return nil, nil
	}

	scName := pv.Spec.StorageClassName
	if scName == "" {
		return nil, nil
	}
	sc, err := s.config.K8SClients.GetSC(scName)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.Internal, "failed to get StorageClass %q for PV %q: %v", scName, pv.Name, err)
		}
		// Built-in StorageClasses can briefly disappear during upgrades.
		if profilesutil.IsBuiltInProfile(scName) {
			return nil, fmt.Errorf("%w: waiting for built-in StorageClass %q for PV %q", errRequeueNeeded, scName, pv.Name)
		}
		// If the customer specifies a "dummy" StorageClass, this must be handled gracefully. Example:
		// https://cloud.google.com/kubernetes-engine/docs/how-to/cloud-storage-fuse-csi-driver-pv#create-a-persistentvolume
		// TODO(urielguzman): Add a notificaiton map so that the PV is re-processed when the StorageClass exists.
		// We shouldn't re-process the PV indefinetely because the "dummy" StorageClass may never exist.
		// Example: https://github.com/kubernetes-csi/lib-volume-populator/blob/master/populator-machinery/controller.go#L685
		klog.Warningf("StorageClass %q not found for PV %q", scName, pv.Name)
		return nil, nil
	}
	return sc, nil
}
