/*
Copyright 2018 The Kubernetes Authors.
Copyright 2024 Google LLC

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

package metrics

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protodelim"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/clientset"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

const (
	SocketName = "metrics.sock"

	metricsPath           = "/metrics"
	unixURL               = "http://unix/"
	contentTypeHeader     = "Content-Type"
	contentEncodingHeader = "Content-Encoding"
	acceptEncodingHeader  = "Accept-Encoding"
	acceptHeader          = "Accept"

	controllerTypeJobSet          = "jobset"
	controllerTypeLeaderWorkerSet = "leaderworkerset"
	controllerTypeDeployment      = "deployment"
	controllerTypeReplicaSet      = "replicaset"
	controllerTypeStatefulSet     = "statefulset"
	controllerTypeDaemonSet       = "daemonset"

	podTemplateHashLabel         = "pod-template-hash"
	rolloutsPodTemplateHashLabel = "rollouts-pod-template-hash"
	jobSetNameLabel              = "jobset.sigs.k8s.io/jobset-name"
	leaderWorkerSetNameLabel     = "leaderworkerset.sigs.k8s.io/name"

	// scrapeTimeoutHeader is set by Prometheus scrapers to the configured scrape_timeout in seconds.
	scrapeTimeoutHeader = "X-Prometheus-Scrape-Timeout-Seconds"

	// metricsServerWriteTimeout is the WriteTimeout of the node driver metrics HTTP server.
	metricsServerWriteTimeout = 10 * time.Second

	// defaultSequentialMetricsBudget is the default overall time budget for scraping all mounts
	// sequentially when the scraper does not advertise its timeout via scrapeTimeoutHeader.
	// Why: Mounts are scraped sequentially, so the total latency grows with the number of mounts. The
	// GKE metrics collector scrapes this endpoint every 60s with a 45s timeout (3/4 of the interval) and
	// does not send scrapeTimeoutHeader, so the budget is kept below 45s. Prometheus scrapers send
	// scrapeTimeoutHeader, which lowers the budget to fit their scrape_timeout. The per-request write
	// deadline is extended to match, overriding metricsServerWriteTimeout.
	defaultSequentialMetricsBudget = 30 * time.Second

	// sequentialMetricsWriteSlack is the extra time, beyond the sequential budget, allowed for flushing
	// the encoder and gzip writer after the last mount has been scraped.
	sequentialMetricsWriteSlack = 2 * time.Second

	// mountScrapeTimeout is the maximum time allowed for scraping the metrics of a single mount.
	mountScrapeTimeout = 5 * time.Second

	// maxMetricFamilyBytes is the maximum wire size of a single delimited protobuf MetricFamily message
	// accepted from a sidecar metrics endpoint.
	maxMetricFamilyBytes = 2 << 20 // 2 MiB

	// maxMetricsResponseBytes is the maximum total HTTP response body size accepted from a single
	// sidecar metrics scrape (across both protobuf and text formats) to bound node-driver memory.
	maxMetricsResponseBytes = 4 << 20 // 4 MiB
)

var errMetricsResponseTooLarge = fmt.Errorf("metrics response exceeds maximum allowed size of %d bytes", maxMetricsResponseBytes)

// limitedMetricsReader enforces a hard cap on bytes read from a sidecar metrics response body,
// returning errMetricsResponseTooLarge as soon as the stream exceeds limit bytes.
type limitedMetricsReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

func newLimitedMetricsReader(r io.Reader, limit int64) *limitedMetricsReader {
	return &limitedMetricsReader{r: r, remaining: limit}
}

func (l *limitedMetricsReader) Read(p []byte) (int, error) {
	if l.exceeded {
		return 0, errMetricsResponseTooLarge
	}
	if len(p) == 0 {
		return 0, nil
	}
	if int64(len(p)) > l.remaining+1 {
		p = p[:l.remaining+1]
	}
	n, err := l.r.Read(p)
	if int64(n) > l.remaining {
		l.remaining = 0
		l.exceeded = true
		return 0, errMetricsResponseTooLarge
	}
	l.remaining -= int64(n)
	return n, err
}

var gzipPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(nil)
	},
}

var bufioReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReader(nil)
	},
}

// metricsAcceptHeader is the Accept header sent to the sidecar when scraping a mount's metrics.
// Why: The protobuf delimited format is preferred because it can be decoded one MetricFamily message
// at a time (see decodeMetricFamilies), so a mount's metrics can be processed without an
// application-level text parser and without holding the whole response in memory. The text format is
// accepted as a fallback, e.g. for sidecars that do not forward the Accept header to gcsfuse (promhttp),
// which then reply with text.
var metricsAcceptHeader = string(expfmt.NewFormat(expfmt.TypeProtoDelim)) + ";q=1.0, " + string(expfmt.NewFormat(expfmt.TypeTextPlain)) + ";q=0.5"

type Manager interface {
	InitializeHTTPHandler()
	RegisterMetricsCollector(mountPath, podNamespace, podName, bucketName, nodeName, emptyDirBasePath, podUID, volumeName, k8sControllerType, k8sControllerName string)
	UnregisterMetricsCollector(mountPath, nodeName, podUID, volumeName string)
}

type manager struct {
	registry                         *prometheus.Registry
	metricsEndpoint                  string
	fuseSocketDir                    string
	clientset                        clientset.Interface
	streamMetrics                    bool
	enableGcsFuseVolumeMetricsSchema bool
	// sequentialMetrics (--sequential-metrics-export) enables sequentialMetricsHandler, which scrapes and
	// encodes mounts sequentially instead of using prometheus.Registry.Gather().
	sequentialMetrics bool
	// sequentialMetricsBudget is the overall time budget for scraping all mounts in sequentialMetricsHandler.
	sequentialMetricsBudget time.Duration
	// sequentialMountScrapeTimeout is the maximum time allowed for scraping a single mount in
	// sequentialMetricsHandler. Defaults to mountScrapeTimeout.
	sequentialMountScrapeTimeout time.Duration
	// sequentialStartIndex returns the index of the mount at which a sequentialMetricsHandler request starts
	// scraping, given the number of mounts. Defaults to rand.IntN; overridden in tests.
	sequentialStartIndex func(n int) int
	// sequentialScrapeSlot allows only one sequentialMetricsHandler request to scrape mounts at a time.
	// Why: Each in-flight request holds up to one mount's parsed metrics (or one metric family when
	// streamMetrics is enabled), so concurrent requests (e.g. from several scrapers) would multiply
	// the peak memory that sequential scraping is meant to bound.
	sequentialScrapeSlot chan struct{}

	maximumNumberOfCollectors int
	volumeMountPathRegistered sets.Set[string]
	collectors                []*metricsCollector
	mutex                     sync.Mutex
}

func NewMetricsManager(metricsEndpoint, fuseSocketDir string, maximumNumberOfCollectors int, clientset clientset.Interface, streamMetrics, sequentialMetrics, enableGcsFuseVolumeMetricsSchema bool) Manager {
	mm := &manager{
		registry:                         prometheus.NewRegistry(),
		metricsEndpoint:                  metricsEndpoint,
		fuseSocketDir:                    fuseSocketDir,
		clientset:                        clientset,
		streamMetrics:                    streamMetrics,
		enableGcsFuseVolumeMetricsSchema: enableGcsFuseVolumeMetricsSchema,
		sequentialMetrics:                sequentialMetrics,
		sequentialMetricsBudget:          defaultSequentialMetricsBudget,
		sequentialMountScrapeTimeout:     mountScrapeTimeout,
		sequentialStartIndex:             rand.IntN,
		sequentialScrapeSlot:             make(chan struct{}, 1),
		volumeMountPathRegistered:        sets.Set[string]{},
		maximumNumberOfCollectors:        maximumNumberOfCollectors,
		mutex:                            sync.Mutex{},
	}

	return mm
}

// snapshotCollectors returns the registered collectors in registration order.
func (mm *manager) snapshotCollectors() []*metricsCollector {
	mm.mutex.Lock()
	defer mm.mutex.Unlock()

	return slices.Clone(mm.collectors)
}

func (mm *manager) metricsHandler() http.Handler {
	// Why: When sequentialMetrics (--sequential-metrics-export) is enabled, promhttp.HandlerFor(mm.registry, ...)
	// is not used, because prometheus.Registry.Gather() runs all registered mount collectors concurrently and
	// holds every mount's *dto.MetricFamily objects in memory before writing the HTTP response, so its peak
	// memory grows with the number of mounts. Instead, sequentialMetricsHandler scrapes and encodes mounts one
	// at a time, and only one such request runs at a time, bounding peak memory to roughly one mount's parsed
	// metrics, or to roughly one metric family when streamMetrics (--stream-metrics-export) is also enabled,
	// since then each mount's response is parsed and encoded one family at a time.
	if mm.sequentialMetrics {
		return http.HandlerFunc(mm.sequentialMetricsHandler)
	}
	return promhttp.HandlerFor(mm.registry, promhttp.HandlerOpts{})
}

// sequentialMetricsBudgetFor returns the overall time budget for scraping all mounts for the given request.
// The configured budget is further capped by the scraper's own timeout, if advertised.
func (mm *manager) sequentialMetricsBudgetFor(header http.Header) time.Duration {
	budget := mm.sequentialMetricsBudget
	if budget <= 0 {
		budget = defaultSequentialMetricsBudget
	}
	seconds, err := strconv.ParseFloat(header.Get(scrapeTimeoutHeader), 64)
	if err != nil {
		return budget
	}
	// Leave 10% of the scraper's timeout for encoding and network transfer.
	// The comparisons are false for NaN and reject values below 1ns, infinite, and too large values,
	// which would overflow time.Duration.
	if scaled := seconds * 0.9 * float64(time.Second); scaled >= 1 && scaled < float64(budget) {
		return time.Duration(scaled)
	}
	return budget
}

// acquireSequentialScrapeSlot waits for any other sequential request to finish and returns a function that
// releases the slot, or nil if ctx expires while waiting.
func (mm *manager) acquireSequentialScrapeSlot(ctx context.Context) func() {
	if mm.sequentialScrapeSlot == nil {
		return func() {}
	}
	select {
	case mm.sequentialScrapeSlot <- struct{}{}:
		return func() { <-mm.sequentialScrapeSlot }
	case <-ctx.Done():
		return nil
	}
}

func (mm *manager) sequentialMetricsHandler(w http.ResponseWriter, r *http.Request) {
	// Why: Mounts are scraped one after another, so the total latency is the sum of all mounts' latencies.
	// Bound the whole scrape by an overall budget that fits inside the scraper's timeout, and extend this
	// request's write deadline to the budget plus sequentialMetricsWriteSlack, overriding the server-wide
	// WriteTimeout (metricsServerWriteTimeout), which is shorter than the default budget. Once the budget
	// is used up, the remaining mounts are skipped so that a partial but well-formed response is
	// delivered instead of a truncated body or a dropped connection. The server
	// WriteTimeout does not cancel r.Context(), so the budget is enforced through a derived context.
	budget := mm.sequentialMetricsBudgetFor(r.Header)
	deadline := time.Now().Add(budget)
	if err := http.NewResponseController(w).SetWriteDeadline(deadline.Add(sequentialMetricsWriteSlack)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		klog.V(4).Infof("failed to set write deadline for sequential metrics response: %v", err)
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()

	// Wait for any other sequential request to finish. The wait counts against this request's budget.
	releaseSlot := mm.acquireSequentialScrapeSlot(ctx)
	if releaseSlot == nil {
		if r.Context().Err() == nil {
			klog.Warningf("sequential metrics budget %v exhausted while waiting for another metrics request to finish", budget)
			http.Error(w, "timed out waiting for another metrics request to finish", http.StatusServiceUnavailable)
		}
		return
	}
	defer releaseSlot()

	contentType := expfmt.Negotiate(r.Header)
	w.Header().Set(contentTypeHeader, string(contentType))

	var out io.Writer = w
	if acceptsGzip(r.Header) {
		w.Header().Set(contentEncodingHeader, "gzip")
		gz := gzipPool.Get().(*gzip.Writer)
		gz.Reset(w)
		defer func() {
			_ = gz.Close()
			gz.Reset(io.Discard)
			gzipPool.Put(gz)
		}()
		out = gz
	}

	fe := newFamilyEncoder(out, contentType)
	defer func() { _ = fe.close() }()

	mm.encodeCollectorsSequentially(ctx, r.Context(), fe, budget)
}

func (mm *manager) encodeCollectorsSequentially(ctx, reqCtx context.Context, fe *familyEncoder, budget time.Duration) {
	collectors := mm.snapshotCollectors()
	n := len(collectors)
	if n == 0 {
		return
	}
	// Why: Start at a random mount on every request. When the budget is exhausted (e.g. by many mounts or
	// hung sidecars), the remaining mounts are skipped. With a fixed starting mount, the same tail mounts
	// would be skipped on every scrape and their metrics would never be exported. A random start gives
	// every mount the same chance of being scraped, without any state shared across requests, and a hung
	// sidecar cannot repeatedly use up the budget ahead of the same mounts.
	start := mm.sequentialStartIndex(n)
	perMountTimeout := mm.perMountScrapeTimeout()
	for i := range n {
		c := collectors[(start+i)%n]
		// The per-mount scrape timeout is derived from ctx, so it is also capped at the remaining budget.
		completed, err := c.encodeMetricFamilies(ctx, perMountTimeout, fe)
		if err != nil || reqCtx.Err() != nil {
			return
		}
		if ctx.Err() != nil {
			// The budget ran out while (or right after) scraping this mount. If its scrape did not
			// complete, its metrics were at least partially dropped, so report it as skipped as well.
			skipped := n - i - 1
			if !completed {
				skipped++
			}
			if skipped > 0 {
				klog.Warningf("sequential metrics budget %v exhausted, skipping metrics of %d out of %d mounts", budget, skipped, n)
			}
			return
		}
	}
}

// perMountScrapeTimeout returns the maximum time allowed for scraping a single mount sequentially.
// Each mount gets the per-mount timeout (by default the same mountScrapeTimeout as the Gather()/registry
// path), capped at the remaining budget via the request context.
// Why: Splitting the remaining budget evenly across the remaining mounts would give early mounts only a
// tiny slice on nodes with many mounts, so healthy but slightly slower sidecars would be canceled and
// dropped even though fast mounts leave most of the budget unused. Hung sidecars are instead bounded by
// the per-mount timeout and the overall budget, and the random starting mount in sequentialMetricsHandler
// ensures that the mounts skipped after the budget is exhausted vary across requests.
func (mm *manager) perMountScrapeTimeout() time.Duration {
	if mm.sequentialMountScrapeTimeout <= 0 {
		return mountScrapeTimeout
	}
	return mm.sequentialMountScrapeTimeout
}

// acceptsGzip reports whether the Accept-Encoding header accepts gzip. Like older promhttp versions, it
// ignores q-values, so "gzip;q=0" is treated as accepting gzip; real scrapers do not send it.
func acceptsGzip(header http.Header) bool {
	for _, v := range header.Values(acceptEncodingHeader) {
		for part := range strings.SplitSeq(v, ",") {
			part = strings.TrimSpace(part)
			if part == "gzip" || strings.HasPrefix(part, "gzip;") {
				return true
			}
		}
	}
	return false
}

// skipFirstLineWriter wraps an io.Writer and, while skipNextLine is set, discards bytes up to and
// including the next newline, then clears skipNextLine.
type skipFirstLineWriter struct {
	w            io.Writer
	skipNextLine bool
}

func (s *skipFirstLineWriter) Write(p []byte) (int, error) {
	if !s.skipNextLine {
		return s.w.Write(p)
	}
	idx := bytes.IndexByte(p, '\n')
	if idx == -1 {
		return len(p), nil
	}
	s.skipNextLine = false
	rest := p[idx+1:]
	if len(rest) == 0 {
		return len(p), nil
	}
	n, err := s.w.Write(rest)
	if err != nil {
		return idx + 1 + n, err
	}
	return len(p), nil
}

// familyEncoder encodes the metric families of all mounts into a single response, writing the
// metadata of each family only once.
type familyEncoder struct {
	enc expfmt.Encoder
	// sw strips the "# TYPE" line of families that were already emitted. It is nil unless the format
	// is text.
	sw           *skipFirstLineWriter
	seenFamilies map[string]dto.MetricType
}

func newFamilyEncoder(out io.Writer, contentType expfmt.Format) *familyEncoder {
	fe := &familyEncoder{seenFamilies: make(map[string]dto.MetricType)}
	if contentType.FormatType() == expfmt.TypeTextPlain {
		fe.sw = &skipFirstLineWriter{w: out}
		out = fe.sw
	}
	fe.enc = expfmt.NewEncoder(out, contentType)
	return fe
}

func (fe *familyEncoder) encode(mf *dto.MetricFamily) error {
	name := mf.GetName()
	metricType := mf.GetType()
	prevType, seen := fe.seenFamilies[name]
	if !seen {
		fe.seenFamilies[name] = metricType
		return fe.enc.Encode(mf)
	}
	if prevType != metricType {
		klog.Errorf("metric family %q has conflicting type %v (already emitted as %v), skipping", name, metricType, prevType)
		return nil
	}
	if fe.sw != nil {
		// Why: Standard Prometheus text parsers (expfmt.TextParser) reject repeated
		// "# HELP" or "# TYPE" lines for the same metric family name within a single
		// scrape payload, whereas sample lines for an already-declared metric family
		// are merged into that family. Clear Help and skip the single "# TYPE" header
		// line so subsequent mounts emit only sample lines.
		// Note: Because mounts are streamed one at a time, the text output repeats a sample
		// group per mount for each metric family, with other families in between, i.e. the
		// samples of a family are not contiguous. expfmt.TextParser and Prometheus' text
		// parser accept this, but stricter consumers may not. The protobuf delimited format,
		// where repeated MetricFamily messages are well-defined, is preferred for such consumers.
		mf.Help = nil
		fe.sw.skipNextLine = true
		defer func() { fe.sw.skipNextLine = false }()
	}
	return fe.enc.Encode(mf)
}

func (fe *familyEncoder) close() error {
	if closer, ok := fe.enc.(expfmt.Closer); ok {
		return closer.Close()
	}
	return nil
}

// InitializeHTTPHandler sets up a server and creates a handler for metrics.
func (mm *manager) InitializeHTTPHandler() {
	mux := http.NewServeMux()
	mux.HandleFunc(metricsPath, mm.metricsHandler().ServeHTTP)

	// Configure the http server and start it.
	metricServer := &http.Server{
		Addr:           mm.metricsEndpoint,
		Handler:        mux,
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   metricsServerWriteTimeout,
		MaxHeaderBytes: 1 << 20,
	}

	go func() {
		klog.Infof("metric server listening at %q", mm.metricsEndpoint)
		if err := metricServer.ListenAndServe(); err != nil {
			klog.Errorf("failed to start metric server at specified endpoint %q and path %q: %v", mm.metricsEndpoint, metricsPath, err)
		}
	}()
}

// MetricSchemaPolicy encapsulates schema-specific metric name normalization and constant label construction.
// This allows seamless, instantaneous rollback between the k8s_gcs_fuse_volume Monitored Resource schema
// and legacy k8s_pod schema without workload restarts across all 4 {CSI Driver Flag x Sidecar Binary} combinations.
type MetricSchemaPolicy struct {
	NormalizeMetricName func(name string) string
	BuildConstLabels    func(podName, podNamespace, volumeName, bucketName, controllerType, controllerName string) map[string]string
}

func isGrpcMetric(name string) bool {
	return strings.HasPrefix(strings.TrimPrefix(name, "volume_"), "grpc_")
}

// allowedSidecarMetricTypes maps each gcsfuse metric family name (ignoring any "volume_" prefix) to
// its expected type. The sidecar metrics socket lives in the pod's emptyDir, which the workload can
// write to, so families with any other name or type are dropped rather than re-exported on the node
// driver's metrics endpoint. New gcsfuse metrics need to be added here before they are exported.
var allowedSidecarMetricTypes = map[string]dto.MetricType{
	// Public gcsfuse metrics picked up by the GKE metrics collector
	// (fs_ops_latency is renamed to fs_ops_latencies under the new metrics schema).
	"fs_ops_count":                dto.MetricType_COUNTER,
	"fs_ops_error_count":          dto.MetricType_COUNTER,
	"fs_ops_latency":              dto.MetricType_HISTOGRAM,
	"fs_ops_latencies":            dto.MetricType_HISTOGRAM,
	"file_cache_read_bytes_count": dto.MetricType_COUNTER,
	"file_cache_read_count":       dto.MetricType_COUNTER,
	"file_cache_read_latencies":   dto.MetricType_HISTOGRAM,
	"gcs_download_bytes_count":    dto.MetricType_COUNTER,
	"gcs_read_bytes_count":        dto.MetricType_COUNTER,
	"gcs_read_count":              dto.MetricType_COUNTER,
	"gcs_reader_count":            dto.MetricType_COUNTER,
	"gcs_request_count":           dto.MetricType_COUNTER,
	"gcs_request_latencies":       dto.MetricType_HISTOGRAM,

	// gRPC transport metrics (GKE 1.36+).
	"grpc_client_attempt_started":      dto.MetricType_COUNTER,
	"grpc_client_call_duration":        dto.MetricType_HISTOGRAM,
	"grpc_lb_rls_default_target_picks": dto.MetricType_COUNTER,
	"grpc_lb_rls_failed_picks":         dto.MetricType_COUNTER,

	// Other gcsfuse metrics. The GKE metrics collector doesn't use these, but users may scrape them
	// from the node driver's metrics endpoint directly.
	"buffered_read_fallback_trigger_count": dto.MetricType_COUNTER,
	"buffered_read_read_latency":           dto.MetricType_HISTOGRAM,
	"fs_read_bytes_count":                  dto.MetricType_COUNTER,
	"fs_streaming_write_fallback_count":    dto.MetricType_COUNTER,
	"gcs_retry_count":                      dto.MetricType_COUNTER,
	"metadata_cache_read_count":            dto.MetricType_COUNTER,
	"metadata_cache_size":                  dto.MetricType_GAUGE,
	"read_block_sizes":                     dto.MetricType_HISTOGRAM,
}

func isAllowedSidecarMetric(metricFamily *dto.MetricFamily) bool {
	name := metricFamily.GetName()
	metricType := metricFamily.GetType()
	if metricType == dto.MetricType_GAUGE_HISTOGRAM {
		// transformMetricFamily and emitMetricFamily export gauge histograms as histograms.
		metricType = dto.MetricType_HISTOGRAM
	}
	if wantType, ok := allowedSidecarMetricTypes[strings.TrimPrefix(name, "volume_")]; ok && metricType == wantType {
		return true
	}
	klog.V(6).Infof("dropping unrecognized sidecar metric family %q of type %v", name, metricFamily.GetType())

	return false
}

func newMetricSchemaPolicy(enableGcsFuseVolumeMetricsSchema bool) MetricSchemaPolicy {
	if enableGcsFuseVolumeMetricsSchema {
		return volumeSchemaPolicy
	}
	return podSchemaPolicy
}

// volumeSchemaPolicy and podSchemaPolicy are stateless, so they are shared instead of being allocated
// for every metric family.
var (
	volumeSchemaPolicy = MetricSchemaPolicy{
		NormalizeMetricName: func(name string) string {
			name = strings.TrimPrefix(name, "volume_")
			if isGrpcMetric(name) {
				return name
			}
			if name == "fs_ops_latency" {
				name = "fs_ops_latencies"
			}
			return "volume_" + name
		},
		BuildConstLabels: func(podName, podNamespace, volumeName, bucketName, controllerType, controllerName string) map[string]string {
			return map[string]string{
				"pod_name":            podName,
				"namespace_name":      podNamespace,
				"volume_name":         volumeName,
				"bucket_name":         bucketName,
				"k8s_controller_type": controllerType,
				"k8s_controller_name": controllerName,
			}
		},
	}
	podSchemaPolicy = MetricSchemaPolicy{
		NormalizeMetricName: func(name string) string {
			name = strings.TrimPrefix(name, "volume_")
			if name == "fs_ops_latencies" {
				return "fs_ops_latency"
			}
			return name
		},
		BuildConstLabels: func(podName, podNamespace, volumeName, bucketName, _, _ string) map[string]string {
			return map[string]string{
				"pod_name":       podName,
				"namespace_name": podNamespace,
				"volume_name":    volumeName,
				"bucket_name":    bucketName,
				// Why: In the legacy k8s_pod Monitored Resource schema, emitting a non-empty runtime pod_uid
				// causes high-cardinality Monarch label explosions across Pod churn. However, omitting pod_uid
				// or any of {pod_name, namespace_name, volume_name, bucket_name} breaks override_labels in the
				// GKE Metrics Collector (SCHEMA_K8S_POD), resulting in 100% silent telemetry drops.
				"pod_uid": "",
			}
		},
	}
)

// RegisterMetricsCollector registers the metrics collector. It is idempotent to register the same collector.
func (mm *manager) RegisterMetricsCollector(mountPath, podNamespace, podName, bucketName, nodeName, emptyDirBasePath, podUID, volumeName, k8sControllerType, k8sControllerName string) {
	// Lock the number of registered collectors while we attempt to register a new collector.
	mm.mutex.Lock()
	defer mm.mutex.Unlock()

	if mm.maximumNumberOfCollectors == 0 {
		klog.Infof("could not register metrics collector for mount path %q. The metrics collector limit for node %q is set to zero.", mountPath, nodeName)
		return
	}

	// Check if we need to register collector. We register a collector when the following are met:
	// 1. There is space on the metrics pipeline for the collector to be registered.
	// 2. The metrics collector has not previously been registered (or its podUID/volumeName changed,
	//    e.g. when a shared-mount mounter pod is recreated with a new podUID at the same stagingPath).
	// If volume is already registered, do not register again unless its podUID or volumeName changed.
	// This flow can get triggered since CSI driver has republishVolume capability.
	if mm.volumeMountPathRegistered.Has(mountPath) {
		i := slices.IndexFunc(mm.collectors, func(mc *metricsCollector) bool {
			return mc.mountPath == mountPath
		})
		if i < 0 {
			return
		}
		mc := mm.collectors[i]
		if mc.podUID == podUID && mc.volumeName == volumeName {
			return
		}
		mm.registry.Unregister(mc)
		mm.collectors = slices.Delete(mm.collectors, i, i+1)
		mm.volumeMountPathRegistered.Delete(mountPath)
	}
	// If collector hasn't been registered and there's no space left, log a warning.
	if mm.maximumNumberOfCollectors > 0 && mm.volumeMountPathRegistered.Len() >= mm.maximumNumberOfCollectors {
		klog.V(4).Infof("could not register a metrics collector for mount path %q. There's already %d collectors registered on node %q.", mountPath, mm.volumeMountPathRegistered.Len(), nodeName)
		return
	}

	policy := newMetricSchemaPolicy(mm.enableGcsFuseVolumeMetricsSchema)
	constLabels := policy.BuildConstLabels(podName, podNamespace, volumeName, bucketName, k8sControllerType, k8sControllerName)
	c := newMetricsCollector(emptyDirBasePath, podNamespace, podName, podUID, volumeName, constLabels, mm.clientset, mm.streamMetrics, mm.enableGcsFuseVolumeMetricsSchema)
	c.mountPath = mountPath

	// Attempt to register new metrics collector and record success.
	if err := mm.registry.Register(c); err != nil {
		var are prometheus.AlreadyRegisteredError
		if !errors.As(err, &are) {
			klog.Errorf("failed to register metrics collector for mount path %q, bucket %q: %v", mountPath, bucketName, err)
		}
		return
	}
	mm.volumeMountPathRegistered.Insert(mountPath)
	mm.collectors = append(mm.collectors, c)
	klog.Infof("successfully registered a new metrics collector for mount path %q. There's %d collectors registered on node %q.", mountPath, mm.volumeMountPathRegistered.Len(), nodeName)
}

// UnregisterMetricsCollector unregisters the metrics collector. It is idempotent to unregister the same collector.
func (mm *manager) UnregisterMetricsCollector(mountPath, nodeName, _, _ string) {
	// Lock the number of registered collectors while we attempt to unregister a collector.
	mm.mutex.Lock()
	defer mm.mutex.Unlock()

	i := slices.IndexFunc(mm.collectors, func(mc *metricsCollector) bool {
		return mc.mountPath == mountPath
	})
	if i < 0 {
		klog.Infof("Unregister metrics collector for mount path %q is not needed since the collector is not registered.", mountPath)
		return
	}
	mc := mm.collectors[i]
	mm.registry.Unregister(mc)
	mm.collectors = slices.Delete(mm.collectors, i, i+1)
	mm.volumeMountPathRegistered.Delete(mountPath)
	klog.Infof("successfully unregistered a metrics collector for mount path %q. There's %d collectors registered on node %q.", mountPath, mm.volumeMountPathRegistered.Len(), nodeName)
}

type metricsCollector struct {
	mountPath   string
	constLabels map[string]string
	// constLabelPairs holds constLabels as label pairs sorted by name. grpcConstLabels and
	// grpcConstLabelPairs hold the constant labels of gRPC metric families, which remain on the legacy
	// k8s_pod schema when enableGcsFuseVolumeMetricsSchema is set. They are immutable and computed once
	// in newMetricsCollector, so that they are not allocated for every metric family.
	constLabelPairs                  []*dto.LabelPair
	grpcConstLabels                  map[string]string
	grpcConstLabelPairs              []*dto.LabelPair
	namespace                        string
	podName                          string
	podUID                           string
	volumeName                       string
	httpClient                       *http.Client
	clientset                        clientset.Interface
	streamMetrics                    bool
	enableGcsFuseVolumeMetricsSchema bool
}

// newMetricsCollector returns a new Collector exposing metrics read from the given emptyDir path.
func newMetricsCollector(emptyDirBasePath, namespace, podName, podUID, volumeName string, labels map[string]string, clientset clientset.Interface, streamMetrics bool, enableGcsFuseVolumeMetricsSchema bool) *metricsCollector {
	c := &metricsCollector{
		constLabels:                      labels,
		constLabelPairs:                  sortedLabelPairs(labels),
		namespace:                        namespace,
		podName:                          podName,
		podUID:                           podUID,
		volumeName:                       volumeName,
		clientset:                        clientset,
		streamMetrics:                    streamMetrics,
		enableGcsFuseVolumeMetricsSchema: enableGcsFuseVolumeMetricsSchema,
	}
	if enableGcsFuseVolumeMetricsSchema && labels != nil {
		c.grpcConstLabels = grpcConstLabels(labels)
		c.grpcConstLabelPairs = sortedLabelPairs(c.grpcConstLabels)
	}

	// Creating a new HTTP client that is configured to make HTTP requests over a unix domain socket.
	// Why: Each mount is scraped once per scrape interval, so keep-alive connections would only keep an
	// idle connection, its goroutines and buffers, and a socket open per mount between scrapes. The
	// scrape timeout is enforced through the request context in scrapeMetricFamilies.
	c.httpClient = &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialUnixSocketNoFollow(ctx, emptyDirBasePath, SocketName)
			},
		},
	}

	return c
}

// dialUnixSocketNoFollow traverses untrusted emptyDir components beneath the
// emptyDir anchor using O_NOFOLLOW, opens socketName with O_PATH|O_NOFOLLOW,
// verifies via fstat that the target inode is a Unix domain socket (S_IFSOCK),
// and connects via /proc/self/fd/<fd>.
//
// This prevents a tenant from replacing ".volumes", "<volumeName>", or
// "metrics.sock" with a symlink to a privileged host Unix socket (e.g.,
// containerd.sock or csi.sock) and avoids the 108-byte AF_UNIX sun_path limit.
func dialUnixSocketNoFollow(ctx context.Context, emptyDirBasePath, socketName string) (net.Conn, error) {
	if emptyDirBasePath == "" {
		return nil, errors.New("emptyDir base path is empty")
	}

	anchor, relDirParts, err := util.SplitDirAtEmptyDirAnchor(emptyDirBasePath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve anchor for %q: %w", emptyDirBasePath, err)
	}

	volFd, err := util.OpenDirNoFollow(anchor, relDirParts, false, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(volFd)

	sockFd, err := unix.Openat(volFd, socketName, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to open metrics socket %q in %q: %w", socketName, emptyDirBasePath, err)
	}
	defer unix.Close(sockFd)

	var st unix.Stat_t
	if err := unix.Fstat(sockFd, &st); err != nil {
		return nil, fmt.Errorf("failed to stat metrics socket %q in %q: %w", socketName, emptyDirBasePath, err)
	}
	if (st.Mode & unix.S_IFMT) == unix.S_IFLNK {
		return nil, fmt.Errorf("%w: metrics socket %q in %q", util.ErrSymlinkDetected, socketName, emptyDirBasePath)
	}
	if (st.Mode & unix.S_IFMT) != unix.S_IFSOCK {
		return nil, fmt.Errorf("security error: metrics socket %q in %q is not a Unix domain socket", socketName, emptyDirBasePath)
	}

	var d net.Dialer
	return d.DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d", sockFd))
}

// grpcConstLabels returns the constant labels of gRPC metric families given the constant labels of the
// k8s_gcs_fuse_volume schema.
func grpcConstLabels(labels map[string]string) map[string]string {
	return podSchemaPolicy.BuildConstLabels(labels["pod_name"], labels["namespace_name"], labels["volume_name"], labels["bucket_name"], "", "")
}

// sortedLabelPairs returns labels as label pairs sorted by name.
func sortedLabelPairs(labels map[string]string) []*dto.LabelPair {
	pairs := make([]*dto.LabelPair, 0, len(labels))
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		v := labels[k]
		pairs = append(pairs, &dto.LabelPair{Name: &k, Value: &v})
	}
	return pairs
}

// Describe emits the description of metrics.
// Prometheus Registry relies on this func to identify collectors.
func (c *metricsCollector) Describe(ch chan<- *prometheus.Desc) {
	// Why: Collector identity in prometheus.Registry.Register/Unregister is computed by hashing
	// the fqName and ConstLabels emitted by Describe(). This MUST remain pinned to {pod_uid: c.podUID, volume_name: c.volumeName}
	// and MUST NOT use c.constLabels (which omits pod_uid in k8s_gcs_fuse_volume mode), otherwise collectors of
	// different volumes could collide, and a collector registered again for the same volume would not be
	// detected as already registered.
	ch <- prometheus.NewDesc("gke_gcsfuse_csi_metric", "GKE GCSFuse CSI metric.", nil, map[string]string{"pod_uid": c.podUID, "volume_name": c.volumeName})
}

// Collect scrapes metrics from the sidecar and emits metrics.
func (c *metricsCollector) Collect(ch chan<- prometheus.Metric) {
	_ = c.scrapeMetricFamilies(context.Background(), mountScrapeTimeout, func(mf *dto.MetricFamily) bool {
		c.emitMetricFamily(mf, ch)
		return true
	})
}

// encodeMetricFamilies scrapes, transforms, and encodes the collector's metric families into fe.
// It returns whether the scrape completed and any encoding write error.
func (c *metricsCollector) encodeMetricFamilies(ctx context.Context, timeout time.Duration, fe *familyEncoder) (bool, error) {
	var encodeErr error
	completed := c.scrapeMetricFamilies(ctx, timeout, func(mf *dto.MetricFamily) bool {
		if !c.transformMetricFamily(mf) {
			return true
		}
		if err := fe.encode(mf); err != nil {
			klog.Errorf("failed to encode metric family %q: %v", mf.GetName(), err)
			encodeErr = err
			return false
		}
		return true
	})
	return completed, encodeErr
}

func (c *metricsCollector) isPodRunning() bool {
	if c.clientset == nil {
		return false
	}
	pod, err := c.clientset.GetPod(c.namespace, c.podName)
	if err != nil || pod == nil || pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
		klog.V(6).Infof("pod %v/%v does not exist, skip metrics scraping", c.namespace, c.podName)
		return false
	}
	return true
}

// scrapeMetricFamilies scrapes the sidecar metrics endpoint, bounded by timeout and parentCtx, and calls
// handleFamily for each parsed MetricFamily until it returns false (skipping any family whose type conflicts
// with an earlier family of the same name). It returns true only if the response was received and fully
// parsed, and handleFamily did not terminate early.
//
// The request asks for the protobuf delimited exposition format (see metricsAcceptHeader), which
// decodeMetricFamilies reads one MetricFamily message at a time. With streamMetrics (--stream-metrics-export)
// enabled, each decoded family is handled, in response order, before the next one is decoded, so that only
// one family is held in memory at a time; a message that is cut off or cannot be decoded ends the scrape,
// but the families handled before it stay handled.
//
// Otherwise, i.e. for text format responses or with streamMetrics disabled, the whole response is parsed
// before any family is handled, families are handled in name order, and nothing is handled if the response
// cannot be parsed.
func (c *metricsCollector) scrapeMetricFamilies(parentCtx context.Context, timeout time.Duration, handleFamily func(*dto.MetricFamily) bool) bool {
	if parentCtx.Err() != nil || !c.isPodRunning() {
		return false
	}

	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, unixURL, nil)
	if err != nil {
		klog.Errorf("failed to create scrape metrics request: %v", err)

		return false
	}
	req.Header.Set(acceptHeader, metricsAcceptHeader)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		klog.Errorf("failed to scrape metrics: %v", err)

		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		klog.Errorf("unexpected HTTP status: %v", resp.Status)

		return false
	}

	// Why: The Content-Type decides the decoder, so that a sidecar that ignores the Accept header and
	// replies with text is still scraped correctly.
	format := expfmt.ResponseFormat(resp.Header)
	isProto := format.FormatType() == expfmt.TypeProtoDelim
	limitedBodyReader := newLimitedMetricsReader(resp.Body, maxMetricsResponseBytes)

	if isProto && c.streamMetrics {
		seenFamilies := map[string]dto.MetricType{}
		for mf, err := range decodeMetricFamilies(limitedBodyReader) {
			if err != nil {
				klog.Errorf("failed to decode metrics data, dropping the remaining metrics of pod %v/%v volume %q: %v", c.namespace, c.podName, c.volumeName, err)

				return false
			}
			if prevType, ok := seenFamilies[mf.GetName()]; !ok {
				seenFamilies[mf.GetName()] = mf.GetType()
			} else if prevType != mf.GetType() {
				klog.Errorf("metric family %q has conflicting type %v (already decoded as %v), skipping", mf.GetName(), mf.GetType(), prevType)
				continue
			}
			if !handleFamily(mf) {
				return false
			}
		}
		return true
	}

	// Why: The whole body is parsed before any family is handled, so a mount whose body cannot be
	// parsed, e.g. because the per-mount scrape timeout cut it off mid-family, is dropped entirely,
	// at the cost of holding all of the mount's families in memory at once. For the text format this
	// is the only option: expfmt's text decoder parses the whole body into a map of all families
	// before yielding anything, and yields the family that was cut off (e.g. a histogram with
	// missing buckets) before reporting the error, so it must not be used to emit families early.
	var families map[string]*dto.MetricFamily
	if isProto {
		families, err = collectMetricFamilies(decodeMetricFamilies(limitedBodyReader))
	} else {
		families, err = ProcessMetricsData(limitedBodyReader)
	}
	if err != nil {
		klog.Errorf("failed to process metrics data, dropping metrics of pod %v/%v volume %q: %v", c.namespace, c.podName, c.volumeName, err)

		return false
	}

	for _, name := range slices.Sorted(maps.Keys(families)) {
		if !handleFamily(families[name]) {
			return false
		}
	}

	return true
}

// decodeMetricFamilies yields the MetricFamily messages read from r in the protobuf delimited
// exposition format, one message at a time, bounding each message to maxMetricFamilyBytes. A message
// that is cut off, exceeds maxMetricFamilyBytes, or cannot be decoded yields a non-nil error, which
// ends the iteration.
// Why: expfmt.NewDecoder is not used because it reads protobuf delimited messages with
// protodelim.UnmarshalOptions{MaxSize: -1}, i.e. without any bound on the size of a single message.
func decodeMetricFamilies(r io.Reader) iter.Seq2[*dto.MetricFamily, error] {
	return func(yield func(*dto.MetricFamily, error) bool) {
		br := bufioReaderPool.Get().(*bufio.Reader)
		br.Reset(r)
		defer func() {
			br.Reset(nil)
			bufioReaderPool.Put(br)
		}()
		unmarshalOpts := protodelim.UnmarshalOptions{MaxSize: maxMetricFamilyBytes}
		for {
			mf := &dto.MetricFamily{}
			err := unmarshalOpts.UnmarshalFrom(br, mf)
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				yield(nil, fmt.Errorf("failed to decode metric family: %w", err))
				return
			}
			if !yield(mf, nil) {
				return
			}
		}
	}
}

// collectMetricFamilies drains families into a map by name, returning the first error encountered.
// Repeated families are merged; a family whose type conflicts with an earlier one is skipped.
func collectMetricFamilies(families iter.Seq2[*dto.MetricFamily, error]) (map[string]*dto.MetricFamily, error) {
	collected := map[string]*dto.MetricFamily{}
	for mf, err := range families {
		if err != nil {
			return nil, err
		}
		prev, ok := collected[mf.GetName()]
		if !ok {
			collected[mf.GetName()] = mf
			continue
		}
		if prev.GetType() != mf.GetType() {
			klog.Errorf("metric family %q has conflicting type %v (already decoded as %v), skipping", mf.GetName(), mf.GetType(), prev.GetType())
			continue
		}
		prev.Metric = append(prev.Metric, mf.GetMetric()...)
	}
	return collected, nil
}

// ProcessMetricsData processes metrics that follow Prometheus text format: https://prometheus.io/docs/instrumenting/exposition_formats/,
// returning its MetricFamily.
func ProcessMetricsData(metricsReader io.Reader) (map[string]*dto.MetricFamily, error) {
	var parser expfmt.TextParser
	metricFamilies, err := parser.TextToMetricFamilies(metricsReader)
	if err != nil {
		return nil, fmt.Errorf("failed to parse metrics: %w", err)
	}

	return metricFamilies, nil
}

// resolveMetricFamilySchema returns the normalized name, and the constant labels both as a map and as
// label pairs sorted by name, of the metric family with the given name. The label pairs are nil if the
// collector was not built by newMetricsCollector (e.g. a struct literal in tests).
func (c *metricsCollector) resolveMetricFamilySchema(name string) (string, map[string]string, []*dto.LabelPair) {
	// Normalize metric names bidirectionally based on enableGcsFuseVolumeMetricsSchema to support
	// live DaemonSet rollbacks (requiresRepublish) without restarting workload mounter sidecar containers.
	// gRPC metrics remain on the legacy k8s_pod schema (unprefixed, with pod_uid="").
	effectiveSchemaEnabled := c.enableGcsFuseVolumeMetricsSchema && !isGrpcMetric(name)
	policy := newMetricSchemaPolicy(effectiveSchemaEnabled)
	normalizedName := policy.NormalizeMetricName(name)
	if !effectiveSchemaEnabled && c.enableGcsFuseVolumeMetricsSchema && c.constLabels != nil {
		if c.grpcConstLabels == nil {
			return normalizedName, grpcConstLabels(c.constLabels), nil
		}
		return normalizedName, c.grpcConstLabels, c.grpcConstLabelPairs
	}
	return normalizedName, c.constLabels, c.constLabelPairs
}

func isEmptyMetricFamily(mf *dto.MetricFamily) bool {
	return mf == nil || mf.Type == nil || mf.GetName() == "" || len(mf.GetMetric()) == 0
}

func hasValidMetricValue(metricType dto.MetricType, metric *dto.Metric) bool {
	if metric == nil {
		return false
	}
	switch metricType {
	case dto.MetricType_COUNTER:
		return metric.GetCounter() != nil
	case dto.MetricType_GAUGE:
		return metric.GetGauge() != nil
	case dto.MetricType_UNTYPED:
		return metric.GetUntyped() != nil
	case dto.MetricType_SUMMARY:
		return metric.GetSummary() != nil
	case dto.MetricType_HISTOGRAM, dto.MetricType_GAUGE_HISTOGRAM:
		return metric.GetHistogram() != nil
	default:
		return false
	}
}

// transformMetricFamily normalizes the MetricFamily name and injects constLabels directly in-place
// without allocating intermediate prometheus.Metric or prometheus.Desc wrappers.
func (c *metricsCollector) transformMetricFamily(metricFamily *dto.MetricFamily) bool {
	if isEmptyMetricFamily(metricFamily) || !isAllowedSidecarMetric(metricFamily) {
		return false
	}

	metricType := metricFamily.GetType()
	switch metricType {
	case dto.MetricType_COUNTER, dto.MetricType_GAUGE, dto.MetricType_UNTYPED, dto.MetricType_SUMMARY, dto.MetricType_HISTOGRAM:
	case dto.MetricType_GAUGE_HISTOGRAM:
		histType := dto.MetricType_HISTOGRAM
		metricFamily.Type = &histType
		metricType = histType
	default:
		klog.Errorf("unknown metric type: %v", metricType)
		return false
	}

	name, constLabels, constLabelPairs := c.resolveMetricFamilySchema(metricFamily.GetName())
	metricFamily.Name = &name
	if constLabelPairs == nil {
		// The collector was not built by newMetricsCollector, so the label pairs were not precomputed.
		constLabelPairs = sortedLabelPairs(constLabels)
	}

	metricFamily.Metric = slices.DeleteFunc(metricFamily.GetMetric(), func(metric *dto.Metric) bool {
		if !hasValidMetricValue(metricType, metric) {
			return true
		}
		metric.Label = slices.DeleteFunc(metric.GetLabel(), func(label *dto.LabelPair) bool {
			if label == nil {
				return true
			}
			_, exists := constLabels[label.GetName()]
			return exists
		})
		metric.Label = append(metric.Label, constLabelPairs...)
		// Drop sidecar-provided timestamps to match the Gather()/registry path (emitMetricFamily), which
		// never exports timestamps.
		metric.TimestampMs = nil
		return false
	})
	return len(metricFamily.GetMetric()) > 0
}

func filterVariableLabels(rawLabels []*dto.LabelPair, constLabels map[string]string) []*dto.LabelPair {
	labels := make([]*dto.LabelPair, 0, len(rawLabels))
	for _, label := range rawLabels {
		if label == nil {
			continue
		}
		if _, exists := constLabels[label.GetName()]; !exists {
			labels = append(labels, label)
		}
	}
	return labels
}

func matchesLabelNames(names []string, labels []*dto.LabelPair) bool {
	if len(names) != len(labels) {
		return false
	}
	for i, label := range labels {
		if names[i] != label.GetName() {
			return false
		}
	}
	return true
}

func summaryQuantiles(s *dto.Summary) map[float64]float64 {
	quantiles := make(map[float64]float64, len(s.GetQuantile()))
	for _, q := range s.GetQuantile() {
		if q != nil {
			quantiles[q.GetQuantile()] = q.GetValue()
		}
	}
	return quantiles
}

func histogramBuckets(h *dto.Histogram) map[float64]uint64 {
	buckets := make(map[float64]uint64, len(h.GetBucket()))
	for _, b := range h.GetBucket() {
		if b != nil {
			buckets[b.GetUpperBound()] = b.GetCumulativeCount()
		}
	}
	return buckets
}

func newConstPrometheusMetric(desc *prometheus.Desc, metricType dto.MetricType, metric *dto.Metric, labelValues []string) (prometheus.Metric, error) {
	switch metricType {
	case dto.MetricType_COUNTER:
		return prometheus.NewConstMetric(desc, prometheus.CounterValue, metric.GetCounter().GetValue(), labelValues...)
	case dto.MetricType_GAUGE:
		return prometheus.NewConstMetric(desc, prometheus.GaugeValue, metric.GetGauge().GetValue(), labelValues...)
	case dto.MetricType_UNTYPED:
		return prometheus.NewConstMetric(desc, prometheus.UntypedValue, metric.GetUntyped().GetValue(), labelValues...)
	case dto.MetricType_SUMMARY:
		s := metric.GetSummary()
		return prometheus.NewConstSummary(desc, s.GetSampleCount(), s.GetSampleSum(), summaryQuantiles(s), labelValues...)
	case dto.MetricType_HISTOGRAM, dto.MetricType_GAUGE_HISTOGRAM:
		h := metric.GetHistogram()
		return prometheus.NewConstHistogram(desc, h.GetSampleCount(), h.GetSampleSum(), histogramBuckets(h), labelValues...)
	default:
		return nil, fmt.Errorf("unknown metric type: %v", metricType)
	}
}

// emitMetricFamily iterates MetricFamily, converts metricFamily.Metric to prometheus.Metric, and emits the metric via the given chan.
func (c *metricsCollector) emitMetricFamily(metricFamily *dto.MetricFamily, ch chan<- prometheus.Metric) {
	if isEmptyMetricFamily(metricFamily) || !isAllowedSidecarMetric(metricFamily) {
		return
	}
	help := metricFamily.GetHelp()
	metricType := metricFamily.GetType()
	name, constLabels, _ := c.resolveMetricFamilySchema(metricFamily.GetName())

	var cachedDesc *prometheus.Desc
	var cachedLabelNames []string

	for _, metric := range metricFamily.GetMetric() {
		if !hasValidMetricValue(metricType, metric) {
			continue
		}
		labels := filterVariableLabels(metric.GetLabel(), constLabels)

		// Reuse cached prometheus.Desc assuming identical label ordering.
		if cachedDesc == nil || !matchesLabelNames(cachedLabelNames, labels) {
			// Cache new prometheus.Desc to reduce garbage collection overhead and expensive string formatting.
			labelNames := make([]string, len(labels))
			for i, label := range labels {
				labelNames[i] = label.GetName()
			}
			cachedDesc = prometheus.NewDesc(name, help, labelNames, prometheus.Labels(constLabels))
			cachedLabelNames = labelNames
		}

		labelValues := make([]string, len(labels))
		for i, label := range labels {
			labelValues[i] = label.GetValue()
		}

		promMetric, err := newConstPrometheusMetric(cachedDesc, metricType, metric, labelValues)
		if err != nil {
			klog.Errorf("failed to create const metric for %q: %v", name, err)
			continue
		}
		ch <- promMetric
	}
}

type PrometheusMetricManager interface {
	InitializeHTTPHandler()
	RecordSyncPVMetric(err error)
	RecordSyncPodMetric(err error)
}

type prometheusMetricManager struct {
	mux             *http.ServeMux
	metricsEndpoint string
	syncPVCounter   *prometheus.CounterVec
	syncPodCounter  *prometheus.CounterVec
}

// NewPrometheusMetricManager initializes and returns a prometheusMetricManager.
// This manager is intended to encapsulate Prometheus metric definitions
// and registrations used by this application. New metrics can be added here.
// Note that this manager is orthogonal to the metrics collector above.
// Use the metrics collector instead if your component is running on user nodes.
func NewPrometheusMetricManager(metricsEndpoint string, mux *http.ServeMux) *prometheusMetricManager {
	pmm := prometheusMetricManager{
		metricsEndpoint: metricsEndpoint,
		mux:             mux,
	}

	pmm.syncPVCounter = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "sync_pv_count",
			Help: "Number of syncPV operations",
		},
		[]string{"status_code"},
	)
	prometheus.MustRegister(pmm.syncPVCounter)

	pmm.syncPodCounter = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "sync_pod_count",
			Help: "Number of syncPod operations",
		},
		[]string{"status_code"},
	)
	prometheus.MustRegister(pmm.syncPodCounter)

	return &pmm
}

// InitializeHTTPHandler sets up a server and creates a handler for metrics.
func (pmm *prometheusMetricManager) InitializeHTTPHandler() {
	if pmm == nil || pmm.mux == nil {
		return
	}
	pmm.mux.Handle(metricsPath, promhttp.Handler())
	go func() {
		klog.Infof("ServeMux listening on HTTP endpoint %v and metrics path: %v", pmm.metricsEndpoint, metricsPath)
		err := http.ListenAndServe(pmm.metricsEndpoint, pmm.mux)
		if err != nil {
			klog.Fatalf("Failed to start HTTP server at specified endpoint and metrics path, err %v", err)
		}
	}()
}

func (pmm *prometheusMetricManager) RecordSyncPVMetric(err error) {
	if pmm == nil {
		return
	}
	pmm.syncPVCounter.WithLabelValues(GetErrorCode(err)).Inc()
}

func (pmm *prometheusMetricManager) RecordSyncPodMetric(err error) {
	if pmm == nil {
		return
	}
	pmm.syncPodCounter.WithLabelValues(GetErrorCode(err)).Inc()
}

func GetErrorCode(err error) string {
	// A nil error means success.
	if err == nil {
		return codes.OK.String()
	}

	internalErr, _ := status.FromError(err)
	code := internalErr.Code().String()
	return code
}

func resolveControllerKindAndName(kind, name string, labels map[string]string) (string, string) {
	if name == "" {
		return "", ""
	}
	switch strings.ToLower(kind) {
	case controllerTypeReplicaSet:
		if hash := labels[podTemplateHashLabel]; hash != "" && len(name) > len(hash)+1 && strings.HasSuffix(name, "-"+hash) {
			return controllerTypeDeployment, strings.TrimSuffix(name, "-"+hash)
		}
		if labels[rolloutsPodTemplateHashLabel] != "" {
			return "", ""
		}
		return controllerTypeReplicaSet, name
	case controllerTypeStatefulSet:
		return controllerTypeStatefulSet, name
	case controllerTypeDaemonSet:
		return controllerTypeDaemonSet, name
	default:
		// Unsupported or ambiguous controller types (such as Job, which may be owned by a
		// CronJob without a standard pod label) are left blank.
		return "", ""
	}
}

// ExtractK8sController resolves a pod's top-level workload controller type and name
// strictly from node-local Pod metadata (labels and controller OwnerReferences) without
// making cluster-scoped API calls. Supported controller types are jobset, leaderworkerset,
// deployment, replicaset, statefulset, and daemonset. Returns ("", "") if the pod is
// unmanaged or its top-level controller cannot be unambiguously determined from the Pod
// object (e.g., Job/CronJob or Argo Rollout ReplicaSet).
func ExtractK8sController(pod *corev1.Pod) (string, string) {
	if pod == nil {
		return "", ""
	}
	if js := pod.Labels[jobSetNameLabel]; js != "" {
		return controllerTypeJobSet, js
	}
	if lws := pod.Labels[leaderWorkerSetNameLabel]; lws != "" {
		return controllerTypeLeaderWorkerSet, lws
	}
	for _, ref := range pod.OwnerReferences {
		if ref.Controller != nil && *ref.Controller {
			return resolveControllerKindAndName(ref.Kind, ref.Name, pod.Labels)
		}
	}
	return "", ""
}
