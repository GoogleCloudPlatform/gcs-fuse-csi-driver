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
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"local/test/e2e/specs"
	"local/test/e2e/utils"

	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles"
	putil "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	ginkgo "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"google.golang.org/api/iterator"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/test/e2e/framework"
	e2epv "k8s.io/kubernetes/test/e2e/framework/pv"
	e2evolume "k8s.io/kubernetes/test/e2e/framework/volume"
	storageframework "k8s.io/kubernetes/test/e2e/storage/framework"
	admissionapi "k8s.io/pod-security-admission/api"

	// The client library for IAM Admin API
	control "cloud.google.com/go/storage/control/apiv2"
	"cloud.google.com/go/storage/control/apiv2/controlpb"
)

const (
	// StorageClass param keys.
	fuseFileCacheMediumPriorityKey           = "fuseFileCacheMediumPriority"
	fuseMemoryAllocatableFactorKey           = "fuseMemoryAllocatableFactor"
	fuseEphemeralStorageAllocatableFactorKey = "fuseEphemeralStorageAllocatableFactor"
	gcsfuseMetadataPrefetchOnMountKey        = "gcsfuseMetadataPrefetchOnMount"

	gcsFuseCsiDriverName = "gcsfuse.csi.storage.gke.io"

	metadataStatCacheMaxSizeMiBMountOptionKey = "metadata-cache:stat-cache-max-size-mb"
	fileCacheSizeMiBMountOptionKey            = "file-cache:max-size-mb"
	profileMountOptionKey                     = "profile"
	cacheDirKey                               = "cache-dir"

	anywhereCacheZonesKey           = "anywhereCacheZones"
	anywhereCacheAdmissionPolicyKey = "anywhereCacheAdmissionPolicy"
	anywhereCacheTTLKey             = "anywhereCacheTTL"
	bucketScanResyncPeriodKey       = "bucketScanResyncPeriod"
	bucketScanTimeoutKey            = "bucketScanTimeout"
	useBucketMetricsKey             = "useBucketMetrics"

	v2MemoryAllocatableFactorOverride    = 0.5
	v2MemoryAllocatableFactorOverrideStr = "0.5"
	v2MultiVolumeMemoryLimitMiB          = 512
	v2MultiVolumeMemoryLimitAnnotation   = "512Mi"
	v2DefaultMemoryAllocatableFactor     = 0.7
	v2FiniteStatCacheOverrideMiB         = 50
	scanOperationWarningReason           = "ScanOperationWarning"

	anywhereCacheBackoffDuration = 22 * time.Second
	acBackoffFactor              = 1.2
	acBackoffCap                 = 4000 * time.Second
	acBackoffSteps               = 30
	acBackoffJitter              = 0.1

	retryPolling = 5 * time.Second
	retryTimeout = 10 * time.Minute

	gcsFuseCsiRecommendationLog = "GCSFuseCSIRecommendation"

	acCreating = "creating"
	acReady    = "running"
	acDisabled = "disabled"

	vbm = storagev1.VolumeBindingWaitForFirstConsumer

	servingProfile       = "gcsfusecsi-serving"
	trainingProfile      = "gcsfusecsi-training"
	checkpointingProfile = "gcsfusecsi-checkpointing"

	controllerNS            = "gcs-fuse-csi-driver"
	controllerLabelSelector = "app=gcs-fuse-csi-driver"
)

var (
	availableProfiles                 = []string{servingProfile, trainingProfile, checkpointingProfile}
	projectID                         string
	projectNumber                     string
	controllerAnnotationValidationMap = map[string]string{
		putil.AnnotationLastUpdatedTime: "anything",
		putil.AnnotationStatus:          "completed",
		putil.AnnotationNumObjects:      "20099789",
		putil.AnnotationTotalSize:       "1422508687360",
	}
	bucketScanAnnotations = []string{
		putil.AnnotationStatus,
		putil.AnnotationNumObjects,
		putil.AnnotationTotalSize,
		putil.AnnotationLastUpdatedTime,
		putil.AnnotationLocationType,
		putil.AnnotationHNSEnabled,
	}
)

type gcsFuseCSIProfilesTestSuite struct {
	tsInfo                       storageframework.TestSuiteInfo
	storageControlClient         *control.StorageControlClient // Used to validate anywherecahe.
	anywhereCachesNeedingCleanup []string
}

// InitGcsFuseCSIProfilesTestSuite returns gcsFuseCSIMultiVolumeTestSuite that implements TestSuite interface.
func InitGcsFuseCSIProfilesTestSuite() storageframework.TestSuite {
	storageControlClient, err := control.NewStorageControlClient(context.Background())
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "Failed to create storage control client")

	return &gcsFuseCSIProfilesTestSuite{
		storageControlClient: storageControlClient,
		tsInfo: storageframework.TestSuiteInfo{
			Name: "profiles",
			TestPatterns: []storageframework.TestPattern{
				storageframework.DefaultFsPreprovisionedPV,
			},
		},
		anywhereCachesNeedingCleanup: []string{},
	}
}

func (t *gcsFuseCSIProfilesTestSuite) GetTestSuiteInfo() storageframework.TestSuiteInfo {
	return t.tsInfo
}

func (t *gcsFuseCSIProfilesTestSuite) SkipUnsupportedTests(_ storageframework.TestDriver, _ storageframework.TestPattern) {
}

func (t *gcsFuseCSIProfilesTestSuite) DefineTests(driver storageframework.TestDriver, pattern storageframework.TestPattern) {

	type local struct {
		config             *storageframework.PerTestConfig
		volumeResourceList []*storageframework.VolumeResource
	}
	var l local

	// Beware that it also registers an AfterEach which renders f unusable. Any code using
	// f must run inside an It or Context callback.
	f := framework.NewFrameworkWithCustomTimeouts("profiles", storageframework.GetDriverTimeouts(driver))
	f.NamespacePodSecurityEnforceLevel = admissionapi.LevelPrivileged
	ctx := context.Background()

	init := func(profilesV2 bool, configPrefix ...string) *storageframework.PerTestConfig {
		// Validate IAM Role exists. Currently disabled as the role is not created is not allowed in boskos projects.
		// TODO(fuechr): Reenable once we have a way to create the role in boskos projects.
		// projectID := os.Getenv(utils.ProjectEnvVar)
		// gomega.Expect(projectID).NotTo(gomega.BeEmpty())
		// err := utils.ValidateIAMRoleExists(ctx, projectID, utils.ProfilesUserRoleID)
		// gomega.Expect(err).NotTo(gomega.HaveOccurred(), "recieved err while validating profiles iam role: %v", err)

		l = local{}
		l.config = driver.PrepareTest(ctx, f)
		if len(configPrefix) > 0 {
			l.config.Prefix = configPrefix[0]
		}
		// Saving testScenario because l.config.Prefix gets overriden when calling  storageframework.createVolumeResourceOverriden (configPrefix is used to pass bucket names from test drivers create volume to tests).
		testScenario := l.config.Prefix

		if testScenario == specs.ProfilesOverrideAllOverridablePrefix && shouldTestAnywhereCache() {
			// Registered after PrepareTest so the caches are disabled before its
			// cleanup deletes the buckets (DeferCleanup runs in LIFO order).
			ginkgo.DeferCleanup(func() {
				t.disableAC(l.volumeResourceList, ctx)
			})
		}

		l.volumeResourceList = []*storageframework.VolumeResource{}

		// e2e/storage/framework does not support annotation injection on persistent volumes.
		// To follow current e2e workflow we will allow the framework to create the pv and pvcs without annotations,
		// then delete them, modify the spec to include the annotations and redeploy.
		// pvc is also deleted to set sc.
		// TODO(fuechr): Once e2e/storage/framework supports annotation injection, we can remove modifyAndRedeployPVCPVs function and call CreateVolumeResource with needed annotations directly.
		switch testScenario {
		case specs.ProfilesControllerCrashTestPrefix:
			l.volumeResourceList = append(l.volumeResourceList, storageframework.CreateVolumeResource(ctx, driver, l.config, pattern, e2evolume.SizeRange{}))
			l.volumeResourceList[0] = modifyAndRedeployPVCPVs(ctx, f, testScenario, l.config, l.volumeResourceList[0], checkpointingProfile, profilesV2) // Setting to checkpointing to avoid the anywhere cache worklfow.
		default:
			for i, profile := range availableProfiles {
				l.volumeResourceList = append(l.volumeResourceList, storageframework.CreateVolumeResource(ctx, driver, l.config, pattern, e2evolume.SizeRange{}))
				l.volumeResourceList[i] = modifyAndRedeployPVCPVs(ctx, f, testScenario, l.config, l.volumeResourceList[i], profile, profilesV2)
			}
		}
		return l.config
	}
	cleanup := func() {
		var cleanUpErrs []error

		for _, vr := range l.volumeResourceList {
			cleanUpErrs = append(cleanUpErrs, vr.CleanupResource(ctx))
		}
		err := utilerrors.NewAggregate(cleanUpErrs)
		framework.ExpectNoError(err, "while cleaning up")
	}

	getPV := func(pvName string, ctx context.Context) *v1.PersistentVolume {
		cs := l.config.Framework.ClientSet
		pv, err := cs.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to get PV %s", pv.Name)
		gomega.Expect(pv).NotTo(gomega.BeNil())
		return pv
	}

	// validatePVAnnotationsAndReturnScan checks that the given PV has the expected annotations.
	// It returns the scan timestamp found in the annotation last updated time.
	// If the expected value for an annotation is "anything", the value is not validated, only existence is checked.
	validatePVAnnotationsAndReturnScan := func(g gomega.Gomega, pvName string, expectedAnnotations map[string]string, ctx context.Context) string {
		klog.Infof("Validating PV %s has expected annotations: %v", pvName, expectedAnnotations)
		pv := getPV(pvName, ctx)
		var scanTime string

		for key, expectedValue := range expectedAnnotations {
			actualValue, exists := pv.Annotations[key]
			g.Expect(exists).To(gomega.BeTrue(), fmt.Sprintf("annotation %s not found on PV %s", key, pv.Name))
			if key == putil.AnnotationLastUpdatedTime {
				// Validating that bucket scan timestamp exists.
				scanTime = actualValue
			}
			if expectedValue == "anything" {
				continue
			}
			g.Expect(actualValue).To(gomega.Equal(expectedValue), fmt.Sprintf("annotation %s on PV %s: expected %s, got %s", key, pv.Name, expectedValue, actualValue))
		}
		return scanTime

	}

	ginkgo.It("should rescan pv after controller is killed", ginkgo.Serial, func(ctx context.Context) {
		IsOSSEnvVar := os.Getenv(specs.IsOSSEnvVar)
		if IsOSSEnvVar != "true" {
			ginkgo.Skip("Skipping profiles controller crash test for managed, killing the managed controller is not a supported operation")
		}
		if isProfilesV2(ctx, f.ClientSet) {
			// TODO(yaozile): Remove this V1-only test once Profiles V1 is removed.
			ginkgo.Skip("Skipping bucket rescan test when Profiles V2 is enabled because V2 does not run bucket scans")
		}

		testConfig := init(false, specs.ProfilesControllerCrashTestPrefix)
		killController(ctx, testConfig)
		defer cleanup()

		var lastScanTime string
		// Wait for controller to come back up and save the scan time for rescan validation.
		gomega.Eventually(func(g gomega.Gomega) {
			lastScanTime = validatePVAnnotationsAndReturnScan(g, l.volumeResourceList[0].Pv.Name, controllerAnnotationValidationMap, ctx)
			gomega.Expect(lastScanTime).NotTo(gomega.BeEmpty())
		}).WithTimeout(retryTimeout).WithPolling(retryPolling).Should(gomega.Succeed())

		// Verify pod came up succesfully.
		tPod := specs.NewTestPod(f.ClientSet, f.Namespace)

		// TODO(fuechr): Remove metadata prefetch annotations once oss tests follow the same defaults as the managed version.
		// Adding metadata prefetch annotations because oss tests do not follow the same defaults as the managed version, the defaults are 10Mi,
		// which is not sufficient for the heavy load of a 20 million object bucket as used in this test,
		// https://github.com/GoogleCloudPlatform/gcs-fuse-csi-driver/blob/155d3167e6652daa1d7c535102ac11bdc0fdccfe/cmd/webhook/main.go#L59.
		tPod.SetAnnotations(map[string]string{
			"gke-gcsfuse/metadata-prefetch-memory-limit":   "250Mi",
			"gke-gcsfuse/metadata-prefetch-memory-request": "250Mi",
		})
		tPod.SetupVolume(l.volumeResourceList[0], volumeName, mountPath, false)

		tPod.Create(ctx)
		defer tPod.Cleanup(ctx)

		tPod.WaitForRunning(ctx)

		// Kill the controller again and wait 5 min, expectation is the pv should be rescanned.
		killController(ctx, testConfig)

		ginkgo.By("Verifying PV was rescanned by checking updated timestamp")
		var newScanTime string
		gomega.Eventually(func(g gomega.Gomega) {
			newScanTime = validatePVAnnotationsAndReturnScan(gomega.Default, l.volumeResourceList[0].Pv.Name, controllerAnnotationValidationMap, ctx)
			g.Expect(newScanTime).NotTo(gomega.BeEmpty())
			g.Expect(newScanTime).NotTo(gomega.Equal(lastScanTime))
		}).WithTimeout(retryTimeout).WithPolling(retryPolling).Should(gomega.Succeed())

		ginkgo.By("Successfully verified PV rescan after controller restart")

	})

	// ginkgo.PrioritySpec is set high so this test runs early in the e2e queue
	// when a running AnywhereCache needs time to be disabled and deleted.
	ginkgo.It("should override profiles all overridable values", ginkgo.SpecPriority(10), func() {
		profilesV2 := isProfilesV2(ctx, f.ClientSet)
		err := utils.AddComputeBindingForAC(ctx)
		if err != nil {
			klog.Errorf("Failed while prepping anywherecache iam bindings for profiles tests: %v", err)
		}
		// Register cleanup before init so volumes created before a partial init
		// failure are still cleaned up. The closure reads l.volumeResourceList when
		// it runs, so it sees the volumes created by init.
		ginkgo.DeferCleanup(cleanup)
		init(profilesV2, specs.ProfilesOverrideAllOverridablePrefix)

		if profilesV2 {
			ginkgo.By("Verifying webhook injected storage class name into PV volumeAttributes")
			for _, vr := range l.volumeResourceList {
				pv := getPV(vr.Pv.Name, ctx)
				gomega.Expect(pv.Spec.CSI).NotTo(gomega.BeNil(), "PV %s should have CSI spec", pv.Name)
				gomega.Expect(pv.Spec.CSI.VolumeAttributes).To(
					gomega.HaveKeyWithValue(webhook.GcsfuseStorageClassNameVolumeAttribute, vr.Pv.Spec.StorageClassName),
					"PV %s should have storage class name injected into volumeAttributes", pv.Name,
				)
			}
		} else {
			for _, vr := range l.volumeResourceList {
				validatePVAnnotationsAndReturnScan(gomega.Default, vr.Pv.Name, map[string]string{
					putil.AnnotationNumObjects:      "40",
					putil.AnnotationTotalSize:       "50",
					putil.AnnotationStatus:          putil.ScanOverride,
					putil.AnnotationLastUpdatedTime: "anything", // This value is ignored, we just verify a timestamp was set
				}, ctx)
			}
		}

		ginkgo.By("Configuring the profiles pods")
		podsArray := []*specs.TestPod{}
		for _, vr := range l.volumeResourceList {
			tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
			tPod.SetupVolume(vr, volumeName, mountPath, false)

			tPod.OverrideGCSFuseCache()

			podsArray = append(podsArray, tPod)
		}

		ginkgo.By("Deploying the profiles pods")
		for _, tPod := range podsArray {
			tPod.Create(ctx)
			defer tPod.Cleanup(ctx)
		}

		ginkgo.By("Checking that the pods are running")
		for _, tPod := range podsArray {
			tPod.WaitForRunning(ctx)
		}

		if profilesV2 {
			ginkgo.By("Verifying no bucket scan annotations were written in Profiles V2")
			for _, vr := range l.volumeResourceList {
				verifyNoBucketScanAnnotations(getPV(vr.Pv.Name, ctx))
			}
		}

		ginkgo.By("Checking that the pod command exec with no error")
		for _, tPod := range podsArray {
			tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mount | grep %v | grep rw,", mountPath))
			tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("echo 'hello world' > %v/data && grep 'hello world' %v/data", mountPath, mountPath))
		}

		ginkgo.By("Verify mo are passed correctly to all ss")
		for i, tPod := range podsArray {
			sc := l.volumeResourceList[i].Pv.Spec.StorageClassName
			profileMO := fmt.Sprintf("aiml-%s", strings.TrimPrefix(sc, "gcsfusecsi-"))
			tPod.VerifyMountOptionsArePassedWithConfigFormat(f.Namespace.Name, map[string]string{
				profileMountOptionKey:                     profileMO,
				metadataStatCacheMaxSizeMiBMountOptionKey: "10",
				fileCacheSizeMiBMountOptionKey:            "30",
				cacheDirKey:                               fmt.Sprintf("/gcsfuse-cache/.volumes/%s", l.volumeResourceList[i].Pv.Name),
			})
		}

		ginkgo.By("Verifying recommendation was made with overrides")
		for _, tpod := range podsArray {
			stdout, err := tpod.FindDriverLogLineContaining(gcsFuseCsiRecommendationLog, tpod.GetPodName())
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "error while getting logs from pod")
			expectedSubstrings := []string{
				fmt.Sprintf(`"podName":"%s/%s"`, f.Namespace.Name, tpod.GetPodName()),
				fmt.Sprintf(`"metadataStatCacheBytes":%d`, 10*1024*1024),
				fmt.Sprintf(`"fileCacheBytes":%d`, 30*1024*1024),
				fmt.Sprintf(`"fileCacheMedium":%q`, ""),
			}
			for _, substr := range expectedSubstrings {
				gomega.Expect(stdout).To(
					gomega.ContainSubstring(substr),
					"Should find %q in recommendation log stdout with overrides", substr)
			}
			if profilesV2 {
				rec := parseV2RecommendationLog(stdout)
				effectiveMemory := rec.InputSignals.NodeAllocatableMemoryBytes
				if rec.InputSignals.ContainerLimitMemoryBytes > 0 && rec.InputSignals.ContainerLimitMemoryBytes < effectiveMemory {
					effectiveMemory = rec.InputSignals.ContainerLimitMemoryBytes
				}
				gomega.Expect(effectiveMemory).To(gomega.BeNumerically(">", 0), "effective memory should be positive")
				expectedMemoryBudget := int64(float64(effectiveMemory) * v2MemoryAllocatableFactorOverride)
				gomega.Expect(rec.InputSignals.FuseBudgetMemoryBytes).To(
					gomega.Equal(expectedMemoryBudget),
					"expected fuseBudgetMemoryBytes to use overridden fuseMemoryAllocatableFactor",
				)
			}
		}
		if !shouldTestAnywhereCache() {
			return
		}

		t.validateAC(l.volumeResourceList, ctx)
		klog.Infof("Successfully validated AnywhereCache creation for all profiles test")
	})

	ginkgo.It("should split metadata stat cache budget across profile volumes in a pod", func() {
		if !isProfilesV2(ctx, f.ClientSet) {
			ginkgo.Skip("Skipping multi-volume stat cache split test when Profiles V2 is not enabled")
		}

		ginkgo.DeferCleanup(cleanup)
		l = local{}
		l.config = driver.PrepareTest(ctx, f)
		l.config.Prefix = specs.ForceNewBucketPrefix

		type multiVolumeSpec struct {
			name            string
			sc              string // empty for a regular non-profile volume
			hasOverride     bool
			wantOverrideMiB int64
		}
		volSpecs := []multiVolumeSpec{
			{name: "auto-training", sc: trainingProfile},
			{name: "auto-checkpointing", sc: checkpointingProfile},
			{name: "override-zero", sc: trainingProfile, hasOverride: true, wantOverrideMiB: 0},
			{name: "override-finite", sc: trainingProfile, hasOverride: true, wantOverrideMiB: v2FiniteStatCacheOverrideMiB},
			{name: "override-infinite", sc: trainingProfile, hasOverride: true, wantOverrideMiB: -1},
			{name: "non-profile"},
		}

		ginkgo.By("Creating 5 profile volumes and 1 non-profile volume")
		for i, vs := range volSpecs {
			vr := storageframework.CreateVolumeResource(ctx, driver, l.config, pattern, e2evolume.SizeRange{})
			l.volumeResourceList = append(l.volumeResourceList, vr)
			if vs.sc != "" {
				var extraMO []string
				if vs.hasOverride {
					extraMO = []string{fmt.Sprintf("%s:%d", metadataStatCacheMaxSizeMiBMountOptionKey, vs.wantOverrideMiB)}
				}
				l.volumeResourceList[i] = redeployProfileVolume(ctx, f, vr, vs.sc, nil, extraMO)
			}
		}

		ginkgo.By("Deploying a single pod with a fixed sidecar memory limit mounting all 6 volumes")
		tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		tPod.SetAnnotations(map[string]string{
			"gke-gcsfuse/memory-request": v2MultiVolumeMemoryLimitAnnotation,
			"gke-gcsfuse/memory-limit":   v2MultiVolumeMemoryLimitAnnotation,
		})
		for i, vs := range volSpecs {
			tPod.SetupVolume(l.volumeResourceList[i], vs.name, fmt.Sprintf("/mnt/%s", vs.name), false)
		}
		tPod.Create(ctx)
		defer tPod.Cleanup(ctx)
		tPod.WaitForRunning(ctx)

		ginkgo.By("Verifying no bucket scan annotations were written on profile PVs")
		for i, vs := range volSpecs {
			if vs.sc != "" {
				verifyNoBucketScanAnnotations(getPV(l.volumeResourceList[i].Pv.Name, ctx))
			}
		}

		ginkgo.By("Verifying R/W works on all 6 mounts")
		for _, vs := range volSpecs {
			mp := fmt.Sprintf("/mnt/%s", vs.name)
			tPod.VerifyRWMount(f, mp)
			tPod.VerifyWriteAndReadFile(f, mp+"/data", "hello world")
		}

		const mib = int64(1024 * 1024)
		// Compute the expected split budget from the pinned 512Mi sidecar limit and the driver's
		// default 0.7 fuseMemoryAllocatableFactor. Only finite positive stat-cache overrides
		// (50 MiB) are subtracted; 0 and -1 overrides are not. The remaining budget is split evenly
		// across the 2 auto-sized profile volumes.
		memoryLimitBytes := int64(v2MultiVolumeMemoryLimitMiB) * mib
		totalMemoryBudget := int64(float64(memoryLimitBytes) * v2DefaultMemoryAllocatableFactor)
		finiteOverrideBytes := int64(v2FiniteStatCacheOverrideMiB) * mib
		autoVolumeCount := 2
		expectedSplitBytes := (totalMemoryBudget - finiteOverrideBytes) / int64(autoVolumeCount)
		expectedSplitMiB := (expectedSplitBytes + mib - 1) / mib

		ginkgo.By("Verifying per-volume V2 recommendation logs and infinite-override warnings")
		for i, vs := range volSpecs {
			pvName := l.volumeResourceList[i].Pv.Name
			line, err := tPod.FindDriverLogLineContaining(gcsFuseCsiRecommendationLog, tPod.GetPodName(), fmt.Sprintf(`"pvName":"%s"`, pvName))
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "error while reading driver logs for PV %s", pvName)

			if vs.sc == "" {
				gomega.Expect(line).To(gomega.BeEmpty(), "non-profile PV %s should not emit a recommendation log", pvName)
				continue
			}

			gomega.Expect(line).NotTo(gomega.BeEmpty(), "expected recommendation log for profile PV %s", pvName)
			rec := parseV2RecommendationLog(line)
			gomega.Expect(rec.Target.PodName).To(gomega.Equal(fmt.Sprintf("%s/%s", f.Namespace.Name, tPod.GetPodName())))
			gomega.Expect(rec.Decision.FileCacheBytes).To(gomega.Equal(int64(0)), "expected 0 file cache for PV %s on CPU node", pvName)
			gomega.Expect(rec.Decision.FileCacheMedium).To(gomega.BeEmpty(), "expected empty file cache medium for PV %s on CPU node", pvName)

			if !vs.hasOverride {
				gomega.Expect(rec.InputSignals.ContainerLimitMemoryBytes).To(gomega.Equal(memoryLimitBytes), "expected %dMiB sidecar limit for PV %s", v2MultiVolumeMemoryLimitMiB, pvName)
				gomega.Expect(rec.InputSignals.StatCacheVolumeCount).NotTo(gomega.BeNil(), "expected statCacheVolumeCount for auto-sized PV %s", pvName)
				gomega.Expect(*rec.InputSignals.StatCacheVolumeCount).To(gomega.Equal(autoVolumeCount), "expected statCacheVolumeCount=2 for PV %s", pvName)
				gomega.Expect(rec.InputSignals.FuseBudgetMemoryBytes).To(gomega.Equal(expectedSplitBytes), "expected split memory budget for PV %s", pvName)
				gomega.Expect(rec.Decision.MetadataStatCacheBytes).To(gomega.Equal(expectedSplitBytes), "expected split stat cache bytes for PV %s", pvName)

				// Warning substring comes from SplitCacheBudgets in pkg/profiles/recommender.go.
				warnLine, err := tPod.FindDriverLogLineContaining("has an infinite (-1) metadata stat cache override", pvName, tPod.GetPodName())
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "error while checking infinite-override sibling warning for PV %s", pvName)
				gomega.Expect(warnLine).NotTo(gomega.BeEmpty(), "expected infinite-override warning for auto-sized PV %s", pvName)
			} else {
				wantBytes := vs.wantOverrideMiB * mib
				if vs.wantOverrideMiB == -1 {
					wantBytes = -1
				}
				gomega.Expect(rec.Decision.MetadataStatCacheBytes).To(gomega.Equal(wantBytes), "expected overridden stat cache bytes for PV %s", pvName)
				gomega.Expect(rec.InputSignals.StatCacheVolumeCount).To(gomega.BeNil(), "expected nil statCacheVolumeCount for overridden PV %s", pvName)

				if vs.wantOverrideMiB == -1 {
					// Warning substring comes from recommendCacheConfigsV2 in pkg/profiles/recommender.go.
					warnLine, err := tPod.FindDriverLogLineContaining("Metadata stat cache size override is infinite (-1)", pvName, tPod.GetPodName())
					gomega.Expect(err).NotTo(gomega.HaveOccurred(), "error while checking infinite-override warning for PV %s", pvName)
					gomega.Expect(warnLine).NotTo(gomega.BeEmpty(), "expected infinite-override warning for PV %s", pvName)
				}
			}
		}

		ginkgo.By("Verifying sidecar mount options include split and overridden stat cache values")
		sidecarLogs, err := tPod.GetSidecarLogs()
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "error while reading sidecar logs for pod %s", tPod.GetPodName())
		for _, expectedOpt := range []string{
			fmt.Sprintf("%s:%s", profileMountOptionKey, "aiml-training"),
			fmt.Sprintf("%s:%s", profileMountOptionKey, "aiml-checkpointing"),
			fmt.Sprintf("%s:%d", metadataStatCacheMaxSizeMiBMountOptionKey, expectedSplitMiB),
			fmt.Sprintf("%s:%s", metadataStatCacheMaxSizeMiBMountOptionKey, "0"),
			fmt.Sprintf("%s:%d", metadataStatCacheMaxSizeMiBMountOptionKey, v2FiniteStatCacheOverrideMiB),
			fmt.Sprintf("%s:%s", metadataStatCacheMaxSizeMiBMountOptionKey, "-1"),
		} {
			gomega.Expect(sidecarLogs).To(
				gomega.ContainSubstring(expectedOpt),
				"expected mount option %q in sidecar logs", expectedOpt,
			)
		}
	})

	ginkgo.It("should remove legacy scheduling gate and warn on deprecated scan params", func() {
		if !isProfilesV2(ctx, f.ClientSet) {
			ginkgo.Skip("Skipping legacy scheduling gate and deprecated scan params test when Profiles V2 is not enabled")
		}

		ginkgo.DeferCleanup(cleanup)
		l = local{}
		l.config = driver.PrepareTest(ctx, f)
		l.config.Prefix = specs.ForceNewBucketPrefix

		ginkgo.By("Creating a V2 profile PV with deprecated bucket scan parameters")
		vr := storageframework.CreateVolumeResource(ctx, driver, l.config, pattern, e2evolume.SizeRange{})
		l.volumeResourceList = append(l.volumeResourceList, vr)
		l.volumeResourceList[0] = redeployProfileVolume(ctx, f, vr, trainingProfile, map[string]string{
			bucketScanTimeoutKey:      "5m",
			bucketScanResyncPeriodKey: "24h",
		}, nil)
		pvName := l.volumeResourceList[0].Pv.Name

		ginkgo.By("Creating a pod carrying the legacy V1 scheduling gate")
		tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		tPod.SetupVolume(l.volumeResourceList[0], volumeName, mountPath, false)
		tPod.SetSchedulingGates([]v1.PodSchedulingGate{{Name: webhook.BucketScanPendingSchedulingGate}})
		tPod.Create(ctx)
		defer tPod.Cleanup(ctx)

		ginkgo.By("Waiting for the V2 controller to remove the scheduling gate and the pod to run")
		tPod.WaitForRunning(ctx)

		pod, err := tPod.RefreshPod(ctx)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to get pod %s", tPod.GetPodName())
		gomega.Expect(pod.Spec.SchedulingGates).To(gomega.BeEmpty(), "expected legacy scheduling gate to be removed from pod %s", tPod.GetPodName())

		ginkgo.By("Verifying one ScanOperationWarning event is emitted on the PV")
		gomega.Eventually(ctx, func(g gomega.Gomega) {
			events, err := f.ClientSet.CoreV1().Events(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
				FieldSelector: fmt.Sprintf("involvedObject.kind=PersistentVolume,involvedObject.name=%s,reason=%s", pvName, scanOperationWarningReason),
			})
			g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to list events for PV %s", pvName)
			g.Expect(events.Items).To(gomega.HaveLen(1), "expected one %s event for PV %s", scanOperationWarningReason, pvName)
			ev := events.Items[0]
			g.Expect(ev.Type).To(gomega.Equal(v1.EventTypeWarning))
			g.Expect(ev.Count).To(gomega.Equal(int32(1)), "expected deprecated scan params warning event count to be 1")
			g.Expect(ev.Message).To(gomega.And(
				gomega.ContainSubstring(bucketScanResyncPeriodKey),
				gomega.ContainSubstring(bucketScanTimeoutKey),
				gomega.ContainSubstring("deprecated"),
			))
		}).WithTimeout(retryTimeout).WithPolling(retryPolling).Should(gomega.Succeed())

		ginkgo.By("Verifying no bucket scan annotations were written and R/W works")
		verifyNoBucketScanAnnotations(getPV(pvName, ctx))
		tPod.VerifyRWMount(f, mountPath)
		tPod.VerifyWriteAndReadFile(f, mountPath+"/data", "hello world")

		stdout, err := tPod.FindDriverLogLineContaining(gcsFuseCsiRecommendationLog, tPod.GetPodName(), fmt.Sprintf(`"pvName":"%s"`, pvName))
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "error while reading recommendation log for PV %s", pvName)
		gomega.Expect(stdout).NotTo(gomega.BeEmpty(), "expected V2 recommendation log for PV %s", pvName)
		parseV2RecommendationLog(stdout)
	})
}

// isProfilesV2 checks whether the cluster's gcsfusecsi-training StorageClass
// omits bucketScanTimeout, which V1 StorageClasses set and V2 removes.
func isProfilesV2(ctx context.Context, cs kubernetes.Interface) bool {
	ginkgo.GinkgoHelper()
	sc, err := cs.StorageV1().StorageClasses().Get(ctx, trainingProfile, metav1.GetOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to get StorageClass %s", trainingProfile)
	_, hasBucketScanTimeout := sc.Parameters[bucketScanTimeoutKey]
	return !hasBucketScanTimeout
}

// verifyNoBucketScanAnnotations asserts that none of the V1 bucket scan
// annotations are present on the PV.
func verifyNoBucketScanAnnotations(pv *v1.PersistentVolume) {
	ginkgo.GinkgoHelper()
	gomega.Expect(putil.PvAnnotationIntersection(pv, bucketScanAnnotations)).To(
		gomega.BeEmpty(),
		"PV %s should not have bucket scan annotations in Profiles V2", pv.Name,
	)
}

// parseV2RecommendationLog unmarshals a Profiles V2 GCSFuseCSIRecommendation
// JSON log line and verifies that the removed V1 bucket scan fields are absent.
func parseV2RecommendationLog(logLine string) profiles.GCSFuseCSIRecommendationLog {
	ginkgo.GinkgoHelper()
	var rec profiles.GCSFuseCSIRecommendationLog
	gomega.Expect(json.Unmarshal([]byte(logLine), &rec)).To(gomega.Succeed(), "failed to parse recommendation log %q", logLine)
	gomega.Expect(rec.InputSignals.BucketTotalObjects).To(gomega.BeNil(), "bucketTotalObjects should be nil in Profiles V2")
	gomega.Expect(rec.InputSignals.BucketTotalDataSizeBytes).To(gomega.BeNil(), "bucketTotalDataSizeBytes should be nil in Profiles V2")
	gomega.Expect(rec.InputSignals.BucketHNSEnabled).To(gomega.BeNil(), "bucketHNSEnabled should be nil in Profiles V2")
	gomega.Expect(rec.InputSignals.RequiredFileCacheBytes).To(gomega.BeNil(), "requiredFileCacheBytes should be nil in Profiles V2")
	gomega.Expect(rec.InputSignals.RequiredMetadataStatCacheBytes).To(gomega.BeNil(), "requiredMetadataStatCacheBytes should be nil in Profiles V2")
	for _, removedField := range []string{
		`"bucketTotalObjects"`,
		`"bucketTotalDataSizeBytes"`,
		`"bucketHNSEnabled"`,
		`"requiredFileCacheBytes"`,
		`"requiredMetadataStatCacheBytes"`,
	} {
		gomega.Expect(logLine).NotTo(
			gomega.ContainSubstring(removedField),
			"V2 recommendation log should not contain removed V1 scan field %s", removedField,
		)
	}
	return rec
}

// shouldTestAnywhereCache reports whether the profiles tests should create and
// validate a real AnywhereCache. The test handler decides this, see
// TestWithAnywhereCacheEnvVar.
func shouldTestAnywhereCache() bool {
	return os.Getenv(utils.TestWithAnywhereCacheEnvVar) == "true"
}

func killController(ctx context.Context, config *storageframework.PerTestConfig) {
	cs := config.Framework.ClientSet
	pods, err := cs.CoreV1().Pods(controllerNS).List(ctx, metav1.ListOptions{
		LabelSelector: controllerLabelSelector,
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(pods.Items).NotTo(gomega.BeEmpty())

	var controllerPod v1.Pod
	found := false

	for _, pod := range pods.Items {
		// The Deployment name is gcs-fuse-csi-controller,
		// so the pod name will always start with this.
		if strings.HasPrefix(pod.Name, "gcs-fuse-csi-controller") {
			controllerPod = pod
			found = true
			break
		}
	}

	gomega.Expect(found).NotTo(gomega.BeFalse())

	ginkgo.By("Deleting the controller pod")
	err = cs.CoreV1().Pods(controllerNS).Delete(
		ctx,
		controllerPod.Name,
		metav1.DeleteOptions{},
	)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	ginkgo.By("Waiting for a new controller pod to become Ready")
	gomega.Eventually(func() bool {
		pods, err := cs.CoreV1().Pods(controllerNS).List(ctx, metav1.ListOptions{
			LabelSelector: controllerLabelSelector,
		})
		if err != nil || len(pods.Items) == 0 {
			return false
		}

		for _, pod := range pods.Items {
			if pod.Name == controllerPod.Name {
				continue // old pod
			}
			if pod.Status.Phase != v1.PodRunning {
				continue
			}
			for _, cond := range pod.Status.Conditions {
				if cond.Type == v1.PodReady && cond.Status == v1.ConditionTrue {
					return true
				}
			}
		}
		return false
	}, 5*time.Minute, 5*time.Second).Should(gomega.BeTrue())
}

// e2e/storage/framework does not support injecting custom annotations or modifying
// StorageClass on pre-provisioned PVs directly during creation. To work around this,
// we let the framework create the resources, then delete them, modify the specs,
// and recreate them with the desired profile-specific settings.
func modifyAndRedeployPVCPVs(ctx context.Context, f *framework.Framework, testScenario string, config *storageframework.PerTestConfig, vr *storageframework.VolumeResource, profile string, profilesV2 bool) *storageframework.VolumeResource {
	ginkgo.GinkgoHelper()
	klog.Infof("Modifying PV and PVC for profile: %s, vr : %s", profile, vr.Pv.Spec.CSI.VolumeHandle)
	deletePVCPV(ctx, config.Framework.ClientSet, config.Framework.Namespace.Name, vr)

	// Modify PV & PVC.
	klog.Infof("pv annotations before %s", vr.Pv.Annotations)
	vr.Pv = modifyPVForProfiles(testScenario, vr.Pv, profile, profilesV2)
	klog.Infof("pv annotations after %s", vr.Pv.Annotations)
	vr.Pvc = modifyPVCForProfiles(vr.Pvc, profile)

	return createAndBindPVCPV(ctx, f, vr)
}

// redeployProfileVolume recreates a pre-provisioned PV/PVC pair with the given
// profile StorageClass, extra CSI volumeAttributes, and extra mountOptions.
func redeployProfileVolume(ctx context.Context, f *framework.Framework, vr *storageframework.VolumeResource, sc string, extraVA map[string]string, extraMO []string) *storageframework.VolumeResource {
	ginkgo.GinkgoHelper()
	deletePVCPV(ctx, f.ClientSet, f.Namespace.Name, vr)

	if vr.Pv.Spec.CSI.VolumeAttributes == nil {
		vr.Pv.Spec.CSI.VolumeAttributes = map[string]string{}
	}
	for k, v := range extraVA {
		vr.Pv.Spec.CSI.VolumeAttributes[k] = v
	}
	vr.Pv.Spec.MountOptions = append(vr.Pv.Spec.MountOptions, extraMO...)
	vr.Pv.Spec.StorageClassName = sc
	vr.Pv.Name += "-modified"
	vr.Pv = sanitizeForRecreation(vr.Pv)
	vr.Pvc = modifyPVCForProfiles(vr.Pvc, sc)

	return createAndBindPVCPV(ctx, f, vr)
}

func deletePVCPV(ctx context.Context, cs kubernetes.Interface, namespace string, vr *storageframework.VolumeResource) {
	ginkgo.GinkgoHelper()
	gomega.Expect(cs.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, vr.Pvc.Name, metav1.DeleteOptions{})).To(gomega.Succeed())
	gomega.Expect(cs.CoreV1().PersistentVolumes().Delete(ctx, vr.Pv.Name, metav1.DeleteOptions{})).To(gomega.Succeed())
	gomega.Expect(waitForPVCDeleted(cs, namespace, vr.Pvc.Name, ctx)).To(gomega.Succeed())
	gomega.Expect(waitForPVDeleted(cs, vr.Pv.Name, ctx)).To(gomega.Succeed())
}

// createAndBindPVCPV bidirectionally pre-binds and recreates a PV/PVC pair so
// parallel specs sharing the same StorageClass cannot bind to each other's PV.
func createAndBindPVCPV(ctx context.Context, f *framework.Framework, vr *storageframework.VolumeResource) *storageframework.VolumeResource {
	ginkgo.GinkgoHelper()
	cs := f.ClientSet
	vr.Pv.Spec.ClaimRef = &v1.ObjectReference{
		Kind:       "PersistentVolumeClaim",
		APIVersion: "v1",
		Namespace:  f.Namespace.Name,
		Name:       vr.Pvc.Name,
	}
	vr.Pvc.Spec.VolumeName = vr.Pv.Name

	newPv, err := cs.CoreV1().PersistentVolumes().Create(ctx, vr.Pv, metav1.CreateOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to recreate PV")
	newPvc, err := cs.CoreV1().PersistentVolumeClaims(f.Namespace.Name).Create(ctx, vr.Pvc, metav1.CreateOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to recreate PVC")
	vr.Pv = newPv
	vr.Pvc = newPvc
	if vr.VolSource != nil && vr.VolSource.PersistentVolumeClaim != nil {
		vr.VolSource.PersistentVolumeClaim.ClaimName = newPvc.Name
	}

	err = e2epv.WaitOnPVandPVC(ctx, cs, f.Timeouts, f.Namespace.Name, vr.Pv, vr.Pvc)
	framework.ExpectNoError(err, "PVC, PV failed to bind")
	return vr
}

// Helper to remove metadata that prevents recreation
func sanitizeForRecreation(pv *v1.PersistentVolume) *v1.PersistentVolume {
	pv.ResourceVersion = ""
	pv.UID = ""
	pv.SelfLink = ""
	pv.CreationTimestamp = metav1.Time{}
	// Clear status, as we want a fresh start
	pv.Status = v1.PersistentVolumeStatus{}
	// If the old PV was bound, we need to clear the ClaimRef so it can be bound again
	if pv.Spec.ClaimRef != nil {
		pv.Spec.ClaimRef.UID = ""
		pv.Spec.ClaimRef.ResourceVersion = ""
	}
	return pv
}

// Helper to remove metadata for PVC
func sanitizeForRecreationPVC(pvc *v1.PersistentVolumeClaim) *v1.PersistentVolumeClaim {
	pvc.ResourceVersion = ""
	pvc.UID = ""
	pvc.SelfLink = ""
	pvc.CreationTimestamp = metav1.Time{}
	pvc.Status = v1.PersistentVolumeClaimStatus{}
	return pvc
}

func waitForPVCDeleted(clientset kubernetes.Interface, namespace, pvcName string, ctx context.Context) error {
	for {
		_, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, pvcName, metav1.GetOptions{})
		if err != nil {
			// Not found means deleted; Done!
			if errors.IsNotFound(err) {
				break
			}
			// Some other error
			return err
		}
		time.Sleep(2 * time.Second)
	}
	return nil
}

func waitForPVDeleted(clientset kubernetes.Interface, pvName string, ctx context.Context) error {
	for {
		_, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
		if err != nil {
			if errors.IsNotFound(err) {
				break
			}
			return err
		}
		time.Sleep(2 * time.Second)
	}
	return nil
}

func modifyPVCForProfiles(pvc *v1.PersistentVolumeClaim, sc string) *v1.PersistentVolumeClaim {
	pvc.Spec.StorageClassName = &sc
	pvc.Name = pvc.Name + "-modified"
	return sanitizeForRecreationPVC(pvc)
}
func modifyPVForProfiles(testScenario string, pv *v1.PersistentVolume, sc string, profilesV2 bool) *v1.PersistentVolume {
	va := pv.Spec.CSI.VolumeAttributes
	annotations := pv.Annotations
	if annotations == nil {
		annotations = map[string]string{}
	}
	mo := pv.Spec.MountOptions
	if mo == nil {
		mo = []string{}
	}

	switch testScenario {
	case specs.ProfilesOverrideAllOverridablePrefix:
		if profilesV2 {
			va[fuseMemoryAllocatableFactorKey] = v2MemoryAllocatableFactorOverrideStr
		} else {
			// Modify Annotations.
			annotations[putil.AnnotationNumObjects] = "40"
			annotations[putil.AnnotationTotalSize] = "50"
			annotations[putil.AnnotationStatus] = putil.ScanOverride
		}

		// Modify Mount Options.
		mo = append(mo, fmt.Sprintf("%s:%s", metadataStatCacheMaxSizeMiBMountOptionKey, "10"))
		mo = append(mo, fmt.Sprintf("%s:%s", fileCacheSizeMiBMountOptionKey, "30"))

		if sc == "gcsfusecsi-serving" {
			// TODO(yaozile): Create the ANyC in the same zone as the compute (or skip the test
			// if the zone is not supported for AnyC), rather than hardcoding to <cluster-region>-c.
			// We are hardcoding the zones for ac to be <cluster-region>-c because some available zones are AI-specific
			// zones which have limited quota, we should not make caches in those zones.
			va[anywhereCacheTTLKey] = "2h"
			va[anywhereCacheAdmissionPolicyKey] = "admit-on-second-miss"
			// The serving StorageClass enables AC in all zones by default, so explicitly
			// opt out when this run should not create a cache.
			va[anywhereCacheZonesKey] = "none"
			if shouldTestAnywhereCache() {
				clusterLocation := os.Getenv(utils.ClusterLocationEnvVar)
				if clusterLocation == "" {
					clusterLocation = "us-central1"
				}
				// If clusterLocation is a zone (e.g. "us-central1-a"), extract the region prefix ("us-central1").
				parts := strings.Split(clusterLocation, "-")
				if len(parts) > 2 && len(parts[len(parts)-1]) == 1 {
					clusterLocation = strings.Join(parts[:len(parts)-1], "-")
				}
				va[anywhereCacheZonesKey] = clusterLocation + "-c"
			}

		}
	case specs.ProfilesControllerCrashTestPrefix:
		va[bucketScanResyncPeriodKey] = "5m"
	default:
		framework.Failf("Unknown test scenario: %s", testScenario)
	}
	pv.Spec.CSI.VolumeAttributes = va
	pv.Annotations = annotations
	pv.Spec.MountOptions = mo
	pv.Spec.StorageClassName = sc

	pv.Name = pv.Name + "-modified"
	return sanitizeForRecreation(pv)
}

func (t *gcsFuseCSIProfilesTestSuite) validateAC(vrList []*storageframework.VolumeResource, ctx context.Context) {
	for _, vr := range vrList {
		klog.Infof("handling vr %+v", vr)
		// AC is only enabled for serving profile.
		if vr.Pv.Spec.StorageClassName != "gcsfusecsi-serving" {
			continue
		}
		count := 0
		gomega.Eventually(ctx, func(g gomega.Gomega) {
			framework.Logf("Attempt %d: Validating AnywhereCache for bucket %q", count, vr.Pv.Spec.CSI.VolumeHandle)
			count++
			req := &controlpb.ListAnywhereCachesRequest{
				Parent: fmt.Sprintf("projects/_/buckets/%s", vr.Pv.Spec.CSI.VolumeHandle),
			}
			acIterator := t.storageControlClient.ListAnywhereCaches(ctx, req)
			countNumberOfACs := 0
			for {
				ac, err := acIterator.Next()

				if err == iterator.Done {
					g.Expect(countNumberOfACs).NotTo(gomega.BeZero(), "Expected exactly 1 AnywhereCache")
					return
				}
				g.Expect(err).To(gomega.Succeed(), "ListAnywhereCache API failed")
				g.Expect(ac).NotTo(gomega.BeNil(), "AnywhereCache is nil")

				countNumberOfACs++
				// Fail if we find more than one.
				g.Expect(countNumberOfACs).To(gomega.BeNumerically("<=", 1), "More than 1 AnywhereCache found")
				framework.Logf("ListAnywhereCache API Succeeded: %v. Validating TTL...", ac)

				// TTL Validation.
				expectedTTLAsTimeDuration, err := time.ParseDuration(vr.Pv.Spec.CSI.VolumeAttributes[anywhereCacheTTLKey])
				g.Expect(err).To(gomega.Succeed(), "Failed to parse expected TTL duration")
				g.Expect(ac.Ttl.AsDuration()).To(gomega.Equal(expectedTTLAsTimeDuration), "AC TTL mismatch")

				// Admission Policy Validation.
				// GCS Anywhere Cache is deprecating "admit-on-second-miss" and remapping it
				// server-side to "admit-on-first-miss". Accept either value when
				// "admit-on-second-miss" is requested.
				expectedAPolicy := vr.Pv.Spec.CSI.VolumeAttributes[anywhereCacheAdmissionPolicyKey]
				allowedPolicies := []string{expectedAPolicy}
				if expectedAPolicy == "admit-on-second-miss" {
					allowedPolicies = append(allowedPolicies, "admit-on-first-miss")
				}
				g.Expect(ac.AdmissionPolicy).To(gomega.BeElementOf(allowedPolicies), "AC AdmissionPolicy mismatch")

				// State Validation.
				// During GCS capacity shortages, AnywhereCache provisioning can stay in
				// "creating" for up to 48 hours. Accept "creating" as well as "running"
				// since this test only validates that the driver created the cache with
				// the overridden config.
				framework.Logf("Policy check succeeded. State is %s...", ac.State)
				g.Expect(strings.ToLower(ac.State)).To(gomega.BeElementOf(acCreating, acReady), "AnywhereCache in unexpected state %q", ac.State)
				framework.Logf("Success: AnywhereCache %q is in valid state %q", ac.Name, ac.State)
			}
		}).WithTimeout(retryTimeout).
			WithPolling(anywhereCacheBackoffDuration).
			Should(gomega.Succeed())
	}
}

// disableAC disables AnywhereCaches created during test. This is needed because
// buckets with AC cannot be deleted. Caches still in "creating" cannot be
// disabled yet; they are skipped so teardown does not fail and left for
// project cleanup (e.g., Boskos janitor) once they leave "creating".
func (t *gcsFuseCSIProfilesTestSuite) disableAC(vrList []*storageframework.VolumeResource, ctx context.Context) {
	bucketsNeedingACDeletion := []string{}
	disableErrors := []error{}

	for _, vr := range vrList {
		if vr.Pv.Spec.StorageClassName != "gcsfusecsi-serving" {
			continue
		}

		req := &controlpb.ListAnywhereCachesRequest{
			Parent: fmt.Sprintf("projects/_/buckets/%s", vr.Pv.Spec.CSI.VolumeHandle),
		}
		acIterator := t.storageControlClient.ListAnywhereCaches(ctx, req)
		waitForDeletion := false
		for {
			cache, err := acIterator.Next()
			if err == iterator.Done {
				break
			}
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "error encountered while listing AnywhereCaches: %v", err)

			switch strings.ToLower(cache.State) {
			case acCreating:
				framework.Logf("Skipping disable for AnywhereCache %s in state %q", cache.Name, cache.State)
			case acDisabled:
				framework.Logf("AnywhereCache %s is already in state %q; waiting for deletion", cache.Name, cache.State)
				waitForDeletion = true
			default:
				disableReq := &controlpb.DisableAnywhereCacheRequest{
					Name: cache.Name,
				}
				framework.Logf("Disabling AnywhereCache: %s", cache.Name)
				if _, err = t.storageControlClient.DisableAnywhereCache(ctx, disableReq); err != nil {
					disableErrors = append(disableErrors, err)
					continue
				}
				waitForDeletion = true
			}
		}
		if waitForDeletion {
			bucketsNeedingACDeletion = append(bucketsNeedingACDeletion, vr.Pv.Spec.CSI.VolumeHandle)
		}
	}
	gomega.Expect(disableErrors).To(gomega.BeEmpty(), "error(s) encountered while disabling AnywhereCaches: %v", disableErrors)
	if len(bucketsNeedingACDeletion) == 0 {
		return
	}
	framework.Logf("Disabled AnywhereCaches now waiting for caches to be deleted")
	var deletionErrors []error
	for _, bucket := range bucketsNeedingACDeletion {
		if err := t.waitForAnywhereCacheDeletion(bucket, ctx); err != nil {
			deletionErrors = append(deletionErrors, fmt.Errorf("AnywhereCache for bucket %q was not deleted: %w", bucket, err))
		}
	}
	gomega.Expect(utilerrors.NewAggregate(deletionErrors)).To(gomega.Succeed(), "error(s) encountered while waiting for AnywhereCache deletion")
}

func (t *gcsFuseCSIProfilesTestSuite) waitForAnywhereCacheDeletion(bucket string, ctx context.Context) error {
	backoff := wait.Backoff{
		Duration: anywhereCacheBackoffDuration,
		Factor:   acBackoffFactor,
		Jitter:   acBackoffJitter,
		Steps:    acBackoffSteps,
		Cap:      acBackoffCap,
	}
	acDeleteAttempt := 0
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		acDeleteAttempt++
		framework.Logf("Attempt %d: Checking AnywhereCache deletion for bucket %q", acDeleteAttempt, bucket)
		req := &controlpb.ListAnywhereCachesRequest{
			Parent: fmt.Sprintf("projects/_/buckets/%s", bucket),
		}
		acIterator := t.storageControlClient.ListAnywhereCaches(ctx, req)
		_, err := acIterator.Next()

		if err == iterator.Done {
			// Condition met: Cache is gone.
			return true, nil
		}
		// Some other error or cache still exists, retrying.
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("error while waiting for AnywhereCache deletion: %w", err)
	}
	return nil
}
