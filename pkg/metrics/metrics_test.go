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

package metrics

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/clientset"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestNewMetricsManager(t *testing.T) {
	t.Run("test the metrics manager creation", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name          string
			endpoint      string
			socketDir     string
			maxCollectors int
		}{
			{
				name:          "basic options test",
				endpoint:      "/test/metrics",
				socketDir:     "/tmp/test-sockets",
				maxCollectors: 5,
			},
			{
				name:          "no collectors test",
				endpoint:      ":9920",
				socketDir:     "/gcsfuse-tmp/socket",
				maxCollectors: 0,
			},
		}

		for _, tc := range testCases {
			t.Logf("test case: %s", tc.name)

			clientset := clientset.NewFakeClientset()
			manager := NewMetricsManager(tc.endpoint, tc.socketDir, tc.maxCollectors, clientset, false).(*manager)

			if manager.metricsEndpoint != tc.endpoint {
				t.Errorf("NewMetricsManager did not set metricsEndpoint correctly. Got %q, want %q", manager.metricsEndpoint, tc.endpoint)
			}
			if manager.fuseSocketDir != tc.socketDir {
				t.Errorf("NewMetricsManager did not set fuseSocketDir correctly. Got %q, want %q", manager.fuseSocketDir, tc.socketDir)
			}
			if manager.maximumNumberOfCollectors != tc.maxCollectors {
				t.Errorf("NewMetricsManager did not set maximumNumberOfCollectors correctly. Got %d, want %d", manager.maximumNumberOfCollectors, tc.maxCollectors)
			}
			if manager.registry == nil {
				t.Errorf("NewMetricsManager did not initialize registry")
			}
			if manager.volumePublishPathRegistered == nil {
				t.Errorf("NewMetricsManager did not initialize volumePublishPathRegistered")
			}
		}
	})
}

func TestPrometheusCounters(t *testing.T) {
	pmm := NewPrometheusMetricManager(":8080", http.NewServeMux())

	tests := []struct {
		name             string
		recordMetricFn   func()
		validateMetricFn func()
	}{
		{
			name: "sync pv count returns error - should record error with status code",
			recordMetricFn: func() {
				pmm.RecordSyncPVMetric(status.Errorf(codes.Internal, "test error"))
			},
			validateMetricFn: func() {
				validatePrometheusMetric(t, pmm.syncPVCounter.WithLabelValues(codes.Internal.String()), 1)
			},
		},
		{
			name: "sync pv count returns nil - should record success with OK status code",
			recordMetricFn: func() {
				pmm.RecordSyncPVMetric(nil)
			},
			validateMetricFn: func() {
				validatePrometheusMetric(t, pmm.syncPVCounter.WithLabelValues(codes.OK.String()), 1)
			},
		},
		{
			name: "sync pod count - should record error with status code",
			recordMetricFn: func() {
				pmm.RecordSyncPodMetric(status.Errorf(codes.Aborted, "test error"))
			},
			validateMetricFn: func() {
				validatePrometheusMetric(t, pmm.syncPodCounter.WithLabelValues(codes.Aborted.String()), 1)
			},
		},
		{
			name: "sync pod count returns nil - should record success with OK status code",
			recordMetricFn: func() {
				pmm.RecordSyncPodMetric(nil)
			},
			validateMetricFn: func() {
				validatePrometheusMetric(t, pmm.syncPodCounter.WithLabelValues(codes.OK.String()), 1)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resetPrometheusMetrics(pmm)
			test.recordMetricFn()
			test.validateMetricFn()
		})
	}
}

func resetPrometheusMetrics(pmm *prometheusMetricManager) {
	pmm.syncPVCounter.Reset()
	pmm.syncPodCounter.Reset()
}

// getCountFromPrometheusCounterMetric gets the count value from a Prometheus counter metric
func getCountFromPrometheusCounterMetric(metric prometheus.Counter) (int, error) {
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(metric); err != nil {
		return 0, err
	}
	metrics, err := reg.Gather()
	if err != nil {
		return 0, err
	}

	// Should only be 1 metrics family with 1 metric.
	if len(metrics) != 1 || len(metrics[0].Metric) != 1 || metrics[0].Metric[0].Counter == nil || metrics[0].Metric[0].Counter.Value == nil {
		return 0, fmt.Errorf("Unexpected metrics state = %v", metrics)
	}
	return int(*metrics[0].Metric[0].Counter.Value), nil
}

// validatePrometheusMetrics is a helper function to validate a Prometheus metric counter with an expected count
func validatePrometheusMetric(t *testing.T, metric prometheus.Counter, expectedCount int) {
	t.Helper()
	count, err := getCountFromPrometheusCounterMetric(metric)
	if err != nil {
		t.Fatalf("failed getCountFromCounterMetric: %v", err)
	}
	if count != expectedCount {
		t.Fatalf("failed validating metric count, expected %v, got %v", expectedCount, count)
	}
}

func TestProcessMetricsDataAsStream(t *testing.T) {
	metricsData := `
# HELP fs_ops_count The cumulative number of ops processed by the file system.
# TYPE fs_ops_count counter
fs_ops_count{fs_op="GetInodeAttributes"} 26
fs_ops_count{fs_op="LookUpInode"} 6
# HELP gcs_request_count The cumulative number of GCS requests processed along with the GCS method.
# TYPE gcs_request_count counter
gcs_request_count{gcs_method="ListObjects"} 32
gcs_request_count{gcs_method="StatObject"} 6
`
	reader := strings.NewReader(metricsData)
	count := 0
	for mf, err := range ProcessMetricsDataAsStream(reader) {
		if err != nil {
			t.Fatalf("unexpected error parsing stream: %v", err)
		}
		if *mf.Name != "fs_ops_count" && *mf.Name != "gcs_request_count" {
			t.Errorf("unexpected metric name: %s", *mf.Name)
		}
		count++
	}
	if count != 2 {
		t.Errorf("expected 2 metric families, got %d", count)
	}
}

func TestEmitMetricFamily(t *testing.T) {
	t.Parallel()

	counterType := dto.MetricType_COUNTER
	val := float64(42.0)
	name := "test_metric"
	help := "test help string"

	strPtr := func(s string) *string { return &s }

	defaultConstLabels := map[string]string{
		"pod_name":       "test-pod",
		"namespace_name": "default",
		"volume_name":    "vol-1",
		"bucket_name":    "bucket-1",
		"pod_uid":        "",
	}

	testCases := []struct {
		name           string
		constLabels    map[string]string
		metricFamily   *dto.MetricFamily
		expectedEmits  int
		expectedLabels map[string]string
	}{
		{
			name:        "counter without label conflicts",
			constLabels: defaultConstLabels,
			metricFamily: &dto.MetricFamily{
				Name: &name,
				Help: &help,
				Type: &counterType,
				Metric: []*dto.Metric{
					{
						Label: []*dto.LabelPair{
							{Name: strPtr("fs_op"), Value: strPtr("read")},
						},
						Counter: &dto.Counter{Value: &val},
					},
				},
			},
			expectedEmits: 1,
			expectedLabels: map[string]string{
				"fs_op":          "read",
				"pod_name":       "test-pod",
				"namespace_name": "default",
				"volume_name":    "vol-1",
				"bucket_name":    "bucket-1",
				"pod_uid":        "",
			},
		},
		{
			name:        "counter with conflicting labels matching constLabels",
			constLabels: defaultConstLabels,
			metricFamily: &dto.MetricFamily{
				Name: &name,
				Help: &help,
				Type: &counterType,
				Metric: []*dto.Metric{
					{
						Label: []*dto.LabelPair{
							{Name: strPtr("pod_name"), Value: strPtr("malicious_pod")},
							{Name: strPtr("fs_op"), Value: strPtr("write")},
							{Name: strPtr("pod_uid"), Value: strPtr("malicious_uid")},
						},
						Counter: &dto.Counter{Value: &val},
					},
				},
			},
			expectedEmits: 1,
			expectedLabels: map[string]string{
				"fs_op":          "write",
				"pod_name":       "test-pod",
				"namespace_name": "default",
				"volume_name":    "vol-1",
				"bucket_name":    "bucket-1",
				"pod_uid":        "",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := &metricsCollector{
				constLabels: tc.constLabels,
			}

			ch := make(chan prometheus.Metric, tc.expectedEmits+5)
			c.emitMetricFamily(tc.metricFamily, ch)
			close(ch)

			var emittedMetrics []prometheus.Metric
			for m := range ch {
				if m == nil {
					t.Errorf("received nil metric")
					continue
				}
				emittedMetrics = append(emittedMetrics, m)
			}

			if len(emittedMetrics) != tc.expectedEmits {
				t.Fatalf("emitted metrics count = %d, want %d", len(emittedMetrics), tc.expectedEmits)
			}

			if len(emittedMetrics) > 0 {
				var pb dto.Metric
				if err := emittedMetrics[0].Write(&pb); err != nil {
					t.Fatalf("failed to write metric to dto.Metric: %v", err)
				}

				gotLabels := make(map[string]string)
				for _, lp := range pb.GetLabel() {
					gotLabels[lp.GetName()] = lp.GetValue()
				}

				if diff := cmp.Diff(tc.expectedLabels, gotLabels); diff != "" {
					t.Errorf("labels mismatch (-want +got):\n%s", diff)
				}
			}
		})
	}
}

func BenchmarkEmitMetricFamily(b *testing.B) {
	name := "test_metric"
	help := "test help"
	metricType := dto.MetricType_COUNTER
	val := float64(42.0)

	var metrics []*dto.Metric
	for i := 0; i < 100; i++ {
		labelName := "foo"
		labelVal := fmt.Sprintf("bar_%d", i)
		metrics = append(metrics, &dto.Metric{
			Label: []*dto.LabelPair{
				{Name: &labelName, Value: &labelVal},
			},
			Counter: &dto.Counter{Value: &val},
		})
	}

	mf := &dto.MetricFamily{
		Name:   &name,
		Help:   &help,
		Type:   &metricType,
		Metric: metrics,
	}

	c := &metricsCollector{
		constLabels: map[string]string{
			"const_foo": "const_bar",
		},
	}

	ch := make(chan prometheus.Metric, 1000)
	done := make(chan struct{})

	go func() {
		for range ch {
		}
		close(done)
	}()

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		c.emitMetricFamily(mf, ch)
	}

	b.StopTimer()
	close(ch)
	<-done
}

func TestEmitMetricFamilySkipsInvalidMetricWithoutPanic(t *testing.T) {
	t.Parallel()

	strPtr := func(s string) *string { return &s }
	floatPtr := func(f float64) *float64 { return &f }
	counterType := dto.MetricType_COUNTER
	c := &metricsCollector{
		constLabels: map[string]string{"volume_name": "vol-1"},
	}
	mf := &dto.MetricFamily{
		Name: strPtr("fs_ops_count"),
		Help: strPtr("ops count"),
		Type: &counterType,
		Metric: []*dto.Metric{
			// Duplicate variable label name rejected by NewConstMetric: logged and skipped without panic.
			{
				Label: []*dto.LabelPair{
					{Name: strPtr("fs_op"), Value: strPtr("Read")},
					{Name: strPtr("fs_op"), Value: strPtr("Write")},
				},
				Counter: &dto.Counter{Value: floatPtr(1)},
			},
			{
				Label:   []*dto.LabelPair{{Name: strPtr("fs_op"), Value: strPtr("Open")}},
				Counter: &dto.Counter{Value: floatPtr(5)},
			},
		},
	}

	ch := make(chan prometheus.Metric, 4)
	c.emitMetricFamily(mf, ch)
	close(ch)

	if got := len(ch); got != 1 {
		t.Fatalf("expected 1 valid metric emitted, got %d", got)
	}
}

// newSocketTempDir returns a new directory under /tmp that is removed when the test ends.
// Why: t.TempDir() paths can exceed the 108-byte sun_path limit of unix domain socket addresses.
func newSocketTempDir(t *testing.T) string {
	t.Helper()

	dir, err := os.MkdirTemp("/tmp", "s")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// runningPodClientset reports every Pod as running so that collectors scrape it.
type runningPodClientset struct {
	clientset.Interface
}

func (runningPodClientset) GetPod(namespace, name string) (*corev1.Pod, error) {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}, nil
}

// newScrapeTestManager returns a manager, a CSI target path, and the matching (created) emptyDir volume directory.
func newScrapeTestManager(t *testing.T, podUID, volumeName string) (*manager, string, string) {
	t.Helper()

	targetPath := filepath.Join(newSocketTempDir(t), "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volumeName, "mount")
	volDir, err := util.PrepareEmptyDir(targetPath, true)
	if err != nil {
		t.Fatalf("PrepareEmptyDir: %v", err)
	}

	return NewMetricsManager(":0", newSocketTempDir(t), 5, runningPodClientset{}, false).(*manager), targetPath, volDir
}

// serveMetrics serves payload on the metrics socket inside volDir. The socket is bound through a short
// symlink because the kubelet path exceeds the 108-byte AF_UNIX sun_path limit.
func serveMetrics(t *testing.T, volDir, payload string) {
	t.Helper()

	shortDir := filepath.Join(newSocketTempDir(t), "v")
	if err := os.Symlink(volDir, shortDir); err != nil {
		t.Fatalf("symlink short dir: %v", err)
	}
	ln, err := net.Listen("unix", filepath.Join(shortDir, SocketName))
	if err != nil {
		t.Fatalf("failed to listen on metrics socket: %v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, payload)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })
}

func TestDialUnixSocketNoFollowSymlinkBypassAndHappyPath(t *testing.T) {
	t.Parallel()

	// Decoy HTTP server simulating a privileged host Unix domain socket (e.g., containerd.sock).
	decoyDir := newSocketTempDir(t)
	decoySockPath := filepath.Join(decoyDir, SocketName)
	decoyLn, err := net.Listen("unix", decoySockPath)
	if err != nil {
		t.Fatalf("failed to listen on decoy socket: %v", err)
	}
	var decoyHits atomic.Int32
	decoySrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			decoyHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("# TYPE decoy_metric counter\ndecoy_metric 1\n"))
		}),
	}
	go func() { _ = decoySrv.Serve(decoyLn) }()
	t.Cleanup(func() { decoySrv.Close() })

	// Helper to build a fake kubelet emptyDir root: <tmp>/gke-gcsfuse-tmp/.volumes/<vol>
	setupEmptyDirRoot := func(t *testing.T) string {
		t.Helper()
		base := newSocketTempDir(t)
		root := filepath.Join(base, util.SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(root, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", root, err)
		}
		return root
	}

	t.Run("symlinked_metrics_sock_rejected", func(t *testing.T) {
		root := setupEmptyDirRoot(t)
		volDir := filepath.Join(root, util.EmptyDirVolumesSubdir, "vol-a")
		if err := os.MkdirAll(volDir, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", volDir, err)
		}
		if err := os.Symlink(decoySockPath, filepath.Join(volDir, SocketName)); err != nil {
			t.Fatalf("symlink metrics.sock: %v", err)
		}

		conn, err := dialUnixSocketNoFollow(t.Context(), volDir, SocketName)
		if err == nil {
			conn.Close()
			t.Fatal("expected dial to reject symlinked metrics.sock, got nil error")
		}
		if !util.IsSymlinkError(err) {
			t.Errorf("expected symlink error, got: %v", err)
		}
	})

	t.Run("symlinked_volume_dir_rejected", func(t *testing.T) {
		root := setupEmptyDirRoot(t)
		volumesDir := filepath.Join(root, util.EmptyDirVolumesSubdir)
		if err := os.MkdirAll(volumesDir, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", volumesDir, err)
		}
		volDir := filepath.Join(volumesDir, "vol-b")
		if err := os.Symlink(decoyDir, volDir); err != nil {
			t.Fatalf("symlink vol dir: %v", err)
		}

		conn, err := dialUnixSocketNoFollow(t.Context(), volDir, SocketName)
		if err == nil {
			conn.Close()
			t.Fatal("expected dial to reject symlinked volume dir, got nil error")
		}
		if !util.IsSymlinkError(err) {
			t.Errorf("expected symlink error, got: %v", err)
		}
	})

	t.Run("symlinked_volumes_dir_rejected", func(t *testing.T) {
		root := setupEmptyDirRoot(t)
		decoyParent := newSocketTempDir(t)
		if err := os.Symlink(decoyDir, filepath.Join(decoyParent, "vol-c")); err != nil {
			t.Fatalf("symlink decoy child: %v", err)
		}
		volumesDir := filepath.Join(root, util.EmptyDirVolumesSubdir)
		if err := os.Symlink(decoyParent, volumesDir); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}

		volDir := filepath.Join(volumesDir, "vol-c")
		conn, err := dialUnixSocketNoFollow(t.Context(), volDir, SocketName)
		if err == nil {
			conn.Close()
			t.Fatal("expected dial to reject symlinked .volumes dir, got nil error")
		}
		if !util.IsSymlinkError(err) {
			t.Errorf("expected symlink error, got: %v", err)
		}

		// Also verify end-to-end through the collector scrape that decoy receives zero requests.
		mm, targetPath, volDir := newScrapeTestManager(t, "uid-c", "vol-c")
		if err := os.RemoveAll(filepath.Dir(volDir)); err != nil {
			t.Fatalf("remove .volumes: %v", err)
		}
		if err := os.Mkdir(filepath.Dir(volDir), 0o750); err != nil {
			t.Fatalf("mkdir .volumes: %v", err)
		}
		// Register while the path is clean, then swap .volumes for a symlink to the decoy.
		mm.RegisterMetricsCollector(targetPath, "default", "evil-pod", "bucket-c", "node-1")
		if err := os.Remove(filepath.Dir(volDir)); err != nil {
			t.Fatalf("remove .volumes: %v", err)
		}
		if err := os.Symlink(decoyParent, filepath.Dir(volDir)); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}
		if mm.volumePublishPathRegistered.Len() != 1 {
			t.Fatalf("expected the collector to be registered")
		}
		mfs, err := mm.registry.Gather()
		if err != nil {
			t.Fatalf("Gather failed: %v", err)
		}
		if len(mfs) != 0 {
			t.Errorf("decoy metric leaked into scrape output: %v", mfs)
		}
	})

	t.Run("static_pv_named_gke_gcsfuse_tmp_symlinked_volumes_rejected", func(t *testing.T) {
		root := setupEmptyDirRoot(t)
		decoyParent := newSocketTempDir(t)
		if err := os.Symlink(decoyDir, filepath.Join(decoyParent, util.SidecarContainerTmpVolumeName)); err != nil {
			t.Fatalf("symlink decoy child: %v", err)
		}
		volumesDir := filepath.Join(root, util.EmptyDirVolumesSubdir)
		if err := os.Symlink(decoyParent, volumesDir); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}

		volDir := filepath.Join(volumesDir, util.SidecarContainerTmpVolumeName)
		conn, err := dialUnixSocketNoFollow(t.Context(), volDir, SocketName)
		if err == nil {
			conn.Close()
			t.Fatal("expected dial to reject symlinked .volumes for static PV named gke-gcsfuse-tmp, got nil error")
		}
		if !util.IsSymlinkError(err) {
			t.Errorf("expected symlink error, got: %v", err)
		}
	})

	t.Run("regular_file_not_socket_rejected", func(t *testing.T) {
		root := setupEmptyDirRoot(t)
		volDir := filepath.Join(root, util.EmptyDirVolumesSubdir, "vol-reg")
		if err := os.MkdirAll(volDir, 0o750); err != nil {
			t.Fatalf("mkdir %q: %v", volDir, err)
		}
		if err := os.WriteFile(filepath.Join(volDir, SocketName), []byte("not a socket"), 0o600); err != nil {
			t.Fatalf("write regular file: %v", err)
		}

		conn, err := dialUnixSocketNoFollow(t.Context(), volDir, SocketName)
		if err == nil {
			conn.Close()
			t.Fatal("expected dial to reject regular file, got nil error")
		}
		if !strings.Contains(err.Error(), "not a Unix domain socket") {
			t.Errorf("expected non-socket error, got: %v", err)
		}
	})

	if hits := decoyHits.Load(); hits != 0 {
		t.Errorf("decoy host socket received %d requests, want 0", hits)
	}

	t.Run("happy_path_legitimate_socket_in_emptydir", func(t *testing.T) {
		mm, targetPath, volDir := newScrapeTestManager(t, "uid-ok", "vol-ok")
		serveMetrics(t, volDir, "# TYPE fs_ops_count counter\nfs_ops_count{fs_op=\"Read\"} 9\n")
		mm.RegisterMetricsCollector(targetPath, "default", "good-pod", "bucket-ok", "node-1")

		mfs, err := mm.registry.Gather()
		if err != nil {
			t.Fatalf("Gather failed: %v", err)
		}
		if len(mfs) != 1 || mfs[0].GetName() != "fs_ops_count" {
			t.Errorf("expected fs_ops_count from legitimate socket, got %v", mfs)
		}
	})
}

func TestScrapeResponseSizeCap(t *testing.T) {
	t.Parallel()

	// Exceeds maxMetricsResponseBytes (4 MiB).
	body := "# HELP fs_ops_count " + strings.Repeat("a", maxMetricsResponseBytes+1024) + "\n" +
		"# TYPE fs_ops_count counter\nfs_ops_count{fs_op=\"Read\"} 1\n"

	// ProcessMetricsData itself remains uncapped; wrapping with limitedMetricsReader (as Collect does) enforces the cap.
	if _, err := ProcessMetricsData(strings.NewReader(body)); err != nil {
		t.Errorf("ProcessMetricsData(direct >4 MiB text) unexpected error: %v", err)
	}
	_, err := ProcessMetricsData(newLimitedMetricsReader(strings.NewReader(body), maxMetricsResponseBytes))
	if !errors.Is(err, errMetricsResponseTooLarge) {
		t.Errorf("ProcessMetricsData(limited >4 MiB text) err = %v, want %v", err, errMetricsResponseTooLarge)
	}

	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			mm, targetPath, volDir := newScrapeTestManager(t, "uid-big", "vol-big")
			mm.streamMetrics = stream
			serveMetrics(t, volDir, body)
			mm.RegisterMetricsCollector(targetPath, "default", "pod-big", "bucket-big", "node-1")
			mfs, err := mm.registry.Gather()
			if err != nil {
				t.Fatalf("Gather failed: %v", err)
			}
			if len(mfs) != 0 {
				t.Errorf("expected oversized response to be dropped, got %d families", len(mfs))
			}
		})
	}
}

func TestHostileMetricsPayloadZeroPanics(t *testing.T) {
	t.Parallel()

	hostilePayloads := []struct {
		name    string
		payload string
	}{
		{
			name: "colliding_const_labels",
			payload: `# TYPE fs_ops_count counter
fs_ops_count{pod_name="evil",namespace_name="evil",volume_name="evil",bucket_name="evil",pod_uid="evil",fs_op="Read"} 1
`,
		},
		{
			name:    "duplicate_variable_labels",
			payload: "# TYPE fs_ops_count counter\nfs_ops_count{fs_op=\"a\",fs_op=\"b\"} 1\n",
		},
		{
			name:    "invalid_metric_name_syntax",
			payload: "123-not-a-valid-metric{pod_name=\"evil\"} 1\n",
		},
		{
			name: "nan_and_malformed_histogram",
			payload: `# TYPE fs_ops_latency histogram
fs_ops_latency_bucket{pod_name="evil",le="NaN"} 1
fs_ops_latency_bucket{pod_name="evil",le="1"} 5
fs_ops_latency_sum{pod_name="evil"} NaN
fs_ops_latency_count{pod_name="evil"} 5
`,
		},
	}

	for _, tc := range hostilePayloads {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mm, targetPath, volDir := newScrapeTestManager(t, "uid-hostile", "real-vol")
			serveMetrics(t, volDir, tc.payload)
			mm.RegisterMetricsCollector(targetPath, "default", "real-pod", "real-bucket", "node-1")

			// A panic in the collector goroutine crashes the test binary.
			mfs, err := mm.registry.Gather()
			if err != nil {
				t.Fatalf("registry.Gather() returned unexpected error: %v", err)
			}
			constLabelNames := map[string]bool{"pod_name": true, "namespace_name": true, "volume_name": true, "bucket_name": true, "pod_uid": true}
			for _, mf := range mfs {
				for _, m := range mf.GetMetric() {
					for _, lp := range m.GetLabel() {
						if constLabelNames[lp.GetName()] && lp.GetValue() == "evil" {
							t.Errorf("registry.Gather() leaked attacker constLabel %s=%q", lp.GetName(), lp.GetValue())
						}
					}
				}
			}
		})
	}
}
