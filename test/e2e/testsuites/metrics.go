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

package testsuites

import (
	"context"
	"fmt"
	"os"
	"strings"

	"local/test/e2e/specs"
	"local/test/e2e/utils"

	"github.com/google/uuid"
	csidriver "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/csi_driver"
	metricspkg "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/metrics"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	dto "github.com/prometheus/client_model/go"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/kubernetes/test/e2e/framework"
	e2eskipper "k8s.io/kubernetes/test/e2e/framework/skipper"
	e2evolume "k8s.io/kubernetes/test/e2e/framework/volume"
	storageframework "k8s.io/kubernetes/test/e2e/storage/framework"
	admissionapi "k8s.io/pod-security-admission/api"
)

var expectedMetricNames = []string{
	"fs_ops_count",
	"fs_ops_error_count",
	"fs_ops_latency",
	"gcs_download_bytes_count",
	"gcs_read_count",
	"gcs_read_bytes_count",
	"gcs_reader_count",
	"gcs_request_latencies",
	"file_cache_read_count",
	"file_cache_read_bytes_count",
	"file_cache_read_latencies",
}

const (
	testNameSinglePodShouldEmitMetrics                     = "single-pod-should-emit-metrics"
	testNameMultiplePodShouldEmitMetrics                   = "multiple-pod-should-emit-metrics"
	testNamePodThresholdVolumesShouldEmitMetrics           = "pod-with-threshold-volumes-should-emit-metrics"
	testNamePodExceedsThresholdVolumesShouldNotEmitMetrics = "pod-exceeds-threshold-volumes-should-not-emit-metrics"
)

var expectedGrpcMetricNames = []string{
	"grpc_client_attempt_started",
	"grpc_client_call_duration",
	"grpc_lb_rls_default_target_picks",
	"grpc_lb_rls_failed_picks",
}

// newVolumeMetricNames are emitted by GCSFuse >= utils.MinGCSFuseNewVolumeMetricsVersion.
var newVolumeMetricNames = []string{
	"fs_read_bytes_count",
	"metadata_cache_read_count",
	"metadata_cache_size",
	"read_block_sizes",
	"fs_streaming_write_fallback_count",
}

type gcsFuseCSIMetricsTestSuite struct {
	tsInfo storageframework.TestSuiteInfo
}

// InitGcsFuseCSIMetricsTestSuite returns gcsFuseCSIMetricsTestSuite that implements TestSuite interface.
func InitGcsFuseCSIMetricsTestSuite() storageframework.TestSuite {
	return &gcsFuseCSIMetricsTestSuite{
		tsInfo: storageframework.TestSuiteInfo{
			Name: "metrics",
			TestPatterns: []storageframework.TestPattern{
				storageframework.DefaultFsCSIEphemeralVolume,
				storageframework.DefaultFsPreprovisionedPV,
				storageframework.DefaultFsDynamicPV,
			},
		},
	}
}

func (t *gcsFuseCSIMetricsTestSuite) GetTestSuiteInfo() storageframework.TestSuiteInfo {
	return t.tsInfo
}

func (t *gcsFuseCSIMetricsTestSuite) SkipUnsupportedTests(_ storageframework.TestDriver, _ storageframework.TestPattern) {
}

//nolint:maintidx
func (t *gcsFuseCSIMetricsTestSuite) DefineTests(driver storageframework.TestDriver, pattern storageframework.TestPattern) {
	gcsfuseDriver, ok := driver.(*specs.GCSFuseCSITestDriver)
	if !ok {
		framework.Failf("This test requires a GCSFuseCSITestDriver but received a %T", driver)
	}

	type local struct {
		config             *storageframework.PerTestConfig
		volumeResourceList []*storageframework.VolumeResource
		artifactsDir       string
	}
	var l local
	ctx := context.Background()

	// Beware that it also registers an AfterEach which renders f unusable. Any code using
	// f must run inside an It or Context callback.
	f := framework.NewFrameworkWithCustomTimeouts("metrics", storageframework.GetDriverTimeouts(driver))
	f.NamespacePodSecurityEnforceLevel = admissionapi.LevelPrivileged

	init := func(volumeNumber int, configPrefix ...string) {
		l = local{}
		l.config = driver.PrepareTest(ctx, f)
		if len(configPrefix) > 0 {
			l.config.Prefix = configPrefix[0]
		}

		l.volumeResourceList = []*storageframework.VolumeResource{}
		for range volumeNumber {
			l.volumeResourceList = append(l.volumeResourceList, storageframework.CreateVolumeResource(ctx, driver, l.config, pattern, e2evolume.SizeRange{}))
		}

		l.artifactsDir = "../../_artifacts"
		if dir, ok := os.LookupEnv("ARTIFACTS"); ok {
			l.artifactsDir = dir
		}
	}

	cleanup := func() {
		var cleanUpErrs []error
		for _, vr := range l.volumeResourceList {
			cleanUpErrs = append(cleanUpErrs, vr.CleanupResource(ctx))
		}
		err := utilerrors.NewAggregate(cleanUpErrs)
		framework.ExpectNoError(err, "while cleaning up")
	}

	hasMetricsCardinalityFixes := func() bool {
		gcsfuseVersionStr := specs.GetGCSFuseVersion()
		_, branch := utils.GCSFuseBranch(gcsfuseVersionStr)
		if branch == utils.MasterBranchName {
			return true
		}

		if gcsfuseVersionStr == "" {
			return false
		}

		gcsfuseVersion := version.MustParseSemantic(gcsfuseVersionStr)

		return gcsfuseVersion.AtLeast(version.MustParseSemantic(utils.MinGCSFuseMetricsCardinalityFixesVersion))
	}
	hasMetricsCardFixes := hasMetricsCardinalityFixes()

	hasNewMetricsSchema := func() bool {
		gcsfuseVersionStr := specs.GetGCSFuseVersion()
		_, branch := utils.GCSFuseBranch(gcsfuseVersionStr)
		if branch == utils.MasterBranchName {
			return true
		}

		if gcsfuseVersionStr == "" {
			return false
		}

		gcsfuseVersion := version.MustParseSemantic(gcsfuseVersionStr)

		return gcsfuseVersion.AtLeast(version.MustParseSemantic(utils.MinGCSFuseNewMetricsSchemaVersion))
	}
	useNewMetricsSchema := hasNewMetricsSchema()

	hasNewVolumeMetrics := func() bool {
		gcsfuseVersionStr := specs.GetGCSFuseVersion()
		_, branch := utils.GCSFuseBranch(gcsfuseVersionStr)
		if branch == utils.MasterBranchName {
			return true
		}

		if gcsfuseVersionStr == "" {
			return false
		}

		gcsfuseVersion := version.MustParseSemantic(gcsfuseVersionStr)

		return gcsfuseVersion.AtLeast(version.MustParseSemantic(utils.MinGCSFuseNewVolumeMetricsVersion))
	}
	useNewVolumeMetrics := hasNewVolumeMetrics()

	verifyMetrics := func(tPod *specs.TestPod, volumeResource *storageframework.VolumeResource, mountPath, volumeName, expectedControllerType, expectedControllerName string, expectMetrics bool) {
		ginkgo.By("Running file operations on the volume")
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mount | grep %v | grep rw,", mountPath))

		// Create a new file A outside of the gcsfuse, using gsutil.
		var bucketName string
		if volumeResource.Pv != nil {
			bucketName = volumeResource.Pv.Spec.CSI.VolumeHandle
		} else {
			bucketName = volumeResource.VolSource.CSI.VolumeAttributes[csidriver.VolumeContextKeyBucketName]
		}

		fileName := uuid.NewString()
		gcsfuseDriver.CreateTestFileInBucket(ctx, fileName, bucketName)
		// Read file A.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("cat %v/%v", mountPath, fileName))

		// Read file A again.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("cat %v/%v", mountPath, fileName))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("cat %v/%v", mountPath, fileName))

		// Append to the existing non-empty file A. Streaming writes do not support appending to
		// an existing non-empty object, so GCSFuse falls back to staged writes (fs_streaming_write_fallback_count).
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("echo 'more' >> %v/%v", mountPath, fileName))

		// Create a new file B using gcsfuse.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("touch %v/testfile", mountPath))

		// List the volume.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("ls %v", mountPath))

		// Write content to file B.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("echo 'hello world!' > %v/testfile", mountPath))

		// Read file B.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("cat %v/testfile", mountPath))

		// Remove file B.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("rm %v/testfile", mountPath))

		// Delete directory A with files in it.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mkdir %v/dir-to-delete/", mountPath))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("touch %v/dir-to-delete/my-file", mountPath))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("rm -r %v/dir-to-delete/", mountPath))

		// Copy a file A from dir1 to dir2.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mkdir %v/my-dir/", mountPath))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("touch %v/my-dir/my-file", mountPath))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mkdir %v/my-other-dir/", mountPath))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mv %v/my-dir/my-file %v/my-other-dir/", mountPath, mountPath))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("rmdir %v/my-dir/", mountPath))

		// Mkdir dir A.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mkdir %v/my-new-dir/", mountPath))

		// Rename a file A to file B.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("touch %v/my-file", mountPath))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mv %v/my-file %v/my-renamed-file", mountPath, mountPath))

		// Rename a directory A to directory B (set –rename-dir-limit flag to avoid i/o errors)
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mkdir %v/my-dir-to-rename/", mountPath))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mv %v/my-dir-to-rename/ %v/my-renamed-dir/", mountPath, mountPath))

		// Create symlink.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mkdir %v/my-dir/", mountPath))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("touch %v/my-dir/my-file", mountPath))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("ln -s %v/my-dir/my-file %v/my-symlink", mountPath, mountPath))

		// Read symlink.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("ls -l %v/my-symlink", mountPath))

		// Scrape the metrics from the sidecar's Prometheus endpoint and save them in a file.
		promFile := fmt.Sprintf("%v/%v/metrics.prom", l.artifactsDir, f.Namespace.Name)
		families, err := scrapeGCSFuseMetrics(ctx, f, gcsfuseDriver, tPod, bucketName, mountPath, "metrics.prom", promFile)
		framework.ExpectNoError(err)

		volume := volumeName
		if volumeResource.Pv != nil {
			volume = volumeResource.Pv.Name
		}
		podName := tPod.GetPodName()
		volumeMetricsSchemaEnabled := tPod.IsCSIDriverVolumeMetricsSchemaEnabled(ctx)

		// Iterate through the expected metric names and check if they are present in the scraped metrics with correct labels.
		getMetrics := func(metricFamily *dto.MetricFamily, useVolumeSchema bool) []*dto.Metric {
			metricsList := []*dto.Metric{}
			if metricFamily != nil {
				for _, m := range metricFamily.GetMetric() {
					labels := make(map[string]string, len(m.GetLabel()))
					for _, pair := range m.GetLabel() {
						labels[pair.GetName()] = pair.GetValue()
					}

					_, hasPodUID := labels["pod_uid"]
					controllerType, hasControllerType := labels["k8s_controller_type"]
					controllerName, hasControllerName := labels["k8s_controller_name"]
					schemaLabelsValid := !hasControllerType && !hasControllerName && (hasMetricsCardFixes == (labels["pod_uid"] == "")) // cardinality fixes and pod_uid being empty should go hand in hand
					if useVolumeSchema {
						// When enable-gcsfuse-volume-metrics-schema is enabled, pod_uid is omitted
						// and k8s_controller_type/k8s_controller_name are emitted with expected values alongside non-empty pod_name.
						schemaLabelsValid = !hasPodUID &&
							hasControllerType &&
							hasControllerName &&
							controllerType == expectedControllerType &&
							controllerName == expectedControllerName
					}

					if labels["bucket_name"] == bucketName &&
						labels["pod_name"] == podName &&
						labels["volume_name"] == volume &&
						labels["namespace_name"] == f.Namespace.Name &&
						schemaLabelsValid {
						metricsList = append(metricsList, m)
					}
				}
			}
			return metricsList
		}

		metricsToVerify := append([]string{}, expectedMetricNames...)
		if useNewMetricsSchema {
			for i, metricName := range metricsToVerify {
				if metricName == "fs_ops_latency" {
					metricsToVerify[i] = "fs_ops_latencies"
				}
			}
		}
		if gcsfuseDriver.ClientProtocol == "grpc" {
			gcsfuseVersionStr := specs.GetGCSFuseVersion()
			gcsfuseVersion := version.MustParseSemantic(gcsfuseVersionStr)
			if gcsfuseVersion.AtLeast(version.MustParseSemantic(utils.MinGCSFuseGrpcMetricsVersion)) {
				metricsToVerify = append(metricsToVerify, expectedGrpcMetricNames...)
			}
		}
		if useNewVolumeMetrics {
			metricsToVerify = append(metricsToVerify, newVolumeMetricNames...)
		}

		for _, metricName := range metricsToVerify {
			isGrpc := strings.HasPrefix(metricName, "grpc_")
			useVolumeSchema := volumeMetricsSchemaEnabled && !isGrpc
			if useVolumeSchema && (metricName == "fs_ops_latency" || metricName == "fs_ops_latencies") {
				gomega.Expect(getMetrics(families["fs_ops_latency"], false)).To(gomega.BeEmpty(), "did not expect legacy fs_ops_latency when volume metrics schema is enabled")
				metricName = "fs_ops_latencies"
			} else if !useVolumeSchema && metricName == "fs_ops_latencies" && families["fs_ops_latencies"] == nil {
				metricName = "fs_ops_latency"
			}
			lookupName := metricName
			if useVolumeSchema {
				lookupName = "volume_" + metricName
			}
			metricFamily := families[lookupName]
			metricsList := getMetrics(metricFamily, useVolumeSchema)
			ginkgo.By(fmt.Sprintf("Printing full metricList %+v", metricsList))

			// Skip the gcs_reader_count validation if Zonal Bucket is enabled.
			// TODO(uriel-guzman): Remove once the GCSFuse bug is fixed.
			// Skip the fs_streaming_write_fallback_count validation if Zonal Bucket is enabled, since
			// appends to existing objects in zonal buckets may not fall back from streaming writes.
			if !gcsfuseDriver.EnableZB || (metricName != "gcs_reader_count" && metricName != "fs_streaming_write_fallback_count") {
				if expectMetrics {
					matcher := gomega.BeNumerically(">", 0)
					expectedCountMsg := "expected count > 0"
					if strings.Contains(metricName, "rls") {
						matcher = gomega.BeNumerically(">=", 0)
						expectedCountMsg = "expected count >= 0"
					}
					gomega.Expect(len(metricsList)).To(matcher, fmt.Sprintf("Found metric %q for pod %s/%s volume %q count: %v, %s", metricName, tPod.GetPodNamespace(), tPod.GetPodName(), volume, len(metricsList), expectedCountMsg))
				} else {
					gomega.Expect(len(metricsList)).To(gomega.BeNumerically("==", 0), fmt.Sprintf("Found no metric %q for pod %s/%s volume %q count: %v, expected count == 0", metricName, tPod.GetPodNamespace(), tPod.GetPodName(), volume, len(metricsList)))
				}
			}
			ginkgo.By(fmt.Sprintf("Found metric %q for pod %s/%s volume %q count: %v", metricName, tPod.GetPodNamespace(), tPod.GetPodName(), volume, len(metricsList)))
		}
	}

	skipTestOrProceedWithBranch := func(gcsfuseVersionStr, testName string) string {
		_, branch := utils.GCSFuseBranch(gcsfuseVersionStr)
		if branch == utils.MasterBranchName {
			return branch
		}

		gcsfuseVersion := version.MustParseSemantic(gcsfuseVersionStr)

		if !gcsfuseVersion.AtLeast(version.MustParseSemantic(utils.MinGCSFuseMetricsCardinalityFixesVersion)) {
			if testName == testNamePodThresholdVolumesShouldEmitMetrics || testName == testNamePodExceedsThresholdVolumesShouldNotEmitMetrics {
				e2eskipper.Skipf("skip gcsfuse integration test %v for gcsfuse version %v", testName, gcsfuseVersionStr)
				return ""
			}
		}

		return branch
	}

	gcsFuseCSIMetricsTest := func(testName string, expectMetrics bool) {
		ginkgo.By("Checking GCSFuse version and skip test if needed")
		if GCSFuseVersionStr == "" {
			GCSFuseVersionStr = specs.GetGCSFuseVersion()
		}
		ginkgo.By(fmt.Sprintf("Running integration test %v with GCSFuse version %v", testName, GCSFuseVersionStr))
		gcsfuseTestBranch := skipTestOrProceedWithBranch(GCSFuseVersionStr, testName)
		ginkgo.By(fmt.Sprintf("Running integration test %v with GCSFuse branch %v", testName, gcsfuseTestBranch))

		ginkgo.By("Configuring the pod")
		tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		expectedControllerType := ""
		expectedControllerName := ""
		if testName == testNameSinglePodShouldEmitMetrics {
			tPod.SetLabels(map[string]string{
				"jobset.sigs.k8s.io/jobset-name": "test-jobset",
			})
			expectedControllerType = "jobset"
			expectedControllerName = "test-jobset"
		}
		for i, vr := range l.volumeResourceList {
			tPod.SetupVolume(vr, fmt.Sprintf("%v-%v", volumeName, i), fmt.Sprintf("%v/%v", mountPath, i), false)
		}

		ginkgo.By("Deploying the pod")
		tPod.Create(ctx)
		defer tPod.Cleanup(ctx)

		ginkgo.By("Checking that the pod is running")
		tPod.WaitForRunning(ctx)

		if testName == testNamePodExceedsThresholdVolumesShouldNotEmitMetrics {
			expectMetrics = tPod.IsCSIDriverVolumeMetricsSchemaEnabled(ctx)
		}

		for i, vr := range l.volumeResourceList {
			ginkgo.By(fmt.Sprintf("Checking metrics from volume %v", i))
			verifyMetrics(tPod, vr, fmt.Sprintf("%v/%v", mountPath, i), fmt.Sprintf("%v-%v", volumeName, i), expectedControllerType, expectedControllerName, expectMetrics)
		}
	}

	// This tests below configuration:
	//    [pod1]
	//       |
	//   [volume1]
	//       |
	//   [bucket1]
	ginkgo.It("should emit metrics", func() {
		init(1, specs.EnableFileCacheAndMetricsPrefix)
		defer cleanup()

		gcsFuseCSIMetricsTest(testNameSinglePodShouldEmitMetrics, true)
	})

	// This tests below configuration:
	//          [pod1]
	//          /    \
	//   [volume1]  [volume2]
	//       |          |
	//   [bucket1]  [bucket2]
	ginkgo.It("should emit metrics from multiple volumes", func() {
		init(2, specs.EnableFileCacheForceNewBucketAndMetricsPrefix)
		defer cleanup()

		gcsFuseCSIMetricsTest(testNameMultiplePodShouldEmitMetrics, true)
	})

	ginkgo.It("should emit metrics until a threshold of 10 gcsfuse volumes", func() {
		init(10, specs.EnableFileCacheForceNewBucketAndMetricsPrefix)
		defer cleanup()

		gcsFuseCSIMetricsTest(testNamePodThresholdVolumesShouldEmitMetrics, true)
	})

	ginkgo.It("should emit no metrics when more than 10 gcsfuse volumes are mounted", func() {
		init(11, specs.EnableFileCacheForceNewBucketAndMetricsPrefix)
		defer cleanup()

		gcsFuseCSIMetricsTest(testNamePodExceedsThresholdVolumesShouldNotEmitMetrics, false)
	})
}

// scrapeGCSFuseMetrics scrapes the CSI driver node server's Prometheus endpoint from inside
// tPod and returns the parsed metric families. The endpoint is only reachable from within
// the cluster, so the dump is written to promFileName through the gcsfuse mount and then
// downloaded from the bucket to promLocalPath.
func scrapeGCSFuseMetrics(ctx context.Context, f *framework.Framework, d *specs.GCSFuseCSITestDriver, tPod *specs.TestPod, bucketName, mountPath, promFileName, promLocalPath string) (map[string]*dto.MetricFamily, error) {
	ginkgo.By("Collecting Prometheus metrics from the CSI driver node server")
	csiPodIP := tPod.GetCSIDriverNodePodIP(ctx)
	cmd := fmt.Sprintf("wget -O %v/%v http://%v:9920/metrics", mountPath, promFileName, csiPodIP)
	_, _, err := specs.ExecCommandInContainerWithFullOutputWithRetry(f, tPod.GetPodName(), specs.TesterContainerName, "/bin/sh", "-c", cmd)
	if err != nil {
		return nil, fmt.Errorf("failed to wget metrics: %w", err)
	}

	//nolint:gosec
	if err := d.DownloadGCSObject(ctx, bucketName, promFileName, promLocalPath); err != nil {
		return nil, fmt.Errorf("failed to download Prometheus metrics data from GCS bucket %q: %w", bucketName, err)
	}

	ginkgo.By("Parsing Prometheus metrics")
	metricsFile, err := os.Open(promLocalPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open metrics file %q: %w", promLocalPath, err)
	}
	defer metricsFile.Close()

	families, err := metricspkg.ProcessMetricsData(metricsFile)
	if err != nil {
		return nil, fmt.Errorf("failed to parse metrics: %w", err)
	}

	return families, nil
}

// metricsForVolume returns the metrics in the family that belong to a single gcsfuse volume.
// podName is the value expected in the pod_name label: the workload pod for sidecar-mode
// volumes, the Mounter Pod for shared-mount volumes. expectEmptyPodUID tracks whether the
// gcsfuse version under test has the metrics cardinality fixes, which stop emitting pod_uid.
func metricsForVolume(metricFamily *dto.MetricFamily, bucketName, podName, volumeName, namespace string, expectEmptyPodUID bool) []*dto.Metric {
	metricsList := []*dto.Metric{}
	for _, m := range metricFamily.GetMetric() {
		labels := make(map[string]string, len(m.GetLabel()))
		for _, pair := range m.GetLabel() {
			labels[pair.GetName()] = pair.GetValue()
		}

		_, hasPodUID := labels["pod_uid"]
		_, hasControllerType := labels["k8s_controller_type"]
		_, hasControllerName := labels["k8s_controller_name"]
		// Support both the legacy k8s_pod schema (where pod_uid is present) and the
		// k8s_gcs_fuse_volume schema (where pod_uid is omitted and controller labels are emitted).
		schemaLabelsValid := (!hasControllerType && !hasControllerName && (expectEmptyPodUID == (labels["pod_uid"] == ""))) ||
			(!hasPodUID && hasControllerType && hasControllerName)

		if labels["bucket_name"] == bucketName &&
			labels["pod_name"] == podName &&
			labels["volume_name"] == volumeName &&
			labels["namespace_name"] == namespace &&
			schemaLabelsValid {
			metricsList = append(metricsList, m)
		}
	}

	return metricsList
}
