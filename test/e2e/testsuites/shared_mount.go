/*
Copyright 2018 The Kubernetes Authors.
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

package testsuites

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"local/test/e2e/specs"
	"local/test/e2e/utils"

	"github.com/google/uuid"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles"
	putil "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	dto "github.com/prometheus/client_model/go"
	cloudprofiler "google.golang.org/api/cloudprofiler/v2"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/util/retry"
	"k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2eskipper "k8s.io/kubernetes/test/e2e/framework/skipper"
	e2evolume "k8s.io/kubernetes/test/e2e/framework/volume"
	storageframework "k8s.io/kubernetes/test/e2e/storage/framework"
	admissionapi "k8s.io/pod-security-admission/api"
	"k8s.io/utils/ptr"
)

const (
	sidecarVolName   = "sidecar-gcs-vol"
	sidecarMountPath = "/mnt/sidecar"
	sharedVolName    = "shared-gcs-vol"
	sharedMountPath  = "/mnt/shared"

	// This test is to ensure profiles feature is applied to the mounter pod, we override the scan so the recommendation
	// is deterministic rather than dependent on what the test bucket happens to hold.
	sharedMountProfilesNumObjects     = "1000"
	sharedMountProfilesTotalSizeBytes = "104857600" // 100MiB

	// The whole bucket fits the FUSE memory budget, so the recommended file cache holds it all.
	sharedMountProfilesRecommendedFileCacheMiB = 100
	sharedMountProfilesOverrideStatCacheMiB    = 10

	mib = 1024 * 1024

	// sharedMountFSGroup is carried by the Mounter Pod's PodTemplate and by every workload pod on
	// the volume. Both the mutating webhook and the CSI node server reject any pod on a shared
	// mount whose fsGroup differs from the Mounter Pod's, so this value cannot vary per pod.
	sharedMountFSGroup = int64(3003)

	// Modes the CSI driver asks gcsfuse for when kubelet delegates fsGroup: it passes
	// gid=<fsGroup>, file-mode=664 and dir-mode=775. See parseRequestArguments in
	// pkg/csi_driver/utils.go.
	sharedMountExpectedFileMode = "-rw-rw-r--"
	sharedMountExpectedDirMode  = "drwxrwxr-x"

	// An identity that is deliberately not a member of sharedMountFSGroup. Under shared mount no
	// admitted pod can be a non-member, so this is reached by dropping privileges inside a pod.
	sharedMountNonMemberUser = "nonmember"
	sharedMountNonMemberID   = "9999"
)

// GCSFuseProfilesEnabled reports whether the GCSFuse profiles feature is enabled for this test
// run. The shared mount suite is registered unconditionally, so it uses this to skip its
// profiles spec. It is set from e2e_test.go.
var GCSFuseProfilesEnabled bool

type gcsFuseCSISharedMountTestSuite struct {
	tsInfo storageframework.TestSuiteInfo
}

// InitGcsFuseCSISharedMountTestSuite returns gcsFuseCSISharedMountTestSuite that implements TestSuite interface.
func InitGcsFuseCSISharedMountTestSuite() storageframework.TestSuite {
	return &gcsFuseCSISharedMountTestSuite{
		tsInfo: storageframework.TestSuiteInfo{
			Name: "shared-mount",
			TestPatterns: []storageframework.TestPattern{
				storageframework.DefaultFsPreprovisionedPV,
			},
		},
	}
}

func (t *gcsFuseCSISharedMountTestSuite) GetTestSuiteInfo() storageframework.TestSuiteInfo {
	return t.tsInfo
}

func (t *gcsFuseCSISharedMountTestSuite) SkipUnsupportedTests(_ storageframework.TestDriver, _ storageframework.TestPattern) {
}

func setupAndDeploySharedMountPod(ctx context.Context, f *framework.Framework, vr *storageframework.VolumeResource, nodeAffinity ...string) (*specs.TestPod, *corev1.Pod) {
	tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
	tPod.SetupVolume(vr, sharedVolName, sharedMountPath, false /* readOnly */)
	if len(nodeAffinity) > 0 && nodeAffinity[0] != "" {
		tPod.SetNodeAffinity(nodeAffinity[0], true /* sameNode */)
	}
	tPod.Create(ctx)
	tPod.WaitForRunning(ctx)

	// Verify client pod does NOT have a sidecar container injected.
	tPod.VerifySidecarPresence(false /* expectPresent */)

	// Verify a single Mounter Pod is created on the same node.
	nodeName := tPod.GetNode()
	mounterPod := specs.GetMounterPod(ctx, f.ClientSet, f.Namespace.Name, nodeName)

	return tPod, mounterPod
}

// annotateMounterPodTemplate points the volume's PVC at the given mounter PodTemplate.
// RetryOnConflict refetches the latest PVC resourceVersion, which pv-controller and other
// background controllers bump when the claim transitions to Bound, to avoid 409 Conflict errors.
func annotateMounterPodTemplate(ctx context.Context, f *framework.Framework, vr *storageframework.VolumeResource, templateName string) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		currentPVC, getErr := f.ClientSet.CoreV1().PersistentVolumeClaims(f.Namespace.Name).Get(ctx, vr.Pvc.Name, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		if currentPVC.Annotations == nil {
			currentPVC.Annotations = make(map[string]string)
		}
		currentPVC.Annotations[webhook.MounterPodTemplateAnnotation] = templateName
		updatedPVC, updateErr := f.ClientSet.CoreV1().PersistentVolumeClaims(f.Namespace.Name).Update(ctx, currentPVC, metav1.UpdateOptions{})
		if updateErr == nil {
			vr.Pvc = updatedPVC
		}

		return updateErr
	})
	framework.ExpectNoError(err, "failed to update PVC with mounter pod template annotation")
}

func (t *gcsFuseCSISharedMountTestSuite) DefineTests(driver storageframework.TestDriver, pattern storageframework.TestPattern) {
	gcsfuseDriver, ok := driver.(*specs.GCSFuseCSITestDriver)
	if !ok {
		framework.Failf("This test requires a GCSFuseCSITestDriver but received a %T", driver)
	}

	type local struct {
		config             *storageframework.PerTestConfig
		volumeResourceList []*storageframework.VolumeResource
	}
	var l local
	ctx := context.Background()

	f := framework.NewFrameworkWithCustomTimeouts("shared-mount", storageframework.GetDriverTimeouts(driver))
	f.NamespacePodSecurityEnforceLevel = admissionapi.LevelPrivileged

	init := func(volumeNumber int, configPrefix ...string) {
		l = local{}
		l.config = driver.PrepareTest(ctx, f)
		if len(configPrefix) > 0 {
			l.config.Prefix = configPrefix[0]
		}

		l.volumeResourceList = []*storageframework.VolumeResource{}
		for i := range volumeNumber {
			if len(configPrefix) > 0 && configPrefix[0] == specs.SidecarAndSharedMountCoexistencePrefix && i == 0 {
				// Volume 0: Sidecar-mode volume (CSI ephemeral inline)
				l.volumeResourceList = append(l.volumeResourceList, storageframework.CreateVolumeResource(ctx, driver, l.config, storageframework.DefaultFsCSIEphemeralVolume, e2evolume.SizeRange{}))
				continue
			}
			if len(configPrefix) > 0 && configPrefix[0] == specs.SharedMountProfilesPrefix {
				// Bind the volume to a GCSFuse profile StorageClass, override the bucket scan so
				// the recommendation is deterministic, and override the metadata stat cache size
				// so the merge with the recommendation can be observed.
				l.volumeResourceList = append(l.volumeResourceList, specs.CreateVolumeResource(ctx, driver, l.config, pattern, e2evolume.SizeRange{}, specs.VolumeResourceOptions{
					StorageClassName: trainingProfile,
					PVAnnotations: map[string]string{
						putil.AnnotationStatus:     putil.ScanOverride,
						putil.AnnotationNumObjects: sharedMountProfilesNumObjects,
						putil.AnnotationTotalSize:  sharedMountProfilesTotalSizeBytes,
					},
					PVMountOptions: []string{fmt.Sprintf("%s:%d", metadataStatCacheMaxSizeMiBMountOptionKey, sharedMountProfilesOverrideStatCacheMiB)},
				}))

				continue
			}
			l.volumeResourceList = append(l.volumeResourceList, specs.CreateVolumeResource(ctx, driver, l.config, pattern, e2evolume.SizeRange{}))
		}
	}

	cleanup := func() {
		var cleanUpErrs []error
		for _, vr := range l.volumeResourceList {
			if vr != nil {
				if err := vr.CleanupResource(ctx); err != nil {
					cleanUpErrs = append(cleanUpErrs, err)
				}
			}
		}
		if len(cleanUpErrs) > 0 {
			err := utilerrors.NewAggregate(cleanUpErrs)
			framework.ExpectNoError(err, "while cleaning up")
		}
	}

	verifyCloudProfileExists := func(client *cloudprofiler.Service, serviceName, version string) {
		framework.Logf("Checking if %s cloud profile exists for version %s", serviceName, version)
		gomega.Eventually(ctx, func(g gomega.Gomega) {
			profileOk, err := checkIfProfileExistForServiceAndVersion(ctx, client, serviceName, version)
			if err != nil && strings.Contains(err.Error(), "profile not found") {
				g.Expect(profileOk).To(gomega.BeTrue(), fmt.Sprintf("%s cloud profile does not exist yet for version %s", serviceName, version))
				return
			}
			g.Expect(err).NotTo(gomega.HaveOccurred(), fmt.Sprintf("failed to check %s cloud profile for version %s", serviceName, version))
			g.Expect(profileOk).To(gomega.BeTrue(), fmt.Sprintf("%s cloud profile does not exist yet for version %s", serviceName, version))
		}, "10m", "10s").Should(gomega.Succeed())
	}

	setupSharedMountCloudProfiler := func(configPrefix string) (*specs.TestPod, *corev1.Pod, *cloudprofiler.Service, string) {
		if zbEnabled(driver) {
			e2eskipper.Skipf("skip cloud_profiler tests when Zonal Buckets is enabled")
		}

		init(1, configPrefix)

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(1))
		gomega.Expect(l.volumeResourceList[0]).ToNot(gomega.BeNil())
		vr := l.volumeResourceList[0]

		ginkgo.By("Configuring and deploying the workload pod referencing the shared-mount PVC")
		workloadPod, mounterPod := setupAndDeploySharedMountPod(ctx, f, vr)

		ginkgo.By("Fetching Mounter Pod metadata to build expected Mounter Pod cloud profiler version string")
		expectedVersion := util.GetCloudProfilerServiceVersion(mounterPod.Name, string(mounterPod.UID))

		ginkgo.By("Checking that the Mounter Pod logs the correct cloud profiler version string")
		expectedLogLine := fmt.Sprintf("Running cloud profiler on %v with version %s", util.MounterPodNamePrefix, expectedVersion)
		specs.WaitForMounterPodLog(ctx, f.ClientSet, f.Namespace.Name, mounterPod.Name, expectedLogLine)

		ginkgo.By("Generating load from the workload pod")
		workloadPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("head -c 10485760 </dev/urandom > %s/test.bin", sharedMountPath))

		ginkgo.By("Initializing Cloud Profiler client")
		profilerClient, err := cloudprofiler.NewService(ctx, option.WithScopes(cloudprofiler.CloudPlatformScope))
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to initialize cloudprofiler service client")

		ginkgo.By("Checking that Mounter Pod container cloud profile is generated")
		verifyCloudProfileExists(profilerClient, util.MounterPodNamePrefix, expectedVersion)

		return workloadPod, mounterPod, profilerClient, expectedVersion
	}

	performSharedMountFileOperations := func(tPod *specs.TestPod, mountPath string) {
		testFileName := fmt.Sprintf("test-file-%s.txt", uuid.NewString())
		filePath := fmt.Sprintf("%s/%s", mountPath, testFileName)
		content := "data written for shared mount metrics test"

		// Write and read file to generate filesystem and GCS I/O activity.
		tPod.VerifyWriteAndReadFile(f, filePath, content)

		// Touch a file.
		touchFile := fmt.Sprintf("%s/touch-%s.txt", mountPath, uuid.NewString())
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("touch %s", touchFile))

		// List the mount directory.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("ls -la %s", mountPath))

		// Remove the touched file.
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("rm %s", touchFile))
	}

	scrapePrometheusMetrics := func(tPod *specs.TestPod, vr *storageframework.VolumeResource, mountPath string) (map[string]*dto.MetricFamily, error) {
		promFileName := fmt.Sprintf("metrics-%s.prom", uuid.NewString())

		reportDir := framework.TestContext.ReportDir
		if reportDir == "" {
			reportDir = os.TempDir()
		}
		promLocalDir := filepath.Join(reportDir, f.Namespace.Name)
		err := os.MkdirAll(promLocalDir, 0o755)
		if err != nil {
			return nil, fmt.Errorf("failed to create temp dir for metrics: %w", err)
		}
		promLocalPath := filepath.Join(promLocalDir, promFileName)
		defer os.Remove(promLocalPath)

		return scrapeGCSFuseMetrics(ctx, f, gcsfuseDriver, tPod, vr.Pv.Spec.CSI.VolumeHandle, mountPath, promFileName, promLocalPath)
	}

	getMounterPodNameForVolume := func(families map[string]*dto.MetricFamily, bucketName, volumeName, namespace string) string {
		for _, mf := range families {
			for _, m := range mf.GetMetric() {
				labels := make(map[string]string, len(m.GetLabel()))
				for _, pair := range m.GetLabel() {
					labels[pair.GetName()] = pair.GetValue()
				}
				if labels["bucket_name"] == bucketName &&
					labels["volume_name"] == volumeName &&
					labels["namespace_name"] == namespace &&
					labels["pod_name"] != "" {
					return labels["pod_name"]
				}
			}
		}
		return ""
	}

	verifyNoMetricsForPod := func(g gomega.Gomega, families map[string]*dto.MetricFamily, forbiddenPodName string) {
		for metricName, mf := range families {
			for _, m := range mf.GetMetric() {
				for _, pair := range m.GetLabel() {
					if pair.GetName() == "pod_name" {
						g.Expect(pair.GetValue()).ToNot(gomega.Equal(forbiddenPodName), fmt.Sprintf("Found metric %q with forbidden pod_name %q: %+v", metricName, forbiddenPodName, m))
					}
				}
			}
		}
	}

	verifyVolumeMetrics := func(g gomega.Gomega, families map[string]*dto.MetricFamily, bucketName, volumeName, expectedMounterPodName, workloadPodName, namespace string) {
		metricsFound := 0
		for _, metricName := range expectedMetricNames {
			if gcsfuseDriver.EnableZB && metricName == "gcs_reader_count" {
				continue
			}
			mf := families[metricName]
			if mf == nil {
				mf = families["volume_"+metricName]
			}
			if mf == nil {
				continue
			}
			metricsList := metricsForVolume(mf, bucketName, expectedMounterPodName, volumeName, namespace, true /* expectEmptyPodUID */)
			if len(metricsList) > 0 {
				metricsFound++
			}
		}
		g.Expect(metricsFound).To(gomega.BeNumerically(">", 0), fmt.Sprintf("expected metrics to be found for volume %s under Mounter Pod %s", volumeName, expectedMounterPodName))

		fsOpsFamily := families["fs_ops_count"]
		if fsOpsFamily == nil {
			fsOpsFamily = families["volume_fs_ops_count"]
		}
		g.Expect(fsOpsFamily).ToNot(gomega.BeNil(), "expected fs_ops_count metric family to be present")
		fsOpsMetrics := metricsForVolume(fsOpsFamily, bucketName, expectedMounterPodName, volumeName, namespace, true /* expectEmptyPodUID */)
		g.Expect(fsOpsMetrics).ToNot(gomega.BeEmpty(), fmt.Sprintf("expected fs_ops_count metrics for volume %s with pod_name %s", volumeName, expectedMounterPodName))

		verifyNoMetricsForPod(g, families, workloadPodName)
	}

	// TC: Sidecar and Shared Mount Coexistence Test
	// Verify that a pod using a GCSFuse sidecar-mode volume and a pod using a shared-mount volume
	// can coexist on the same node without conflicts. Also verify the webhook rejects a pod that mixes
	// sidecar and shared-mount volumes.
	ginkgo.It("[shared-mount] should verify sidecar and shared mount coexistence on the same node and reject pod mixing both volume types", func() {
		init(2, specs.SidecarAndSharedMountCoexistencePrefix)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(2))
		gomega.Expect(l.volumeResourceList[0]).ToNot(gomega.BeNil())
		gomega.Expect(l.volumeResourceList[1]).ToNot(gomega.BeNil())

		sidecarVR := l.volumeResourceList[0]
		sharedVR := l.volumeResourceList[1]

		// Attempt to create a single Pod referencing both volumes, and verify that the mutating webhook rejects the Pod creation attempt.
		ginkgo.By("Attempting to create a single Pod referencing both sidecar and shared-mount volumes")
		mixedPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		mixedPod.SetupVolume(sidecarVR, sidecarVolName, sidecarMountPath, false /* readOnly */)
		mixedPod.SetupVolume(sharedVR, sharedVolName, sharedMountPath, false /* readOnly */)

		ginkgo.By("Verifying that the mutating webhook rejects the mixed Pod creation attempt")
		mixedPod.CreateExpectErrorContaining(ctx, "mixing shared node mount and non-shared node mount GCSFuse volumes in the same Pod is not allowed")

		// Create sidecarTestPod referencing the sidecar volume and sharedMountTestPod referencing the shared mount PVC on the same node.
		ginkgo.By("Configuring and deploying sidecarTestPod referencing the sidecar volume")
		sidecarTestPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		sidecarTestPod.SetupVolume(sidecarVR, sidecarVolName, sidecarMountPath, false /* readOnly */)
		sidecarTestPod.Create(ctx)
		defer sidecarTestPod.Cleanup(ctx)

		ginkgo.By("Waiting for sidecarTestPod to be running and getting its node")
		sidecarTestPod.WaitForRunning(ctx)
		nodeName := sidecarTestPod.GetNode()

		ginkgo.By(fmt.Sprintf("Configuring and deploying sharedMountTestPod referencing the shared mount PVC on node %s", nodeName))
		sharedMountTestPod, _ := setupAndDeploySharedMountPod(ctx, f, sharedVR, nodeName)
		defer sharedMountTestPod.Cleanup(ctx)
		gomega.Expect(sharedMountTestPod.GetNode()).To(gomega.Equal(nodeName), "expected sharedMountTestPod to run on the same node as sidecarTestPod")

		// Verify sidecarTestPod has a sidecar container injected.
		ginkgo.By("Verifying sidecarTestPod has a sidecar container injected")
		sidecarTestPod.VerifySidecarPresence(true /* expectPresent */)
		// Verify that both pods can successfully read and write to their respective volumes without conflicts.
		ginkgo.By("Verifying sidecarTestPod can write and read from its sidecar-mounted volume")
		sidecarTestPod.VerifyRWMount(f, sidecarMountPath)
		sidecarTestPod.VerifyWriteAndReadFile(f, fmt.Sprintf("%s/data-sidecar", sidecarMountPath), "hello from sidecar pod")

		ginkgo.By("Verifying sharedMountTestPod can write and read from its shared-mounted volume")
		sharedMountTestPod.VerifyRWMount(f, sharedMountPath)
		sharedMountTestPod.VerifyWriteAndReadFile(f, fmt.Sprintf("%s/data-shared", sharedMountPath), "hello from shared mount pod")

		ginkgo.By("Verifying data persistence and isolation on both volumes")
		sidecarTestPod.VerifyReadFile(f, fmt.Sprintf("%s/data-sidecar", sidecarMountPath), "hello from sidecar pod")
		sharedMountTestPod.VerifyReadFile(f, fmt.Sprintf("%s/data-shared", sharedMountPath), "hello from shared mount pod")
	})

	// TC: Dynamic Mounting Test
	// Verify that dynamic mounting works with the shared node mount architecture.
	// Create a PV with volumeHandle: _ and sharedMount: true.
	// Create multiple Pods referencing the PVC.
	// Verify the Mounter Pod is created.
	// Verify all pods can successfully read from and write to any buckets their KSA is authorized to access.
	ginkgo.It("[shared-mount] should verify dynamic mounting across multiple pods with volumeHandle _", func() {
		init(1, specs.SharedDynamicMountPrefix)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(1))
		gomega.Expect(l.volumeResourceList[0]).ToNot(gomega.BeNil())

		sharedVR := l.volumeResourceList[0]
		buckets := strings.Split(l.config.Prefix, ",")
		gomega.Expect(buckets).To(gomega.HaveLen(2), "expected 2 buckets created for dynamic mounting")

		// Configure and deploy Pod 1 referencing the dynamic shared-mount PVC.
		ginkgo.By("Configuring and deploying the first pod referencing the dynamic shared-mount PVC")
		tPod1, _ := setupAndDeploySharedMountPod(ctx, f, sharedVR)
		defer tPod1.Cleanup(ctx)
		nodeName := tPod1.GetNode()

		// Configure and deploy Pod 2 on the same node referencing the same PVC.
		ginkgo.By(fmt.Sprintf("Configuring and deploying the second pod on node %s referencing the same PVC", nodeName))
		tPod2, _ := setupAndDeploySharedMountPod(ctx, f, sharedVR, nodeName)
		defer tPod2.Cleanup(ctx)
		gomega.Expect(tPod2.GetNode()).To(gomega.Equal(nodeName), "expected second pod to run on the same node as first pod")
		// Verify RW mount point in both pods.
		ginkgo.By("Verifying RW mount point in both pods")
		tPod1.VerifyRWMount(f, sharedMountPath)
		tPod2.VerifyRWMount(f, sharedMountPath)

		// Verify dynamic multi-bucket read and write operations across both pods.
		ginkgo.By("Verifying both pods can read and write across all authorized buckets")
		for _, bucket := range buckets {
			pod1File := fmt.Sprintf("%s/%s/pod1-data.txt", sharedMountPath, bucket)
			pod2File := fmt.Sprintf("%s/%s/pod2-data.txt", sharedMountPath, bucket)
			pod1Content := fmt.Sprintf("hello from pod1 in bucket %s", bucket)
			pod2Content := fmt.Sprintf("hello from pod2 in bucket %s", bucket)

			// Pod 1 writes and reads its own file in this bucket
			tPod1.VerifyWriteAndReadFile(f, pod1File, pod1Content)

			// Pod 2 writes and reads its own file in this bucket
			tPod2.VerifyWriteAndReadFile(f, pod2File, pod2Content)

			// Cross-pod read: Pod 1 reads Pod 2's file, Pod 2 reads Pod 1's file
			tPod1.VerifyReadFile(f, pod2File, pod2Content)
			tPod2.VerifyReadFile(f, pod1File, pod1Content)
		}
	})

	// TC: PodTemplate Overrides and Webhook Enforcement Test
	// Verify that custom PodTemplate settings (Container Image, CPU/Memory/EphemeralStorage Requests & Limits,
	// custom Buffer EmptyDir volume, custom Cache EmptyDir volume and user-created cache label, DNSPolicy,
	// fsGroup, ServiceAccountName) are correctly applied to the created Mounter Pod, that the valid client pod
	// can perform read and write operations on the shared mount, and that the mutating webhook rejects client pods
	// with a mismatched KSA (both before and after Mounter Pod creation) or a mismatched fsGroup.
	ginkgo.It("[shared-mount] should verify PodTemplate overrides are applied to Mounter Pod and webhook rejects mismatched KSA and fsGroup", func() {
		init(1)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(1))
		gomega.Expect(l.volumeResourceList[0]).ToNot(gomega.BeNil())
		sharedVR := l.volumeResourceList[0]
		gomega.Expect(sharedVR.Pvc).ToNot(gomega.BeNil())

		templateName := "custom-mounter-template-" + rand.String(6)
		customImage := specs.LastPublishedMounterPodSidecarContainerImage
		customFSGroup := int64(3000)
		mismatchedFSGroup := int64(4000)
		customDNSPolicy := corev1.DNSClusterFirst
		customCPUReq := resource.MustParse("250m")
		customMemReq := resource.MustParse("256Mi")
		customEphemeralStorageReq := resource.MustParse("10Gi")
		customCPULim := resource.MustParse("500m")
		customMemLim := resource.MustParse("512Mi")
		customEphemeralStorageLim := resource.MustParse("20Gi")
		customBufferSize := resource.MustParse("128Mi")
		customCacheSize := resource.MustParse("256Mi")

		customResources := &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:              customCPUReq,
				corev1.ResourceMemory:           customMemReq,
				corev1.ResourceEphemeralStorage: customEphemeralStorageReq,
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:              customCPULim,
				corev1.ResourceMemory:           customMemLim,
				corev1.ResourceEphemeralStorage: customEphemeralStorageLim,
			},
		}

		customBufferVolume := corev1.Volume{
			Name: webhook.SidecarContainerBufferVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium:    corev1.StorageMediumMemory,
					SizeLimit: ptr.To(customBufferSize),
				},
			},
		}

		customCacheVolume := corev1.Volume{
			Name: webhook.SidecarContainerCacheVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium:    corev1.StorageMediumMemory,
					SizeLimit: ptr.To(customCacheSize),
				},
			},
		}

		// Create the custom PodTemplate.
		ginkgo.By("Creating a custom PodTemplate with resource overrides, custom buffer/cache volumes, image, fsGroup, DNSPolicy, and KSA")
		_, err := specs.CreateMounterPodTemplate(ctx, f.ClientSet, f.Namespace.Name, specs.MounterPodTemplateOptions{
			Name:               templateName,
			ServiceAccountName: specs.K8sServiceAccountName,
			FSGroup:            ptr.To(customFSGroup),
			Resources:          customResources,
			Volumes:            []corev1.Volume{customBufferVolume, customCacheVolume},
			DNSPolicy:          customDNSPolicy,
			Image:              customImage,
		})
		framework.ExpectNoError(err, "failed to create custom mounter pod template")

		// Annotate the PVC with the custom PodTemplate.
		// Use RetryOnConflict to fetch the latest PVC resourceVersion (updated when transitioned to Bound
		// by pv-controller or other background controllers) to prevent 409 Conflict errors.
		ginkgo.By(fmt.Sprintf("Annotating the PVC %s with the custom PodTemplate %s", sharedVR.Pvc.Name, templateName))
		var updatedPVC *corev1.PersistentVolumeClaim
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			currentPVC, getErr := f.ClientSet.CoreV1().PersistentVolumeClaims(f.Namespace.Name).Get(ctx, sharedVR.Pvc.Name, metav1.GetOptions{})
			if getErr != nil {
				return getErr
			}
			if currentPVC.Annotations == nil {
				currentPVC.Annotations = make(map[string]string)
			}
			currentPVC.Annotations[webhook.MounterPodTemplateAnnotation] = templateName
			var updateErr error
			updatedPVC, updateErr = f.ClientSet.CoreV1().PersistentVolumeClaims(f.Namespace.Name).Update(ctx, currentPVC, metav1.UpdateOptions{})
			return updateErr
		})
		framework.ExpectNoError(err, "failed to update PVC with custom pod template annotation")
		sharedVR.Pvc = updatedPVC

		// Create a valid mismatched KSA in the namespace to verify webhook enforcement.
		mismatchedKSAName := "mismatched-ksa-" + rand.String(6)
		mismatchedKSA := utils.NewTestKubernetesServiceAccount(f.ClientSet, f.Namespace, mismatchedKSAName, "")
		mismatchedKSA.Create(ctx)
		defer mismatchedKSA.Cleanup(ctx)

		// Negative validation: Verify webhook rejects client pods with invalid configurations before Mounter Pod exists.
		ginkgo.By("Verifying mutating webhook rejects a client pod with mismatched KSA before Mounter Pod exists")
		mismatchedKSAPod1 := specs.NewTestPod(f.ClientSet, f.Namespace)
		mismatchedKSAPod1.SetupVolume(sharedVR, sharedVolName, sharedMountPath, false /* readOnly */)
		mismatchedKSAPod1.SetServiceAccount(mismatchedKSAName)
		mismatchedKSAPod1.SetNonRootSecurityContext(0, 0, int(customFSGroup))
		mismatchedKSAPod1.CreateExpectErrorContaining(ctx, "does not match the one specified in volume's PodTemplate")

		ginkgo.By("Verifying mutating webhook rejects a client pod with mismatched fsGroup before Mounter Pod exists")
		mismatchedFSGroupPod1 := specs.NewTestPod(f.ClientSet, f.Namespace)
		mismatchedFSGroupPod1.SetupVolume(sharedVR, sharedVolName, sharedMountPath, false /* readOnly */)
		mismatchedFSGroupPod1.SetServiceAccount(specs.K8sServiceAccountName)
		mismatchedFSGroupPod1.SetNonRootSecurityContext(0, 0, int(mismatchedFSGroup))
		mismatchedFSGroupPod1.CreateExpectErrorContaining(ctx, "does not match the one specified in volume's PodTemplate")

		// Deploy valid client pod referencing the custom-annotated PVC.
		ginkgo.By("Configuring and deploying a valid client pod referencing the custom-annotated PVC")
		validPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		validPod.SetupVolume(sharedVR, sharedVolName, sharedMountPath, false /* readOnly */)
		validPod.SetServiceAccount(specs.K8sServiceAccountName)
		validPod.SetNonRootSecurityContext(0, 0, int(customFSGroup))
		validPod.Create(ctx)
		defer validPod.Cleanup(ctx)

		ginkgo.By("Waiting for the valid client pod to be running")
		validPod.WaitForRunning(ctx)
		nodeName := validPod.GetNode()

		// Verify the created Mounter Pod spec accurately reflects the injected configurations.
		ginkgo.By("Verifying the created Mounter Pod reflects the custom PodTemplate overrides")
		mounterPods := specs.VerifyMounterPods(ctx, f.ClientSet, f.Namespace.Name, 1, nodeName)
		mounterPod := &mounterPods.Items[0]

		// Assert Container Resources
		gomega.Expect(mounterPod.Spec.Containers).ToNot(gomega.BeEmpty())
		mounterContainer := mounterPod.Spec.Containers[0]

		cpuReq := mounterContainer.Resources.Requests.Cpu()
		gomega.Expect(cpuReq).ToNot(gomega.BeNil())
		gomega.Expect(cpuReq.Cmp(customCPUReq)).To(gomega.BeZero())

		memReq := mounterContainer.Resources.Requests.Memory()
		gomega.Expect(memReq).ToNot(gomega.BeNil())
		gomega.Expect(memReq.Cmp(customMemReq)).To(gomega.BeZero())

		ephemeralStorageReq := mounterContainer.Resources.Requests.StorageEphemeral()
		gomega.Expect(ephemeralStorageReq).ToNot(gomega.BeNil())
		gomega.Expect(ephemeralStorageReq.Cmp(customEphemeralStorageReq)).To(gomega.BeZero())

		cpuLim := mounterContainer.Resources.Limits.Cpu()
		gomega.Expect(cpuLim).ToNot(gomega.BeNil())
		gomega.Expect(cpuLim.Cmp(customCPULim)).To(gomega.BeZero())

		memLim := mounterContainer.Resources.Limits.Memory()
		gomega.Expect(memLim).ToNot(gomega.BeNil())
		gomega.Expect(memLim.Cmp(customMemLim)).To(gomega.BeZero())

		ephemeralStorageLim := mounterContainer.Resources.Limits.StorageEphemeral()
		gomega.Expect(ephemeralStorageLim).ToNot(gomega.BeNil())
		gomega.Expect(ephemeralStorageLim.Cmp(customEphemeralStorageLim)).To(gomega.BeZero())

		// Assert Container Image
		gomega.Expect(mounterContainer.Image).To(gomega.Equal(customImage))

		// Assert fsGroup
		gomega.Expect(mounterPod.Spec.SecurityContext).ToNot(gomega.BeNil())
		gomega.Expect(mounterPod.Spec.SecurityContext.FSGroup).ToNot(gomega.BeNil())
		gomega.Expect(ptr.Deref(mounterPod.Spec.SecurityContext.FSGroup, 0)).To(gomega.Equal(customFSGroup))

		// Assert ServiceAccountName
		gomega.Expect(mounterPod.Spec.ServiceAccountName).To(gomega.Equal(specs.K8sServiceAccountName))

		// Assert DNSPolicy
		gomega.Expect(mounterPod.Spec.DNSPolicy).To(gomega.Equal(customDNSPolicy))

		// Assert User-Created Cache Label
		gomega.Expect(mounterPod.Labels).To(gomega.HaveKeyWithValue(webhook.GcsfuseCacheCreatedByUserLabel, "true"))

		// Assert Custom Buffer Volume
		var foundBufferVolume *corev1.Volume
		for i := range mounterPod.Spec.Volumes {
			if mounterPod.Spec.Volumes[i].Name == webhook.SidecarContainerBufferVolumeName {
				foundBufferVolume = &mounterPod.Spec.Volumes[i]
				break
			}
		}
		gomega.Expect(foundBufferVolume).ToNot(gomega.BeNil(), "expected custom gke-gcsfuse-buffer volume in Mounter Pod spec")
		gomega.Expect(foundBufferVolume.EmptyDir).ToNot(gomega.BeNil(), "expected EmptyDir volume source for gke-gcsfuse-buffer")
		gomega.Expect(foundBufferVolume.EmptyDir.Medium).To(gomega.Equal(corev1.StorageMediumMemory))
		gomega.Expect(foundBufferVolume.EmptyDir.SizeLimit).ToNot(gomega.BeNil())
		gomega.Expect(foundBufferVolume.EmptyDir.SizeLimit.Cmp(customBufferSize)).To(gomega.BeZero())

		// Assert Custom Cache Volume
		var foundCacheVolume *corev1.Volume
		for i := range mounterPod.Spec.Volumes {
			if mounterPod.Spec.Volumes[i].Name == webhook.SidecarContainerCacheVolumeName {
				foundCacheVolume = &mounterPod.Spec.Volumes[i]
				break
			}
		}
		gomega.Expect(foundCacheVolume).ToNot(gomega.BeNil(), "expected custom gke-gcsfuse-cache volume in Mounter Pod spec")
		gomega.Expect(foundCacheVolume.EmptyDir).ToNot(gomega.BeNil(), "expected EmptyDir volume source for gke-gcsfuse-cache")
		gomega.Expect(foundCacheVolume.EmptyDir.Medium).To(gomega.Equal(corev1.StorageMediumMemory))
		gomega.Expect(foundCacheVolume.EmptyDir.SizeLimit).ToNot(gomega.BeNil())
		gomega.Expect(foundCacheVolume.EmptyDir.SizeLimit.Cmp(customCacheSize)).To(gomega.BeZero())

		// Verify valid client pod read and write operations.
		ginkgo.By("Verifying valid client pod can read and write to the shared mount")
		validPod.VerifyRWMount(f, sharedMountPath)
		validPod.VerifyWriteAndReadFile(f, fmt.Sprintf("%s/data-template-override.txt", sharedMountPath), "hello from template override test")

		// Negative validation: Verify webhook rejects a client pod with mismatched KSA while Mounter Pod is running.
		ginkgo.By("Verifying mutating webhook rejects a client pod with mismatched KSA while Mounter Pod is running")
		mismatchedKSAPod2 := specs.NewTestPod(f.ClientSet, f.Namespace)
		mismatchedKSAPod2.SetupVolume(sharedVR, sharedVolName, sharedMountPath, false /* readOnly */)
		mismatchedKSAPod2.SetServiceAccount(mismatchedKSAName)
		mismatchedKSAPod2.SetNonRootSecurityContext(0, 0, int(customFSGroup))
		mismatchedKSAPod2.CreateExpectErrorContaining(ctx, "does not match the one specified in volume's PodTemplate")
	})

	// TC: Kernel Parameters with Shared Mount Test
	// Verify that kernel parameters (read_ahead_kb, kernel-params.json) are correctly applied
	// when using shared mount. The kernel params file should be created in the Mounter Pod's emptyDir,
	// not the customer Pod's.
	// Create a PodTemplate and a PV/PVC with sharedMount: true and a custom read_ahead_kb mount option.
	// Create a workload pod referencing the PVC.
	// Verify that kernel-params-file is configured in the Mounter Pod
	// and kernel-params.json is not created inside the workload pod.
	// Verify that the CSI Node driver detects kernel-params.json and updates the host node kernel parameters.
	// Verify that the workload pod can successfully read and write data to the volume.
	ginkgo.It("[shared-mount] should verify kernel parameters are applied via mounter pod and host node settings are updated", func() {
		if zbEnabled(driver) {
			e2eskipper.Skipf("skip for zonal bucket")
		}
		skipIfKernelParamsNotSupported()
		init(1, specs.EnableCustomReadAhead)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(1))
		gomega.Expect(l.volumeResourceList[0]).ToNot(gomega.BeNil())
		sharedVR := l.volumeResourceList[0]

		// Configure and deploy the workload pod referencing the PVC.
		ginkgo.By("Configuring and deploying the workload pod referencing the shared-mount PVC")
		workloadPod, mounterPod := setupAndDeploySharedMountPod(ctx, f, sharedVR)

		// Verify kernel-params-file is configured in the Mounter Pod.
		ginkgo.By("Verifying kernel-params-file is configured in the Mounter Pod")
		gomega.Expect(sharedVR.Pv).ToNot(gomega.BeNil())
		expectedConfigPath := "/gcsfuse-tmp/kernel-params.json"
		expectedLogLine := fmt.Sprintf("kernel-params-file:%s", expectedConfigPath)
		specs.WaitForMounterPodLog(ctx, f.ClientSet, f.Namespace.Name, mounterPod.Name, expectedLogLine)
		// Verify kernel-params.json is NOT in the workload pod's volume or filesystem.
		ginkgo.By("Verifying kernel-params.json is NOT created inside the workload pod")
		workloadPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("[ ! -f %s/kernel-params.json ]", sharedMountPath))

		// Verify CSI Node driver detects kernel-params.json and updates the host node kernel parameters.
		ginkgo.By("Verifying host node read_ahead_kb kernel parameter is updated to the custom value")
		gomega.Eventually(func() (string, error) {
			bdi, _, err := e2epod.ExecCommandInContainerWithFullOutput(f, workloadPod.GetPodName(), specs.TesterContainerName, "/bin/sh", "-c", fmt.Sprintf("mountpoint -d \"%s\"", sharedMountPath))
			if err != nil {
				return "", err
			}
			readAheadPath := fmt.Sprintf("/sys/class/bdi/%s/read_ahead_kb", strings.TrimSpace(bdi))
			out, _, err := e2epod.ExecCommandInContainerWithFullOutput(f, workloadPod.GetPodName(), specs.TesterContainerName, "/bin/sh", "-c", "cat "+readAheadPath)
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(out), nil
		}, retryTimeout, retryPolling).Should(gomega.Equal(specs.ReadAheadCustomReadAheadKb))

		// Verify workload pod can read and write data to the volume.
		ginkgo.By("Verifying workload pod can write and read from its shared-mounted volume")
		workloadPod.VerifyRWMount(f, sharedMountPath)
		testFilePath := fmt.Sprintf("%s/kernel-params-test-data.txt", sharedMountPath)
		testContent := "hello from shared mount kernel params test"
		workloadPod.VerifyWriteAndReadFile(f, testFilePath, testContent)
	})

	// TC: Cloud Profiler with Shared Mount Test (Both cloud profiles exist)
	// 1. Create a PV/PVC with sharedMount: true and enable Cloud Profiler.
	// 2. Create a workload pod referencing the PVC.
	// 3. Verify that exactly one Mounter Pod is created for the volume.
	// 4. Exec into the workload pod and write a file to the mount path to generate activity.
	// 5. Verify via the Cloud Profiler API that cloud profiles exist for both the Mounter Pod container and the gcsfuse process.
	ginkgo.It("[shared-mount] cloud_profiler should create cloud profiles for mounter pod and gcsfuse with shared mount", ginkgo.SpecPriority(10), func() {
		_, mounterPod, profilerClient, expectedVersion := setupSharedMountCloudProfiler(specs.SharedMountCloudProfilerPrefix)
		defer cleanup()

		ginkgo.By("Checking that gcsfuse cloud profiler is configured via logs")
		expectedGCSFuseLogLine := fmt.Sprintf("Setting label in GCSFuse mount options: %q", expectedVersion)
		specs.WaitForMounterPodLog(ctx, f.ClientSet, f.Namespace.Name, mounterPod.Name, expectedGCSFuseLogLine)

		ginkgo.By("Checking that gcsfuse cloud profile is generated")
		verifyCloudProfileExists(profilerClient, gcsfuseServiceName, expectedVersion)
	})

	// TC: Cloud Profiler with Shared Mount Test - Disable GCSFuse CP (enable-cloud-profiler=false)
	// 1. Create a PV/PVC with sharedMount: true, enable Cloud Profiler, but explicitly pass the mount option
	//    to disable the gcsfuse profiler .
	// 2. Create a workload pod referencing this PVC.
	// 3. Verify that the Mounter Pod's logs indicate that the Cloud Profiler for GCSFuse is disabled.
	// 4. Generate load by writing a file from the workload pod.
	// 5. Verify via the Cloud Profiler API that a cloud profile exists only for the Mounter Pod container, and not for the gcsfuse process.
	ginkgo.It("[shared-mount] cloud_profiler should only create cloud profiles for mounter pod when gcsfuse profiler is disabled with shared mount", ginkgo.SpecPriority(10), func() {
		_, mounterPod, profilerClient, expectedVersion := setupSharedMountCloudProfiler(specs.SharedMountCloudProfilerDisabledGCSFusePrefix)
		defer cleanup()

		ginkgo.By("Checking that GCSFuse cloud profiler is disabled via logs")
		disabledLogLine := "Cloud Profiler for GCSFuse is disabled via mount options: enable-cloud-profiler=false"
		specs.WaitForMounterPodLog(ctx, f.ClientSet, f.Namespace.Name, mounterPod.Name, disabledLogLine)

		ginkgo.By("Checking that gcsfuse cloud profile does not exist when disabled")
		gcsfuseOk, err := checkIfProfileExistForServiceAndVersion(ctx, profilerClient, gcsfuseServiceName, expectedVersion)
		gomega.Expect(gcsfuseOk).To(gomega.BeFalse(), "expected gcsfuse cloud profile to not exist when disabled via mount options")
		gomega.Expect(err).To(gomega.HaveOccurred(), "expected an error indicating the profile was not found")
		gomega.Expect(err.Error()).To(gomega.ContainSubstring("profile not found"), "expected error to be a 'profile not found' error rather than an API failure")
	})

	// TC: Cloud Profiler with Shared Mount Test - CP Disabled (Expect No Cloud Profiler Logs)
	// 1. Create a PV/PVC with sharedMount: true and without enabling Cloud Profiler.
	// 2. Create a workload pod referencing this PVC.
	// 3. Verify that exactly one Mounter Pod is created for the volume.
	// 4. Verify that the Mounter Pod's logs do not contain any Cloud Profiler logs or flags.
	// 5. Verify that the workload pod can successfully read and write data to the volume.
	ginkgo.It("[shared-mount] cloud_profiler should not initialize or log when profiler is disabled with shared mount", func() {
		if zbEnabled(driver) {
			e2eskipper.Skipf("skip cloud_profiler tests when Zonal Buckets is enabled")
		}

		init(1)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(1))
		gomega.Expect(l.volumeResourceList[0]).ToNot(gomega.BeNil())
		sharedVR := l.volumeResourceList[0]

		ginkgo.By("Configuring and deploying the workload pod referencing the shared-mount PVC")
		workloadPod, mounterPod := setupAndDeploySharedMountPod(ctx, f, sharedVR)

		ginkgo.By("Verifying no Cloud Profiler logs appear in the Mounter Pod")
		logs, err := specs.GetMounterPodLogs(f.Namespace.Name, mounterPod.Name)
		framework.ExpectNoError(err, "failed to get Mounter Pod logs")
		gomega.Expect(logs).NotTo(gomega.ContainSubstring("Running cloud profiler on"), "unexpected cloud profiler startup log in Mounter Pod")
		gomega.Expect(logs).NotTo(gomega.ContainSubstring("Cloud Profiler for GCSFuse"), "unexpected gcsfuse cloud profiler log in Mounter Pod")
		gomega.Expect(logs).NotTo(gomega.ContainSubstring("Setting label in GCSFuse mount options"), "unexpected cloud-profiler-label in GCSFuse mount options")
		gomega.Expect(logs).NotTo(gomega.ContainSubstring("--enable-cloud-profiler"), "unexpected --enable-cloud-profiler flag in GCSFuse args")

		ginkgo.By("Verifying workload pod can write and read from its shared-mounted volume")
		workloadPod.VerifyRWMount(f, sharedMountPath)
		testFilePath := fmt.Sprintf("%s/test-profiler-disabled.txt", sharedMountPath)
		testContent := "hello from shared mount cloud profiler disabled test"
		workloadPod.VerifyWriteAndReadFile(f, testFilePath, testContent)
	})

	// TC: In-Place Pod Restart with Shared Mount Test
	// Create a PV with sharedMount: true, a PodTemplate, and a PVC referencing the template.
	// Deploy a workload pod referencing the PVC, configured with container restartPolicyRules:
	//   restartPolicyRules:
	//     - action: RestartAllContainers
	//       exitCodes:
	//         operator: In
	//         values:
	//           - 88
	// Workload container performs constant I/O (appending heartbeats to the shared mount every 2s).
	// Confirm that both the workload pod and the external Mounter Pod are created and running (0 restarts).
	// Trigger an in-place container restart by having the container exit with code 88.
	// Verify that Kubelet restarts the workload container in-place (restart count increments to 1) while the Mounter Pod remains untouched with 0 restarts.
	// Verify that the restarted container automatically resumes constant I/O to the shared mount without errors.
	ginkgo.It("[shared-mount] should verify in-place container restart within workload pod preserves shared mount", func() {
		init(1)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(1))
		gomega.Expect(l.volumeResourceList[0]).ToNot(gomega.BeNil())
		sharedVR := l.volumeResourceList[0]

		mountPath := "/data/gcs"
		heartbeatFile := fmt.Sprintf("%s/heartbeat.txt", mountPath)

		ginkgo.By("Configuring and deploying the workload pod referencing the shared-mount PVC with container restartPolicyRules and constant I/O")
		// Deploy the workload pod directly instead of using setupAndDeploySharedMountPod because NewTestPod
		// defaults to 'tail -f /dev/null' as PID 1, which ignores SIGTERM. We run a constant I/O heartbeat loop
		// with a trap on signal 15 (SIGTERM) to exit with code 88 and trigger RestartAllContainers.
		workloadPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		workloadPod.InplacePodRestart()
		workloadPod.SetupVolume(sharedVR, sharedVolName, mountPath, false /* readOnly */)
		workloadPod.SetCommand(fmt.Sprintf("trap 'exit 88' 15; while true; do echo \"$(date) - heartbeat\" >> %s; sleep 2; done", heartbeatFile))
		workloadPod.Create(ctx)
		defer workloadPod.Cleanup(ctx)

		ginkgo.By("Waiting for the workload pod to be running")
		workloadPod.WaitForRunning(ctx)
		workloadPod.VerifySidecarPresence(false /* expectPresent */)

		nodeName := workloadPod.GetNode()

		ginkgo.By("Confirming both the workload pod and the external Mounter Pod are created and running with 0 restarts")
		verifyMounterPodNoRestarts := func(pod *corev1.Pod) {
			gomega.Expect(pod.Status.ContainerStatuses).ToNot(gomega.BeEmpty(), "expected mounter pod to have container statuses")
			for _, cs := range pod.Status.ContainerStatuses {
				gomega.Expect(cs.RestartCount).To(gomega.Equal(int32(0)), fmt.Sprintf("expected mounter pod container %q to have 0 restarts, got %d", cs.Name, cs.RestartCount))
				gomega.Expect(cs.State.Running).ToNot(gomega.BeNil(), fmt.Sprintf("expected mounter pod container %q to be running", cs.Name))
			}
		}

		initialMounterPod := specs.GetMounterPod(ctx, f.ClientSet, f.Namespace.Name, nodeName)
		verifyMounterPodNoRestarts(initialMounterPod)
		initialWorkloadUID := workloadPod.GetUID()
		workloadPod.WaitForContainerRestart(ctx, specs.TesterContainerName, 0)

		ginkgo.By("Verifying initial constant I/O: recording pre-restart heartbeat state")
		workloadPod.VerifyRWMount(f, mountPath)
		var preRestartCount int
		var preRestartLastLine string
		// Commands return 0 if file is missing to let Eventually retry instead of failing immediately.
		gomega.Eventually(ctx, func(g gomega.Gomega) {
			output := workloadPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, fmt.Sprintf("[ -f %s ] && wc -l < %s || echo 0", heartbeatFile, heartbeatFile))
			count, err := strconv.Atoi(strings.TrimSpace(output))
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(count).To(gomega.BeNumerically(">", 0), "expected at least one heartbeat written before restart")
			preRestartCount = count

			lastLine := workloadPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, fmt.Sprintf("[ -f %s ] && tail -n 1 %s || true", heartbeatFile, heartbeatFile))
			preRestartLastLine = strings.TrimSpace(lastLine)
			g.Expect(preRestartLastLine).ToNot(gomega.BeEmpty(), "expected non-empty last heartbeat line")
		}, "30s", "2s").Should(gomega.Succeed())

		ginkgo.By("Triggering container exit with code 88 to activate RestartAllContainers restartPolicyRule")
		workloadPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, "(sleep 1 && kill -15 1) &")

		ginkgo.By("Verifying Kubelet restarts the workload container in-place (restart count increments to 1)")
		workloadPod.WaitForContainerRestart(ctx, specs.TesterContainerName, 1)

		ginkgo.By("Verifying workload pod identity is preserved (in-place restart, not pod recreation)")
		gomega.Expect(workloadPod.GetUID()).To(gomega.Equal(initialWorkloadUID), "expected workload pod UID to be preserved across container restart")
		gomega.Expect(workloadPod.GetNode()).To(gomega.Equal(nodeName), "expected workload pod to remain on the same node")

		ginkgo.By("Verifying the external Mounter Pod remains untouched with 0 restarts")
		updatedMounterPod := specs.GetMounterPod(ctx, f.ClientSet, f.Namespace.Name, nodeName)
		gomega.Expect(updatedMounterPod.UID).To(gomega.Equal(initialMounterPod.UID), "expected mounter pod UID to be unchanged")
		verifyMounterPodNoRestarts(updatedMounterPod)

		ginkgo.By("Verifying the restarted container preserved pre-restart data and kept writing new heartbeats without error")
		workloadPod.VerifyRWMount(f, mountPath)
		// Verify pre-restart data persists on the shared mount.
		workloadPod.VerifyReadFile(f, heartbeatFile, preRestartLastLine)

		// Verify the restarted container kept writing new heartbeats (count increased beyond pre-restart count).
		// Command returns 0 if file is missing to let Eventually retry instead of failing immediately.
		gomega.Eventually(ctx, func(g gomega.Gomega) {
			output := workloadPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, fmt.Sprintf("[ -f %s ] && wc -l < %s || echo 0", heartbeatFile, heartbeatFile))
			count, err := strconv.Atoi(strings.TrimSpace(output))
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(count).To(gomega.BeNumerically(">", preRestartCount),
				fmt.Sprintf("expected heartbeat count (%d) to increase beyond pre-restart count (%d)", count, preRestartCount))
		}, "30s", "2s").Should(gomega.Succeed())

		ginkgo.By("Verifying that no errors occurred during container I/O operations")
		logs, err := e2epod.GetPodLogs(ctx, f.ClientSet, f.Namespace.Name, workloadPod.GetPodName(), specs.TesterContainerName)
		framework.ExpectNoError(err, "failed to get workload container logs")
		gomega.Expect(strings.ToLower(logs)).NotTo(gomega.ContainSubstring("error"), "expected no errors in workload container logs")
	})

	// TC: Shared Mount Metrics Test - Scenario 1: Single Volume Metrics Emission
	// 1. Create a PV/PVC with sharedMount: true.
	// 2. Create a workload pod referencing the PVC.
	// 3. Verify that exactly one Mounter Pod is created for the volume.
	// 4. Exec into the workload pod and perform file operations (read, write, touch, ls, rm) on the mount path to generate activity.
	// 5. Scrape Prometheus metrics from the CSI driver node endpoint.
	// 6. Verify that metrics exist for the volume and that the pod_name label matches the Mounter Pod name (rather than the workload pod name).
	ginkgo.It("[shared-mount] metrics should emit metrics for a single volume with mounter pod name label", func() {
		init(1)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(1))
		gomega.Expect(l.volumeResourceList[0]).ToNot(gomega.BeNil())
		sharedVR := l.volumeResourceList[0]

		ginkgo.By("Configuring and deploying the workload pod referencing the shared-mount PVC")
		workloadPod, mounterPod := setupAndDeploySharedMountPod(ctx, f, sharedVR)
		defer workloadPod.Cleanup(ctx)

		ginkgo.By("Performing file operations inside the workload pod to generate file activity")
		performSharedMountFileOperations(workloadPod, sharedMountPath)

		ginkgo.By("Scraping Prometheus metrics and verifying volume metrics")
		bucketName := sharedVR.Pv.Spec.CSI.VolumeHandle
		volumeName := sharedVR.Pv.Name

		gomega.Eventually(ctx, func(g gomega.Gomega) {
			families, err := scrapePrometheusMetrics(workloadPod, sharedVR, sharedMountPath)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			verifyVolumeMetrics(g, families, bucketName, volumeName, mounterPod.Name, workloadPod.GetPodName(), f.Namespace.Name)
		}, "1m", "5s").Should(gomega.Succeed())
	})

	// TC: Shared Mount Metrics Test - Scenario 2: Multiple Volumes on Single Workload Pod
	// 1. Create two distinct PV/PVCs with sharedMount: true.
	// 2. Create a single workload pod referencing both PVCs.
	// 3. Verify that exactly two separate Mounter Pods are created (one per volume).
	// 4. Exec into the workload pod and generate file activity on both mount paths.
	// 5. Scrape Prometheus metrics from the CSI driver node endpoint.
	// 6. Verify that metrics are exported separately for each volume, with each set of metrics correctly labeled with its corresponding Mounter Pod name.
	ginkgo.It("[shared-mount] metrics should emit separate metrics for multiple volumes on a single workload pod", func() {
		init(2, specs.ForceNewBucketPrefix)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(2))
		vr1 := l.volumeResourceList[0]
		vr2 := l.volumeResourceList[1]
		gomega.Expect(vr1).ToNot(gomega.BeNil())
		gomega.Expect(vr2).ToNot(gomega.BeNil())

		mountPath1 := "/mnt/shared-1"
		mountPath2 := "/mnt/shared-2"

		ginkgo.By("Configuring and deploying a single workload pod referencing both shared-mount PVCs")
		workloadPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		workloadPod.SetupVolume(vr1, "shared-vol-1", mountPath1, false /* readOnly */)
		workloadPod.SetupVolume(vr2, "shared-vol-2", mountPath2, false /* readOnly */)
		workloadPod.Create(ctx)
		defer workloadPod.Cleanup(ctx)

		ginkgo.By("Waiting for the workload pod to be running")
		workloadPod.WaitForRunning(ctx)
		workloadPod.VerifySidecarPresence(false /* expectPresent */)

		nodeName := workloadPod.GetNode()

		ginkgo.By("Verifying exactly two separate Mounter Pods are created on the node")
		mounterPods := specs.VerifyMounterPods(ctx, f.ClientSet, f.Namespace.Name, 2, nodeName)

		ginkgo.By("Generating file activity on both mount paths")
		performSharedMountFileOperations(workloadPod, mountPath1)
		performSharedMountFileOperations(workloadPod, mountPath2)

		ginkgo.By("Scraping Prometheus metrics and verifying separate metrics for each volume")
		bucket1 := vr1.Pv.Spec.CSI.VolumeHandle
		bucket2 := vr2.Pv.Spec.CSI.VolumeHandle
		volName1 := vr1.Pv.Name
		volName2 := vr2.Pv.Name
		createdMounterNames := []string{mounterPods.Items[0].Name, mounterPods.Items[1].Name}

		gomega.Eventually(ctx, func(g gomega.Gomega) {
			families, err := scrapePrometheusMetrics(workloadPod, vr1, mountPath1)
			g.Expect(err).NotTo(gomega.HaveOccurred())

			mounterPodName1 := getMounterPodNameForVolume(families, bucket1, volName1, f.Namespace.Name)
			mounterPodName2 := getMounterPodNameForVolume(families, bucket2, volName2, f.Namespace.Name)

			g.Expect(mounterPodName1).ToNot(gomega.BeEmpty(), fmt.Sprintf("expected to find Mounter Pod name for volume %s", volName1))
			g.Expect(mounterPodName2).ToNot(gomega.BeEmpty(), fmt.Sprintf("expected to find Mounter Pod name for volume %s", volName2))
			g.Expect(mounterPodName1).ToNot(gomega.Equal(mounterPodName2), "expected distinct Mounter Pods for distinct volumes")

			g.Expect(createdMounterNames).To(gomega.ContainElement(mounterPodName1))
			g.Expect(createdMounterNames).To(gomega.ContainElement(mounterPodName2))

			verifyVolumeMetrics(g, families, bucket1, volName1, mounterPodName1, workloadPod.GetPodName(), f.Namespace.Name)
			verifyVolumeMetrics(g, families, bucket2, volName2, mounterPodName2, workloadPod.GetPodName(), f.Namespace.Name)
		}, "1m", "5s").Should(gomega.Succeed())
	})

	// TC: Shared Mount Metrics Test - Scenario 3: Multiple Workload Pods Sharing the Same Volume
	// 1. Create a PV/PVC with sharedMount: true.
	// 2. Create two workload pods (Pod A and Pod B) on the same node referencing the same PVC.
	// 3. Verify that exactly one shared Mounter Pod is created for the volume.
	// 4. Exec into both Pod A and Pod B to write data and perform file operations on their respective mount paths.
	// 5. Scrape Prometheus metrics from the CSI driver node endpoint.
	// 6. Verify that metrics for the volume are collected under the shared Mounter Pod name and reflect the aggregated operations performed by both workload pods.
	ginkgo.It("[shared-mount] metrics should collect aggregated metrics under shared mounter pod for multiple workload pods", func() {
		init(1)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(1))
		gomega.Expect(l.volumeResourceList[0]).ToNot(gomega.BeNil())
		sharedVR := l.volumeResourceList[0]

		ginkgo.By("Configuring and deploying workload Pod A referencing the shared-mount PVC")
		podA, mounterPod := setupAndDeploySharedMountPod(ctx, f, sharedVR)
		defer podA.Cleanup(ctx)
		nodeName := podA.GetNode()

		ginkgo.By("Configuring and deploying workload Pod B on the same node referencing the same PVC")
		podB := specs.NewTestPod(f.ClientSet, f.Namespace)
		podB.SetupVolume(sharedVR, sharedVolName, sharedMountPath, false /* readOnly */)
		podB.SetNodeAffinity(nodeName, true /* sameNode */)
		podB.Create(ctx)
		defer podB.Cleanup(ctx)

		ginkgo.By("Waiting for workload Pod B to be running on the same node")
		podB.WaitForRunning(ctx)
		podB.VerifySidecarPresence(false /* expectPresent */)
		gomega.Expect(podB.GetNode()).To(gomega.Equal(nodeName), "expected Pod B to be scheduled on the same node as Pod A")

		ginkgo.By("Verifying exactly one shared Mounter Pod is created for the volume")
		specs.VerifyMounterPods(ctx, f.ClientSet, f.Namespace.Name, 1, nodeName)

		ginkgo.By("Performing file operations from Pod A")
		podAFile := fmt.Sprintf("%s/file-from-pod-a.txt", sharedMountPath)
		podA.VerifyWriteAndReadFile(f, podAFile, "data from workload pod A")
		performSharedMountFileOperations(podA, sharedMountPath)

		ginkgo.By("Performing file operations from Pod B")
		podBFile := fmt.Sprintf("%s/file-from-pod-b.txt", sharedMountPath)
		podB.VerifyWriteAndReadFile(f, podBFile, "data from workload pod B")
		podB.VerifyReadFile(f, podAFile, "data from workload pod A")
		performSharedMountFileOperations(podB, sharedMountPath)

		ginkgo.By("Scraping Prometheus metrics and verifying aggregated operations under shared mounter pod")
		bucketName := sharedVR.Pv.Spec.CSI.VolumeHandle
		volumeName := sharedVR.Pv.Name

		gomega.Eventually(ctx, func(g gomega.Gomega) {
			families, err := scrapePrometheusMetrics(podA, sharedVR, sharedMountPath)
			g.Expect(err).NotTo(gomega.HaveOccurred())

			verifyVolumeMetrics(g, families, bucketName, volumeName, mounterPod.Name, podA.GetPodName(), f.Namespace.Name)
			verifyNoMetricsForPod(g, families, podB.GetPodName())

			// verifyVolumeMetrics already asserted fs_ops_count is present for this Mounter
			// Pod, so just total it up to check both pods' operations are aggregated.
			metricsList := metricsForVolume(families["fs_ops_count"], bucketName, mounterPod.Name, volumeName, f.Namespace.Name, true /* expectEmptyPodUID */)

			var totalFsOps uint64
			for _, m := range metricsList {
				totalFsOps += uint64(m.GetCounter().GetValue())
			}
			g.Expect(totalFsOps).To(gomega.BeNumerically(">", 10), "expected aggregated fs_ops_count to reflect operations from both pods")
		}, "1m", "5s").Should(gomega.Succeed())
	})

	// TC: GCSFuse Profiles with Shared Mount Test
	// 1. Create a PV/PVC with sharedMount: true bound to a GCSFuse profile StorageClass, with the
	//    PV overriding the recommended metadata stat cache size.
	// 2. Create a workload pod referencing the PVC.
	// 3. Verify the placeholder file cache volumes and volume mounts are injected into the Mounter
	//    Pod instead of the workload pod, which has no gcsfuse sidecar to host them.
	// 4. Verify the Mounter Pod receives the recommendation, merged with the mount options from
	//    the StorageClass and the PV.
	// 5. Verify the workload pod can read from and write to the shared mount.
	ginkgo.It("[shared-mount] profiles should inject placeholder cache volumes into the Mounter Pod and merge the recommendation with StorageClass and PV mount options", func() {
		if !GCSFuseProfilesEnabled {
			e2eskipper.Skipf("GCSFuse profiles are not enabled for this test run")
		}
		if isProfilesV2(ctx, f.ClientSet) {
			e2eskipper.Skipf("Skipping shared mount profiles test when Profiles V2 is enabled because shared mount does not support Profiles V2")
		}

		init(1, specs.SharedMountProfilesPrefix)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(1))
		sharedVR := l.volumeResourceList[0]

		ginkgo.By("Configuring and deploying the workload pod referencing the shared-mount profile PVC")
		workloadPod, mounterPod := setupAndDeploySharedMountPod(ctx, f, sharedVR)

		// placeholderCacheVolumes returns the placeholder file cache volumes in the pod spec,
		// keyed by volume name.
		placeholderCacheVolumes := func(pod *corev1.Pod) map[string]corev1.Volume {
			found := map[string]corev1.Volume{}
			for _, volume := range pod.Spec.Volumes {
				switch volume.Name {
				case webhook.SidecarContainerFileCacheEphemeralDiskVolumeName, webhook.SidecarContainerFileCacheRamDiskVolumeName:
					found[volume.Name] = volume
				}
			}

			return found
		}

		// placeholderCacheMountPaths returns the mount paths of the placeholder file cache volume
		// mounts in the given containers, keyed by volume name.
		placeholderCacheMountPaths := func(containers []corev1.Container) map[string]string {
			found := map[string]string{}
			for _, container := range containers {
				for _, volumeMount := range container.VolumeMounts {
					switch volumeMount.Name {
					case webhook.SidecarContainerFileCacheEphemeralDiskVolumeName, webhook.SidecarContainerFileCacheRamDiskVolumeName:
						found[volumeMount.Name] = volumeMount.MountPath
					}
				}
			}

			return found
		}

		ginkgo.By("Verifying the placeholder file cache volumes are NOT injected into the workload pod")
		workloadPodSpec, err := workloadPod.RefreshPod(ctx)
		framework.ExpectNoError(err, "failed to get the workload pod")
		gomega.Expect(placeholderCacheVolumes(workloadPodSpec)).To(gomega.BeEmpty())
		gomega.Expect(placeholderCacheMountPaths(workloadPodSpec.Spec.Containers)).To(gomega.BeEmpty())

		ginkgo.By("Verifying the placeholder file cache volumes are injected into the Mounter Pod")
		mounterVolumes := placeholderCacheVolumes(mounterPod)
		gomega.Expect(mounterVolumes).To(gomega.HaveLen(2))
		gomega.Expect(mounterVolumes).To(gomega.HaveKey(webhook.SidecarContainerFileCacheEphemeralDiskVolumeName))
		gomega.Expect(mounterVolumes).To(gomega.HaveKey(webhook.SidecarContainerFileCacheRamDiskVolumeName))
		gomega.Expect(mounterVolumes[webhook.SidecarContainerFileCacheEphemeralDiskVolumeName].EmptyDir).ToNot(gomega.BeNil())
		gomega.Expect(mounterVolumes[webhook.SidecarContainerFileCacheRamDiskVolumeName].EmptyDir).ToNot(gomega.BeNil())

		gomega.Expect(mounterPod.Spec.Containers).To(gomega.HaveLen(1))
		gomega.Expect(mounterPod.Spec.Containers[0].Name).To(gomega.Equal(util.MounterPodNamePrefix))
		gomega.Expect(placeholderCacheMountPaths(mounterPod.Spec.Containers)).To(gomega.Equal(map[string]string{
			webhook.SidecarContainerFileCacheEphemeralDiskVolumeName: webhook.SidecarContainerFileCacheEphemeralDiskVolumeMountPath,
			webhook.SidecarContainerFileCacheRamDiskVolumeName:       webhook.SidecarContainerFileCacheRamDiskVolumeMountPath,
		}))

		ginkgo.By("Verifying the recommendation targets the Mounter Pod and honors the PV cache override")
		// Under shared mount the recommendation is made against the Mounter Pod rather than the
		// workload pod, so the log line is keyed to the Mounter Pod's name.
		var recommendation profiles.GCSFuseCSIRecommendationLog
		gomega.Eventually(ctx, func(g gomega.Gomega) {
			line, err := workloadPod.FindDriverLogLineContaining(gcsFuseCsiRecommendationLog, mounterPod.Name)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(line).NotTo(gomega.BeEmpty(), "no matching log line found")
			g.Expect(json.Unmarshal([]byte(line), &recommendation)).To(gomega.Succeed(), fmt.Sprintf("failed to parse the recommendation log line %q", line))
		}, retryTimeout, retryPolling).Should(gomega.Succeed())

		gomega.Expect(recommendation.Target.ContainerName).To(gomega.Equal(util.MounterPodNamePrefix))
		gomega.Expect(recommendation.Target.PVName).To(gomega.Equal(sharedVR.Pv.Name))
		gomega.Expect(recommendation.Decision.MetadataStatCacheBytes).To(gomega.Equal(int64(sharedMountProfilesOverrideStatCacheMiB*mib)),
			"expected the PV metadata stat cache override to win over the recommendation")
		gomega.Expect(recommendation.Decision.FileCacheBytes).To(gomega.Equal(int64(sharedMountProfilesRecommendedFileCacheMiB * mib)))
		gomega.Expect(recommendation.Decision.FileCacheMedium).To(gomega.BeElementOf(util.MediumRAM, util.MediumLSSD))

		ginkgo.By("Verifying the Mounter Pod merged the StorageClass and PV mount options with the recommendation")
		expectedCacheDir := webhook.SidecarContainerFileCacheRamDiskVolumeMountPath
		if recommendation.Decision.FileCacheMedium == util.MediumLSSD {
			expectedCacheDir = webhook.SidecarContainerFileCacheEphemeralDiskVolumeMountPath
		}
		mounterPodLogs, err := specs.GetMounterPodLogs(f.Namespace.Name, mounterPod.Name)
		framework.ExpectNoError(err, "failed to get the Mounter Pod logs")
		for _, expected := range []string{
			// Contributed by the profile StorageClass.
			fmt.Sprintf("%s:%s", profileMountOptionKey, "aiml-training"),
			// Contributed by the PV, overriding the recommended size.
			fmt.Sprintf("%s:%d", metadataStatCacheMaxSizeMiBMountOptionKey, sharedMountProfilesOverrideStatCacheMiB),
			// Contributed by the recommendation.
			fmt.Sprintf("%s:%d", fileCacheSizeMiBMountOptionKey, sharedMountProfilesRecommendedFileCacheMiB),
			fmt.Sprintf("%s:%s", cacheDirKey, expectedCacheDir),
		} {
			gomega.Expect(mounterPodLogs).To(gomega.ContainSubstring(expected))
		}
		// Unlike the sidecar architecture, the Mounter Pod serves a single volume, so gcsfuse is
		// pointed at the cache volume root instead of a per-volume subdirectory.
		gomega.Expect(mounterPodLogs).ToNot(gomega.ContainSubstring(expectedCacheDir + "/.volumes"))

		ginkgo.By("Verifying the workload pod can write and read from its shared-mounted volume")
		workloadPod.VerifyRWMount(f, sharedMountPath)
		testFilePath := fmt.Sprintf("%s/test-profiles.txt", sharedMountPath)
		testContent := "hello from the shared mount profiles test"
		workloadPod.VerifyWriteAndReadFile(f, testFilePath, testContent)
	})

	// TC: Error Propagation Test
	// Verify that a GCSFuse failure inside the Mounter Pod is surfaced to the workload pod. An
	// invalid mount option makes the Mounter Pod's GCSFuse process fail to start, so the Mounter
	// Pod writes the failure to the error file in its gke-gcsfuse-tmp emptyDir. The CSI driver
	// reads that error file while serving the workload pod's volume request and returns the
	// failure, which Kubelet records on the workload pod as a FailedMount event.
	ginkgo.It("[shared-mount] should propagate Mounter Pod GCSFuse errors to the workload pod", func() {
		init(1, specs.SharedMountInvalidMountOptionsVolumePrefix)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(1))
		gomega.Expect(l.volumeResourceList[0]).ToNot(gomega.BeNil())

		ginkgo.By("Configuring and deploying the workload pod referencing the shared-mount PVC")
		// The mount is expected to fail, so the pod never becomes running and
		// setupAndDeploySharedMountPod cannot be reused here.
		tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		tPod.SetupVolume(l.volumeResourceList[0], sharedVolName, sharedMountPath, false /* readOnly */)
		tPod.Create(ctx)
		defer tPod.Cleanup(ctx)

		ginkgo.By("Checking that the Mounter Pod GCSFuse error is surfaced to the workload pod")
		tPod.WaitForFailedMountError(ctx, codes.InvalidArgument.String())
		tPod.WaitForFailedMountError(ctx, "-invalid-option")
	})

	// TC: fsGroup with Shared Mount Test
	// Verify Linux fsGroup permission delegation, file ownership, and cross-pod collaboration over a
	// single shared mount. Four pods test the different fsGroup configurations, all carrying fsGroup 3003:
	//   Pod A (1001/2002) rw       - Default Read/Write and Metadata
	//   Pod B (4004/5005) rw       - cross-UID collaboration on the same mount
	//   Pod C (1001/2002) readOnly - kernel read-only enforcement over fsGroup write bits
	//   Pod D (root)      rw       - a subprocess outside the fsGroup, reachable only by dropping
	//                                privileges, since admission guarantees every pod is a member
	//
	// The webhook's rejection of a mismatched fsGroup is deliberately NOT retested here; it is
	// already asserted by the PodTemplate overrides spec above.
	ginkgo.It("[shared-mount] should delegate fsGroup ownership and enforce read-only, non-member, and cross-pod access on a shared mount", func() {
		init(1)
		defer cleanup()

		gomega.Expect(l.volumeResourceList).To(gomega.HaveLen(1))
		gomega.Expect(l.volumeResourceList[0]).ToNot(gomega.BeNil())
		sharedVR := l.volumeResourceList[0]
		gomega.Expect(sharedVR.Pvc).ToNot(gomega.BeNil())

		fsGroupStr := strconv.FormatInt(sharedMountFSGroup, 10)
		file1 := fmt.Sprintf("%s/file1.txt", sharedMountPath)
		file2 := fmt.Sprintf("%s/file2.txt", sharedMountPath)
		dir1 := fmt.Sprintf("%s/dir1", sharedMountPath)
		podAContent := "hello from pod A"
		podBAppend := "appended by pod B"
		podBContent := "hello from pod B"
		podAAppend := "appended by pod A"

		// The default mounter PodTemplate provisioned by PrepareTest carries no fsGroup, and a pod
		// with an fsGroup is rejected against such a template, so this spec needs its own.
		templateName := "fsgroup-mounter-template-" + rand.String(6)
		ginkgo.By(fmt.Sprintf("Creating the mounter PodTemplate %s with fsGroup %s", templateName, fsGroupStr))
		_, err := specs.CreateMounterPodTemplate(ctx, f.ClientSet, f.Namespace.Name, specs.MounterPodTemplateOptions{
			Name:               templateName,
			ServiceAccountName: specs.K8sServiceAccountName,
			FSGroup:            ptr.To(sharedMountFSGroup),
		})
		framework.ExpectNoError(err, "failed to create the fsGroup mounter pod template")

		// Must happen before the first SetupVolume call, which otherwise defaults the PVC to the
		// fsGroup-less template.
		ginkgo.By(fmt.Sprintf("Annotating the PVC %s with the PodTemplate", sharedVR.Pvc.Name))
		annotateMounterPodTemplate(ctx, f, sharedVR, templateName)

		// newFSGroupPod builds a workload pod on the shared volume. fsGroup is not a parameter: every
		// pod on this volume must match the PodTemplate's. The pod's default ServiceAccountName is
		// already K8sServiceAccountName, which the template also pins, so admission accepts it.
		newFSGroupPod := func(uid, gid int, readOnly bool, nodeName string) *specs.TestPod {
			tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
			tPod.SetNonRootSecurityContext(uid, gid, int(sharedMountFSGroup))
			tPod.SetupVolume(sharedVR, sharedVolName, sharedMountPath, readOnly)
			if nodeName != "" {
				tPod.SetNodeAffinity(nodeName, true /* sameNode */)
			}

			return tPod
		}

		// verifyOwnershipAndMode asserts the mode and GID gcsfuse reports for path. `ls -ln` columns
		// are: mode links uid gid size date name, and -d makes a directory report itself rather than
		// its contents. The UID column is intentionally not asserted: the driver passes only
		// gid=/file-mode=/dir-mode= to gcsfuse, so the reported owner is the Mounter Pod's gcsfuse
		// process rather than the workload that created the file.
		verifyOwnershipAndMode := func(tPod *specs.TestPod, path, expectedMode string) {
			out := tPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, fmt.Sprintf("ls -lnd %s | awk '{print $1, $4}'", path))
			gomega.Expect(strings.TrimSpace(out)).To(gomega.Equal(fmt.Sprintf("%s %s", expectedMode, fsGroupStr)),
				fmt.Sprintf("expected %s to report mode %s and GID %s", path, expectedMode, fsGroupStr))
		}

		// Scenario A: single non-root pod with fsGroup.
		ginkgo.By("Deploying Pod A (UID 1001, GID 2002) referencing the shared-mount PVC")
		podA := newFSGroupPod(1001, 2002, false /* readOnly */, "")
		podA.Create(ctx)
		defer podA.Cleanup(ctx)
		podA.WaitForRunning(ctx)
		podA.VerifySidecarPresence(false /* expectPresent */)
		nodeName := podA.GetNode()

		ginkgo.By("Verifying exactly one Mounter Pod backs the volume")
		specs.VerifyMounterPods(ctx, f.ClientSet, f.Namespace.Name, 1, nodeName)

		ginkgo.By("Verifying Pod A can write a file and create a directory on the shared mount")
		podA.VerifyRWMount(f, sharedMountPath)
		podA.VerifyWriteAndReadFile(f, file1, podAContent)
		podA.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mkdir -p %s", dir1))

		ginkgo.By("Verifying the new file and directory carry the gcsfuse GID and modes")
		verifyOwnershipAndMode(podA, file1, sharedMountExpectedFileMode)
		verifyOwnershipAndMode(podA, dir1, sharedMountExpectedDirMode)

		// Scenario B: cross-pod collaboration between two different UIDs on one mount.
		ginkgo.By("Deploying Pod B (UID 4004, GID 5005) on the same node, sharing the volume")
		podB := newFSGroupPod(4004, 5005, false /* readOnly */, nodeName)
		podB.Create(ctx)
		defer podB.Cleanup(ctx)
		podB.WaitForRunning(ctx)
		gomega.Expect(podB.GetNode()).To(gomega.Equal(nodeName), "expected Pod B to be scheduled on the same node as Pod A")

		ginkgo.By("Verifying the second pod reuses the same Mounter Pod rather than spawning another")
		specs.VerifyMounterPods(ctx, f.ClientSet, f.Namespace.Name, 1, nodeName)

		ginkgo.By("Verifying Pod B reads Pod A's file and appends to it")
		podB.VerifyRWMount(f, sharedMountPath)
		podB.VerifyReadFile(f, file1, podAContent)
		podB.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("echo '%s' >> %s", podBAppend, file1))

		ginkgo.By("Verifying Pod A sees Pod B's appended content alongside its own")
		podA.VerifyReadFile(f, file1, podBAppend)
		podA.VerifyReadFile(f, file1, podAContent)

		ginkgo.By("Verifying Pod B can create a file that Pod A reads and appends to")
		podB.VerifyWriteAndReadFile(f, file2, podBContent)
		podA.VerifyReadFile(f, file2, podBContent)
		podA.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("echo '%s' >> %s", podAAppend, file2))
		podB.VerifyReadFile(f, file2, podAAppend)

		ginkgo.By("Verifying both shared files still report the gcsfuse GID and mode after cross-pod writes")
		verifyOwnershipAndMode(podA, file1, sharedMountExpectedFileMode)
		verifyOwnershipAndMode(podB, file2, sharedMountExpectedFileMode)

		// Scenario C: read-only volume, mounted from the same shared mount as the rw pods above.
		ginkgo.By("Deploying Pod C with the volume mounted read-only on the same node")
		podC := newFSGroupPod(1001, 2002, true /* readOnly */, nodeName)
		podC.Create(ctx)
		defer podC.Cleanup(ctx)
		podC.WaitForRunning(ctx)

		ginkgo.By("Verifying Pod C can read and list the shared mount")
		podC.VerifyROMount(f, sharedMountPath)
		podC.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("ls -l %s", sharedMountPath))
		podC.VerifyReadFile(f, file1, podAContent)

		ginkgo.By("Verifying the kernel read-only mount takes precedence over the fsGroup write permission")
		podC.VerifyExecInPodFailWithMessage(f, specs.TesterContainerName, fmt.Sprintf("echo blocked > %s/ro-new.txt", sharedMountPath), "Read-only file system")
		podC.VerifyExecInPodFailWithMessage(f, specs.TesterContainerName, fmt.Sprintf("echo blocked >> %s", file1), "Read-only file system")
		podC.VerifyExecInPodFailWithMessage(f, specs.TesterContainerName, fmt.Sprintf("mkdir %s/ro-dir", sharedMountPath), "Read-only file system")

		// Scenario D: a process with no fsGroup membership. Pod D runs as root purely so it can drop
		// privileges; the pods above cannot, lacking CAP_SETUID.
		ginkgo.By("Deploying Pod D (root, fsGroup 3003) to exercise a process outside the fsGroup")
		podD := newFSGroupPod(0 /* root */, 0, false /* readOnly */, nodeName)
		podD.Create(ctx)
		defer podD.Cleanup(ctx)
		podD.WaitForRunning(ctx)

		ginkgo.By("Registering a non-member identity inside Pod D")
		// BusyBox su resolves users through /etc/passwd and rejects bare numeric UIDs.
		podD.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf(
			"echo '%s:x:%s:%s:::/bin/sh' >> /etc/passwd && echo '%s:x:%s:' >> /etc/group",
			sharedMountNonMemberUser, sharedMountNonMemberID, sharedMountNonMemberID, sharedMountNonMemberUser, sharedMountNonMemberID))

		ginkgo.By("Verifying the non-member process can read the baseline file but cannot modify it")
		podD.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("su %s -c 'cat %s'", sharedMountNonMemberUser, file1))
		podD.VerifyExecInPodFailWithMessage(f, specs.TesterContainerName, fmt.Sprintf("su %s -c 'echo blocked > %s'", sharedMountNonMemberUser, file1), "Permission denied")
		podD.VerifyExecInPodFailWithMessage(f, specs.TesterContainerName, fmt.Sprintf("su %s -c 'echo blocked >> %s'", sharedMountNonMemberUser, file1), "Permission denied")
		podD.VerifyExecInPodFailWithMessage(f, specs.TesterContainerName, fmt.Sprintf("su %s -c 'mkdir %s/nonmember-dir'", sharedMountNonMemberUser, sharedMountPath), "Permission denied")

	})
}
