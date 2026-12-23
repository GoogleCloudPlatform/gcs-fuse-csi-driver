/*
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
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"local/test/e2e/specs"
	"local/test/e2e/utils"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2eskipper "k8s.io/kubernetes/test/e2e/framework/skipper"
	e2evolume "k8s.io/kubernetes/test/e2e/framework/volume"
	storageframework "k8s.io/kubernetes/test/e2e/storage/framework"
	admissionapi "k8s.io/pod-security-admission/api"
)

type ParamName string

const (
	MaxReadAheadKb                ParamName = "max-read-ahead-kb"
	MaxBackgroundRequests         ParamName = "fuse-max-background-requests"
	CongestionWindowThreshold     ParamName = "fuse-congestion-window-threshold"
	CustomCSIReadAhead3MiB                  = "3072"
	CustomGCSFuseMaxReadAhead6MiB           = "6144"
	CustomGCSFuseMaxReadAhead8MiB           = "8192"
	CustomMaxBackground                     = "999"
	CustomCongestionThreshold               = "666"
	tmpMountPath                            = "/gcsfuse-tmp"

	testFileSizeMiB       = 16
	testFileSize32MiB     = 32
	requestSize32MiBInKiB = 32 * util.KiB
	chunkSize1MiBBytes    = 1 * util.MiB
)

type gcsFuseCSIKernelParamsTestSuite struct {
	tsInfo storageframework.TestSuiteInfo
}

// InitGcsFuseKernelParamsTestSuite returns gcsFuseCSIKernelParamsTestSuite that implements TestSuite interface.
func InitGcsFuseKernelParamsTestSuite() storageframework.TestSuite {
	return &gcsFuseCSIKernelParamsTestSuite{
		tsInfo: storageframework.TestSuiteInfo{
			Name: "kernelParams",
			TestPatterns: []storageframework.TestPattern{
				storageframework.DefaultFsCSIEphemeralVolume,
			},
		},
	}
}

func (t *gcsFuseCSIKernelParamsTestSuite) GetTestSuiteInfo() storageframework.TestSuiteInfo {
	return t.tsInfo
}

func (t *gcsFuseCSIKernelParamsTestSuite) SkipUnsupportedTests(_ storageframework.TestDriver, _ storageframework.TestPattern) {
}

func setupAndDeployTestPod(ctx context.Context, f *framework.Framework, volumeResource *storageframework.VolumeResource, needsFuseConnections bool, mountOptions ...string) *specs.TestPod {
	tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
	tPod.SetupVolume(volumeResource, volumeName, mountPath, false, mountOptions...)
	tPod.SetupTmpVolumeMount(tmpMountPath)
	if needsFuseConnections {
		// Setup HostPath for FUSE connections
		fuseControlVol := &storageframework.VolumeResource{
			VolSource: &corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/sys/fs/fuse/connections"}},
		}
		tPod.SetupVolume(fuseControlVol, "fuse-control", "/sys/fs/fuse/connections", false)
	}

	ginkgo.By("Deploying the pod")
	tPod.Create(ctx)

	ginkgo.By("Checking that the pod is running")
	tPod.WaitForRunning(ctx)

	ginkgo.By("Checking that the pod command exits with no error")
	tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mountpoint %q", mountPath))

	return tPod
}

func kernelParamsConfigFilePath(volumeName string) string {
	return fmt.Sprintf("%s/.volumes/%s/kernel-params.json", tmpMountPath, volumeName)
}

// kernelParamValueFromConfigFile reads the kernel parameters configuration file,
// which is expected to be in JSON format,It uses a regular expression to find the
// parameter by name and return its value. If the parameter is not found, it returns an empty string.
// parameter. The JSON file is expected to have a structure similar to the following:
//
//	{
//	  "request_id": "10c8148f-b26f-4ba4-9d09-e854311eb5d6",
//	  "timestamp": "2026-02-04T02:26:45.622211445Z",
//	  "parameters": [
//	    {
//	      "name": "max-read-ahead-kb",
//	      "value": "16384"
//	    },
//	    {
//	      "name": "fuse-congestion-window-threshold",
//	      "value": "12"
//	    },
//	    {
//	      "name": "fuse-max-background-requests",
//	      "value": "16"
//	    }
//	  ]
//	}
const kernelParamExtractRegex = `"name"\s*:\s*"%s".*?"value"\s*:\s*"(.*?)"`

func skipIfKernelParamsNotSupported() {
	gcsfuseVersion, branch := specs.GCSFuseVersionAndBranch()

	// Running since we are on master branch.
	if branch == utils.MasterBranchName {
		return
	}
	// Kernel parameters were introduced in v3.7.0-gke.0.
	if !gcsfuseVersion.AtLeast(version.MustParseSemantic(utils.MinGCSFuseKernelParamsVersion)) {
		e2eskipper.Skipf("skip kernel params test for unsupported gcsfuse version %s", gcsfuseVersion.String())
	}
}

func skipIfFuseMaxRequestSizeNotSupported() {
	gcsfuseVersion, branch := specs.GCSFuseVersionAndBranch()

	// fuse-max-request-size-kb was introduced in v3.11.2-gke.0.
	if branch != utils.MasterBranchName && !gcsfuseVersion.AtLeast(version.MustParseSemantic(utils.MinGCSFuseFuseMaxRequestSizeVersion)) {
		e2eskipper.Skipf("skip fuse max request size test for unsupported gcsfuse version %s", gcsfuseVersion.String())
	}

	// GKE version 1.34+ is required for /proc/sys/fs/fuse/max_pages_limit kernel support.
	if !specs.GKEClusterVersionAtLeast("1.34.0-gke.0") {
		e2eskipper.Skipf("skip fuse max request size test for unsupported GKE cluster version %s (requires GKE >= 1.34)", specs.GetGKEClusterVersion())
	}
}

func kernelParamValueFromConfigFile(f *framework.Framework, tPod *specs.TestPod, volumeName string, paramName ParamName) string {
	configFileData := tPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, fmt.Sprintf("cat %s", kernelParamsConfigFilePath(volumeName)))
	pattern := fmt.Sprintf(kernelParamExtractRegex, regexp.QuoteMeta(string(paramName)))
	re := regexp.MustCompile(pattern)
	matches := re.FindStringSubmatch(configFileData)

	if len(matches) > 1 {
		return matches[1]
	}
	return ""
}

func updateKernelParamValueInConfigFileAtomically(f *framework.Framework, tPod *specs.TestPod, paramName ParamName, volumeName, newValue string) {
	configFilePath := kernelParamsConfigFilePath(volumeName)
	originalContent := tPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, fmt.Sprintf("cat %s", configFilePath))

	// Using a regular expression to replace the value of the specified parameter.
	// This approach is chosen to be resilient to formatting changes in the JSON file.
	re := regexp.MustCompile(fmt.Sprintf(`("name"\s*:\s*"%s".*?"value"\s*:\s*")[^"]*(")`, regexp.QuoteMeta(string(paramName))))
	newContent := re.ReplaceAllString(originalContent, fmt.Sprintf("${1}%s${2}", newValue))

	tmpConfigFile := fmt.Sprintf("%s-tmp", configFilePath)
	// Write the updated content to a temporary file in the pod.
	// Using a heredoc to avoid issues with special characters in the content.
	tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("cat <<'EOF' > %s\n%s\nEOF", tmpConfigFile, newContent))

	// Atomically move the temporary file to the original file path.
	tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mv %s %s", tmpConfigFile, configFilePath))
}

func KernelParamValueFromMount(f *framework.Framework, tPod *specs.TestPod, paramName ParamName) string {
	bdi := tPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, fmt.Sprintf(`mountpoint -d "%s"`, mountPath))
	parts := strings.Split(strings.TrimSpace(bdi), ":")
	major := parts[0]
	minor := parts[1]
	pathForParam := map[ParamName]string{
		MaxReadAheadKb:            fmt.Sprintf("/sys/class/bdi/%s:%s/read_ahead_kb", major, minor),
		MaxBackgroundRequests:     fmt.Sprintf("/sys/fs/fuse/connections/%s/max_background", minor),
		CongestionWindowThreshold: fmt.Sprintf("/sys/fs/fuse/connections/%s/congestion_threshold", minor),
	}
	sysfsPath, ok := pathForParam[paramName]
	if !ok {
		return ""
	}
	return strings.TrimSpace(tPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, fmt.Sprintf(`cat "%s"`, sysfsPath)))
}

// countFuseOps returns the number of FUSE ops named opName ("WriteFile" or "ReadFile") of exactly
// opSizeMiB that the sidecar trace logs contain for the mount of bucketName.
func countFuseOps(sidecarLogs, opName string, opSizeMiB int, bucketName string) int {
	re := regexp.MustCompile(fmt.Sprintf(`<- %s \([^)]*?, %d bytes\).*?"mount-id":"%s-`, opName, opSizeMiB*chunkSize1MiBBytes, regexp.QuoteMeta(bucketName)))
	return len(re.FindAllString(sidecarLogs, -1))
}

// fuseIOExpectation describes a file that is written and then read back in a single direct-I/O
// block, and the size of the FUSE ops that the write and the read are expected to be split into.
// The whole file must be transferred in ops of exactly that size, i.e. in
// fileSizeMiB/writeOpSizeMiB WriteFile ops and fileSizeMiB/readOpSizeMiB ReadFile ops.
type fuseIOExpectation struct {
	fileSizeMiB    int
	writeOpSizeMiB int
	readOpSizeMiB  int
}

// verifyFuseIO writes a file under targetMountPath and reads it back, and verifies in the sidecar
// logs that the write and the read were split into FUSE ops of the expected size.
func verifyFuseIO(f *framework.Framework, tPod *specs.TestPod, targetMountPath, bucketName string, want fuseIOExpectation) {
	ginkgo.GinkgoHelper()

	// We use direct-io to bypass the page cache, allowing us to verify file I/O correctly.
	steps := []struct {
		cmd       string
		opName    string
		opSizeMiB int
	}{
		{fmt.Sprintf("dd if=/dev/zero of=%s/testfile bs=%dM count=1 oflag=direct", targetMountPath, want.fileSizeMiB), "WriteFile", want.writeOpSizeMiB},
		{fmt.Sprintf("dd if=%s/testfile of=/dev/null bs=%dM count=1 iflag=direct", targetMountPath, want.fileSizeMiB), "ReadFile", want.readOpSizeMiB},
	}
	for _, s := range steps {
		wantOps := want.fileSizeMiB / s.opSizeMiB
		ginkgo.By(fmt.Sprintf("Running %q and verifying %d %s ops of %dMiB in sidecar logs", s.cmd, wantOps, s.opName, s.opSizeMiB))

		// Run dd and verify its sidecar logs in the same retry loop. dd can fail with a transient
		// 403 while the IAM grant on the fresh bucket propagates. A failed dd, a short read or
		// write (BusyBox dd can still exit 0), or a late-flushing log line from a prior failed
		// attempt is retried with a fresh opsBefore baseline.
		gomega.Eventually(func(g gomega.Gomega) {
			logs, err := tPod.GetSidecarLogs()
			g.Expect(err).NotTo(gomega.HaveOccurred())
			opsBefore := countFuseOps(logs, s.opName, s.opSizeMiB, bucketName)

			_, stderr, err := e2epod.ExecCommandInContainerWithFullOutput(f, tPod.GetPodName(), specs.TesterContainerName, "/bin/sh", "-c", s.cmd)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "%q failed with stderr: %s", s.cmd, stderr)
			// BusyBox dd exits 0 on a short read or write, so also require one full block in and out.
			g.Expect(stderr).To(gomega.And(
				gomega.ContainSubstring("1+0 records in"),
				gomega.ContainSubstring("1+0 records out"),
			), "%q did not transfer one full block", s.cmd)

			// Wait briefly for the ops from this attempt to show up in the sidecar logs. The logs
			// are append-only, so once at least wantOps are logged the count is checked exactly.
			var ops int
			g.Eventually(func() (int, error) {
				logs, err := tPod.GetSidecarLogs()
				if err != nil {
					return 0, err
				}
				ops = countFuseOps(logs, s.opName, s.opSizeMiB, bucketName) - opsBefore
				return ops, nil
			}, 30*time.Second, retryPolling).Should(gomega.BeNumerically(">=", wantOps))
			g.Expect(ops).To(gomega.Equal(wantOps), "unexpected number of %dMiB %s ops", s.opSizeMiB, s.opName)
		}, 2*time.Minute, retryPolling).Should(gomega.Succeed())
	}
}

// defaultFuseMaxPages is the kernel's default limit on the size of a FUSE request, in pages: the
// default of /proc/sys/fs/fuse/max_pages_limit, and the fixed limit on kernels without that sysctl.
// A mount is capped at it unless the driver raises the limit for the mount.
const defaultFuseMaxPages = 256

// defaultMaxFuseRequestMiB returns that limit in MiB for the node running tPod. It depends on the
// kernel page size: 1MiB with 4KiB pages, 4MiB with 16KiB pages and 16MiB with 64KiB pages.
func defaultMaxFuseRequestMiB(f *framework.Framework, tPod *specs.TestPod) int {
	out := tPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, "getconf PAGESIZE")
	pageSizeBytes, err := strconv.Atoi(strings.TrimSpace(out))
	framework.ExpectNoError(err, "unexpected output of getconf PAGESIZE: %q", out)
	return defaultFuseMaxPages * pageSizeBytes / chunkSize1MiBBytes
}

func (t *gcsFuseCSIKernelParamsTestSuite) DefineTests(driver storageframework.TestDriver, pattern storageframework.TestPattern) {
	type local struct {
		config         *storageframework.PerTestConfig
		volumeResource *storageframework.VolumeResource
	}
	var l local
	ctx := context.Background()

	// Beware that it also registers an AfterEach which renders f unusable. Any code using
	// f must run inside an It or Context callback.
	f := framework.NewFrameworkWithCustomTimeouts("kernel-params", storageframework.GetDriverTimeouts(driver))
	f.NamespacePodSecurityEnforceLevel = admissionapi.LevelPrivileged

	init := func(configPrefix ...string) {
		skipIfKernelParamsNotSupported()

		l = local{}
		l.config = driver.PrepareTest(ctx, f)
		l.config.Prefix = configPrefix[0]
		l.volumeResource = storageframework.CreateVolumeResource(ctx, driver, l.config, pattern, e2evolume.SizeRange{})
	}

	cleanup := func() {
		var cleanUpErrs []error
		cleanUpErrs = append(cleanUpErrs, l.volumeResource.CleanupResource(ctx))
		err := utilerrors.NewAggregate(cleanUpErrs)
		framework.ExpectNoError(err, "while cleaning up")
	}

	ginkgo.It("should verify kernel params config file is written for zonal bucket", func() {
		if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && !driver.EnableZB {
			e2eskipper.Skipf("skip for regional bucket")
		}
		init(specs.EnableKernelParamsPrefix)
		defer cleanup()

		ginkgo.By("Configuring and setting up test pod")
		tPod := setupAndDeployTestPod(ctx, f, l.volumeResource, false /* needsFuseConnections */)

		ginkgo.By("Verifying kernel params config file is present")
		tPod.VerifyExecInPodSucceedWithFullOutput(f, specs.TesterContainerName, fmt.Sprintf("cat %s", kernelParamsConfigFilePath(volumeName)))

		ginkgo.By("Deleting the pod")
		tPod.Cleanup(ctx)
	})

	ginkgo.It("should verify that CSI read_ahead_kb is overwritten by GCSFuse default setting for zonal bucket", func() {
		if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && !driver.EnableZB {
			e2eskipper.Skipf("skip for regional bucket")
		}
		init(specs.EnableKernelParamsPrefix)
		defer cleanup()

		ginkgo.By("Configuring and setting up test pod")
		// This read_ahead_kb will be overwritten by GCSFuse default readAheadKb in config file.
		tPod := setupAndDeployTestPod(ctx, f, l.volumeResource, false /* needsFuseConnections */, fmt.Sprintf("read_ahead_kb=%s", CustomCSIReadAhead3MiB))

		ginkgo.By("Verifying read_ahead_kb is eventually overwritten by GCSFuse default value")
		expectedValue := kernelParamValueFromConfigFile(f, tPod, volumeName, MaxReadAheadKb)
		gomega.Eventually(func() string {
			return KernelParamValueFromMount(f, tPod, MaxReadAheadKb)
		}, retryTimeout, retryPolling).Should(gomega.Equal(expectedValue))

		ginkgo.By("Verify actual value of ReadAheadKb is not equal to CSI read_ahead_kb value")
		actualValue := KernelParamValueFromMount(f, tPod, MaxReadAheadKb)
		gomega.Expect(actualValue).ShouldNot(gomega.Equal(CustomCSIReadAhead3MiB))

		ginkgo.By("Deleting the pod")
		tPod.Cleanup(ctx)
	})

	ginkgo.It("should verify that readAheadKb is overwritten by GCSFuse user provided value for zonal bucket", func() {
		if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && !driver.EnableZB {
			e2eskipper.Skipf("skip for regional bucket")
		}
		init(specs.EnableKernelParamsPrefix)
		defer cleanup()

		ginkgo.By("Configuring and setting up test pod")
		// This read_ahead_kb will be overwritten by user provided GCSFuse max-read-ahead-kb in config file.
		tPod := setupAndDeployTestPod(ctx, f, l.volumeResource, false /* needsFuseConnections */, fmt.Sprintf("read_ahead_kb=%s,file-system:max-read-ahead-kb:%s", CustomCSIReadAhead3MiB, CustomGCSFuseMaxReadAhead6MiB))

		ginkgo.By("Verifying ReadAheadkb is eventually overwritten by user provided value of GCSFuse max-read-ahead-kb")
		expectedValue := kernelParamValueFromConfigFile(f, tPod, volumeName, MaxReadAheadKb)
		gomega.Expect(CustomGCSFuseMaxReadAhead6MiB).Should(gomega.Equal(expectedValue))
		gomega.Eventually(func() string {
			return KernelParamValueFromMount(f, tPod, MaxReadAheadKb)
		}, retryTimeout, retryPolling).Should(gomega.Equal(expectedValue))

		ginkgo.By("Deleting the pod")
		tPod.Cleanup(ctx)
	})

	ginkgo.It("should verify that max-background and congestion-threshold are changed to GCSFuse default setting for zonal bucket", func() {
		if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && !driver.EnableZB {
			e2eskipper.Skipf("skip for regional bucket")
		}
		init(specs.EnableKernelParamsPrefix)
		defer cleanup()

		ginkgo.By("Configuring and setting up test pod")
		tPod := setupAndDeployTestPod(ctx, f, l.volumeResource, true /* needsFuseConnections */)

		ginkgo.By("Verifying max-background is eventually changed to GCSFuse default value")
		expectedMaxBackground := kernelParamValueFromConfigFile(f, tPod, volumeName, MaxBackgroundRequests)
		gomega.Eventually(func() string {
			return KernelParamValueFromMount(f, tPod, MaxBackgroundRequests)
		}, retryTimeout, retryPolling).Should(gomega.Equal(expectedMaxBackground))

		ginkgo.By("Verifying congestion-threshold is eventually changed to GCSFuse default value")
		expectedCongestionThreshold := kernelParamValueFromConfigFile(f, tPod, volumeName, CongestionWindowThreshold)
		gomega.Eventually(func() string {
			return KernelParamValueFromMount(f, tPod, CongestionWindowThreshold)
		}, retryTimeout, retryPolling).Should(gomega.Equal(expectedCongestionThreshold))

		ginkgo.By("Deleting the pod")
		tPod.Cleanup(ctx)
	})

	ginkgo.It("should verify that max-background and congestion-threshold are changed to user provided value for zonal bucket", func() {
		if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && !driver.EnableZB {
			e2eskipper.Skipf("skip for regional bucket")
		}
		init(specs.EnableKernelParamsPrefix)
		defer cleanup()

		ginkgo.By("Configuring and setting up test pod")
		tPod := setupAndDeployTestPod(ctx, f, l.volumeResource, true /* needsFuseConnections */, fmt.Sprintf("file-system:max-background:%s,file-system:congestion-threshold:%s", CustomMaxBackground, CustomCongestionThreshold))

		ginkgo.By("Verifying max-background is eventually changed to user provided value")
		expectedMaxBackground := kernelParamValueFromConfigFile(f, tPod, volumeName, MaxBackgroundRequests)
		gomega.Expect(CustomMaxBackground).Should(gomega.Equal(expectedMaxBackground))
		gomega.Eventually(func() string {
			return KernelParamValueFromMount(f, tPod, MaxBackgroundRequests)
		}, retryTimeout, retryPolling).Should(gomega.Equal(expectedMaxBackground))

		ginkgo.By("Verifying congestion-threshold is eventually changed to user provided value")
		expectedCongestionThreshold := kernelParamValueFromConfigFile(f, tPod, volumeName, CongestionWindowThreshold)
		gomega.Expect(CustomCongestionThreshold).Should(gomega.Equal(expectedCongestionThreshold))
		gomega.Eventually(func() string {
			return KernelParamValueFromMount(f, tPod, CongestionWindowThreshold)
		}, retryTimeout, retryPolling).Should(gomega.Equal(expectedCongestionThreshold))

		ginkgo.By("Deleting the pod")
		tPod.Cleanup(ctx)
	})

	ginkgo.DescribeTable("should verify that kernel params are continuously updated if config file is changed for zonal bucket",
		func(paramName ParamName, newValue string, needsFuseConnections bool) {
			if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && !driver.EnableZB {
				e2eskipper.Skipf("skip for regional bucket")
			}
			init(specs.EnableKernelParamsPrefix)
			defer cleanup()

			ginkgo.By("Configuring and setting up test pod")
			tPod := setupAndDeployTestPod(ctx, f, l.volumeResource, true /* needsFuseConnections */)

			ginkgo.By(fmt.Sprintf("Verifying %s is eventually changed to GCSFuse default value", paramName))
			expectedDefaultValue := kernelParamValueFromConfigFile(f, tPod, volumeName, paramName)
			gomega.Eventually(func() string {
				return KernelParamValueFromMount(f, tPod, paramName)
			}, retryTimeout, retryPolling).Should(gomega.Equal(expectedDefaultValue))

			ginkgo.By(fmt.Sprintf("Verifying %s is eventually changed to new value upon config file change", paramName))
			updateKernelParamValueInConfigFileAtomically(f, tPod, paramName, volumeName, newValue)
			gomega.Eventually(func() string {
				return KernelParamValueFromMount(f, tPod, paramName)
			}, retryTimeout, retryPolling).Should(gomega.Equal(newValue))

			ginkgo.By("Deleting the pod")
			tPod.Cleanup(ctx)
		},
		ginkgo.Entry("for read-ahead-kb", MaxReadAheadKb, CustomGCSFuseMaxReadAhead8MiB, false),
		ginkgo.Entry("for max-background", MaxBackgroundRequests, CustomMaxBackground, true),
		ginkgo.Entry("for congestion-threshold", CongestionWindowThreshold, CustomCongestionThreshold, true),
	)

	ginkgo.It("should verify kernel params config file is not written for regional bucket", func() {
		if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && driver.EnableZB {
			e2eskipper.Skipf("skip for zonal bucket")
		}
		init(specs.EnableKernelParamsPrefix)
		defer cleanup()

		ginkgo.By("Configuring and setting up test pod")
		tPod := setupAndDeployTestPod(ctx, f, l.volumeResource, false /* needsFuseConnections */)

		ginkgo.By("Verifying kernel params config file is not written")
		tPod.VerifyExecInPodFail(f, specs.TesterContainerName, fmt.Sprintf("cat %s", kernelParamsConfigFilePath(volumeName)), 1)

		ginkgo.By("Deleting the pod")
		tPod.Cleanup(ctx)
	})

	ginkgo.It("should verify node_fuse_max_request_limit_kb=0 disables higher file I/O", func() {
		if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && driver.EnableZB {
			e2eskipper.Skipf("skip for zonal bucket")
		}
		skipIfFuseMaxRequestSizeNotSupported()
		init(specs.EnableKernelParamsPrefix)
		defer cleanup()

		// GCSFuse asks for 32MiB requests here, which is above the kernel default on every page size,
		// so that the effect of node_fuse_max_request_limit_kb=0 shows on 4KiB, 16KiB and 64KiB page nodes.
		ginkgo.By("Configuring and deploying test pod with a 32MiB GCSFuse request size, node_fuse_max_request_limit_kb=0 and trace logging")
		tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		tPod.SetupVolume(l.volumeResource, volumeName, mountPath, false,
			fmt.Sprintf("enable-kernel-reader=true,node_fuse_max_request_limit_kb=0,file-system:fuse-max-request-size-kb:%d,logging:severity:trace", requestSize32MiBInKiB))
		tPod.SetupTmpVolumeMount(tmpMountPath)
		tPod.SetResource("100m", "50Mi", "100Mi")
		defer tPod.Cleanup(ctx)

		tPod.Create(ctx)
		tPod.WaitForRunning(ctx)
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mountpoint %q", mountPath))

		bucketName := l.volumeResource.VolSource.CSI.VolumeAttributes["bucketName"]

		// With node_fuse_max_request_limit_kb=0 the driver does not raise the kernel's FUSE request size
		// limit, so reads stay capped at the kernel default instead of the 32MiB that GCSFuse asks for.
		// Writes arrive in 1MiB blocks.
		want := fuseIOExpectation{fileSizeMiB: testFileSize32MiB, writeOpSizeMiB: 1, readOpSizeMiB: min(testFileSize32MiB, defaultMaxFuseRequestMiB(f, tPod))}
		ginkgo.By("Write and read a 32MiB file and verify 1MiB write I/O and read I/O capped at the kernel default request size in sidecar logs")
		verifyFuseIO(f, tPod, mountPath, bucketName, want)
	})

	ginkgo.It("should verify enabling kernel reader results in 16MiB readFile I/O", func() {
		if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && driver.EnableZB {
			e2eskipper.Skipf("skip for zonal bucket")
		}
		skipIfFuseMaxRequestSizeNotSupported()
		init(specs.EnableKernelParamsPrefix)
		defer cleanup()

		ginkgo.By("Configuring and setting up test pod with trace logging")
		tPod := setupAndDeployTestPod(ctx, f, l.volumeResource, false /* needsFuseConnections */, "enable-kernel-reader=true,logging:severity:trace")
		defer tPod.Cleanup(ctx)

		bucketName := l.volumeResource.VolSource.CSI.VolumeAttributes["bucketName"]

		// Writes arrive in 1MiB blocks and the read in a single 16MiB block. When
		// /proc/sys/fs/fuse/max_pages_limit is unsupported on the node the driver cannot raise the
		// kernel's FUSE request size limit, so the read stays capped at the kernel default.
		want := fuseIOExpectation{fileSizeMiB: testFileSizeMiB, writeOpSizeMiB: 1, readOpSizeMiB: testFileSizeMiB}
		if !isFuseMaxPagesLimitSupported(f, tPod) {
			want.readOpSizeMiB = min(want.fileSizeMiB, defaultMaxFuseRequestMiB(f, tPod))
		}
		ginkgo.By("Write and read a 16MiB file and verify write and read I/O in sidecar logs")
		verifyFuseIO(f, tPod, mountPath, bucketName, want)
	})

	ginkgo.It("should verify enabling kernel reader with non-default setting results in 32MiB read and write file I/O", func() {
		if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && driver.EnableZB {
			e2eskipper.Skipf("skip for zonal bucket")
		}
		skipIfFuseMaxRequestSizeNotSupported()
		init(specs.EnableKernelParamsPrefix)
		defer cleanup()

		ginkgo.By("Configuring and deploying test pod with 32MiB limits and trace logging")
		tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		tPod.SetupVolume(l.volumeResource, volumeName, mountPath, false,
			fmt.Sprintf("enable-kernel-reader=true,node_fuse_max_request_limit_kb=%d,file-system:fuse-max-request-size-kb:%d,logging:severity:trace", requestSize32MiBInKiB, requestSize32MiBInKiB))
		tPod.SetupTmpVolumeMount(tmpMountPath)
		tPod.SetResource("100m", "50Mi", "100Mi")
		defer tPod.Cleanup(ctx)

		tPod.Create(ctx)
		tPod.WaitForRunning(ctx)
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mountpoint %q", mountPath))

		bucketName := l.volumeResource.VolSource.CSI.VolumeAttributes["bucketName"]

		// Writes arrive in 1MiB blocks and the read in a single 32MiB block. When
		// /proc/sys/fs/fuse/max_pages_limit is unsupported on the node the driver cannot raise the
		// kernel's FUSE request size limit, so the read stays capped at the kernel default.
		want := fuseIOExpectation{fileSizeMiB: testFileSize32MiB, writeOpSizeMiB: 1, readOpSizeMiB: testFileSize32MiB}
		if !isFuseMaxPagesLimitSupported(f, tPod) {
			want.readOpSizeMiB = min(want.fileSizeMiB, defaultMaxFuseRequestMiB(f, tPod))
		}
		ginkgo.By("Write and read a 32MiB file and verify write and read I/O in sidecar logs")
		verifyFuseIO(f, tPod, mountPath, bucketName, want)
	})

	ginkgo.It("should verify enabling kernel reader on multiple volumes inside a single pod yields independent 16MiB and 32MiB block file I/O", func() {
		if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && driver.EnableZB {
			e2eskipper.Skipf("skip for zonal bucket")
		}
		skipIfFuseMaxRequestSizeNotSupported()
		init(specs.EnableKernelParamsPrefix)
		defer cleanup()

		ginkgo.By("Creating the second volume resource (second bucket)")
		l.config.Prefix = specs.EnableKernelParamsPrefix
		volumeResource2 := storageframework.CreateVolumeResource(ctx, driver, l.config, pattern, e2evolume.SizeRange{})
		defer func() {
			if volumeResource2 != nil {
				framework.ExpectNoError(volumeResource2.CleanupResource(ctx))
			}
		}()

		const (
			mountPath16 = "/mnt/test-16mib"
			mountPath32 = "/mnt/test-32mib"
		)

		ginkgo.By("Configuring and deploying a multi-volume test pod")
		tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		tPod.SetupVolume(l.volumeResource, "vol-16mib", mountPath16, false,
			"enable-kernel-reader=true,logging:severity:trace")
		tPod.SetupVolume(volumeResource2, "vol-32mib", mountPath32, false,
			fmt.Sprintf("enable-kernel-reader=true,node_fuse_max_request_limit_kb=%d,file-system:fuse-max-request-size-kb:%d,logging:severity:trace", requestSize32MiBInKiB, requestSize32MiBInKiB))
		tPod.SetupTmpVolumeMount(tmpMountPath)
		tPod.SetResource("100m", "50Mi", "100Mi")
		defer tPod.Cleanup(ctx)

		tPod.Create(ctx)
		tPod.WaitForRunning(ctx)
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mountpoint %q", mountPath16))
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mountpoint %q", mountPath32))

		bucketName16 := l.volumeResource.VolSource.CSI.VolumeAttributes["bucketName"]
		bucketName32 := volumeResource2.VolSource.CSI.VolumeAttributes["bucketName"]

		// On each volume, writes arrive in 1MiB blocks and the read in a single block of the file
		// size. When /proc/sys/fs/fuse/max_pages_limit is unsupported on the node the driver cannot
		// raise the kernel's FUSE request size limit, so reads stay capped at the kernel default.
		want16 := fuseIOExpectation{fileSizeMiB: testFileSizeMiB, writeOpSizeMiB: 1, readOpSizeMiB: testFileSizeMiB}
		want32 := fuseIOExpectation{fileSizeMiB: testFileSize32MiB, writeOpSizeMiB: 1, readOpSizeMiB: testFileSize32MiB}
		if !isFuseMaxPagesLimitSupported(f, tPod) {
			defaultMaxMiB := defaultMaxFuseRequestMiB(f, tPod)
			want16.readOpSizeMiB = min(want16.fileSizeMiB, defaultMaxMiB)
			want32.readOpSizeMiB = min(want32.fileSizeMiB, defaultMaxMiB)
		}

		ginkgo.By("Write 16MiB to Volume 1 (vol-16mib) and verify write and read logs")
		verifyFuseIO(f, tPod, mountPath16, bucketName16, want16)

		ginkgo.By("Write 32MiB to Volume 2 (vol-32mib) and verify write and read logs")
		verifyFuseIO(f, tPod, mountPath32, bucketName32, want32)
	})

	ginkgo.It("should verify that once the GCSFuse mount is done the FUSE max_pages_limit on the host is reverted back to its original default value", func() {
		if driver, ok := driver.(*specs.GCSFuseCSITestDriver); ok && driver.EnableZB {
			e2eskipper.Skipf("skip for zonal bucket")
		}
		skipIfFuseMaxRequestSizeNotSupported()
		init(specs.EnableKernelParamsPrefix)
		defer cleanup()

		driverNamespace := "gcs-fuse-csi-driver"
		if os.Getenv(specs.IsOSSEnvVar) != "true" {
			driverNamespace = "kube-system"
		}

		ginkgo.By("Listing CSI driver pods to select a node")
		pods, err := f.ClientSet.CoreV1().Pods(driverNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: "k8s-app=gcs-fuse-csi-driver",
		})
		framework.ExpectNoError(err)
		gomega.Expect(pods.Items).ToNot(gomega.BeEmpty())

		// Pick the first driver pod to pin our test pods to its node
		driverPod := pods.Items[0]
		nodeName := driverPod.Spec.NodeName

		ginkgo.By("Configuring a host-reader helper pod pinned to the selected node")
		helperPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		hostFuseVol := &storageframework.VolumeResource{
			VolSource: &corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: "/proc/sys/fs",
				},
			},
		}
		helperPod.SetupVolume(hostFuseVol, "host-fuse", "/host-proc-sys-fs", false)
		helperPod.SetNodeAffinity(nodeName, true)

		ginkgo.By("Deploying the host-reader helper pod")
		helperPod.Create(ctx)
		defer helperPod.Cleanup(ctx)
		helperPod.WaitForRunning(ctx)

		if !isFuseMaxPagesLimitSupported(f, helperPod) {
			e2eskipper.Skipf("skip max_pages_limit revert check because /proc/sys/fs/fuse/max_pages_limit is not supported on node %s", nodeName)
		}

		ginkgo.By("Reading the initial FUSE max_pages_limit on the host via the helper pod")
		limitStr := helperPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, "cat /host-proc-sys-fs/fuse/max_pages_limit")
		initialLimit, err := strconv.ParseInt(strings.TrimSpace(limitStr), 10, 64)
		framework.ExpectNoError(err)

		ginkgo.By("Configuring the GCSFuse test pod with GCSFuse volume and node affinity")
		tPod := specs.NewTestPod(f.ClientSet, f.Namespace)
		tPod.SetupVolume(l.volumeResource, volumeName, mountPath, false, "enable-kernel-reader=true")
		tPod.SetupTmpVolumeMount(tmpMountPath)
		tPod.SetNodeAffinity(nodeName, true)

		ginkgo.By("Deploying the GCSFuse test pod")
		tPod.Create(ctx)
		defer tPod.Cleanup(ctx)
		tPod.WaitForRunning(ctx)

		ginkgo.By("Checking that the GCSFuse mount is active")
		tPod.VerifyExecInPodSucceed(f, specs.TesterContainerName, fmt.Sprintf("mountpoint %q", mountPath))

		ginkgo.By("Reading the FUSE max_pages_limit on the host again via the helper pod")
		limitStr = helperPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, "cat /host-proc-sys-fs/fuse/max_pages_limit")
		currentLimit, err := strconv.ParseInt(strings.TrimSpace(limitStr), 10, 64)
		framework.ExpectNoError(err)

		gomega.Expect(currentLimit).To(gomega.Equal(initialLimit), "host max_pages_limit (%d) should be reverted back to its initial value (%d)", currentLimit, initialLimit)
	})
}

func isFuseMaxPagesLimitSupported(f *framework.Framework, tPod *specs.TestPod) bool {
	out := tPod.VerifyExecInPodSucceedWithOutput(f, specs.TesterContainerName, "if [ -e /proc/sys/fs/fuse/max_pages_limit ] || [ -e /host-proc-sys-fs/fuse/max_pages_limit ]; then echo true; else echo false; fi")
	return strings.TrimSpace(out) == "true"
}
