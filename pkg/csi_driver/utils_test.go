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
	"os"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
)

const (
	TraceStr = "trace"
)

func TestRemoveBucketSuffixIfPresentAndReturnVolumeId(t *testing.T) {
	t.Parallel()
	t.Run("removing bucket suffix if present and returning volume id", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name          string
			bucketName    string
			expectedValue string
		}{
			{
				name:          "should return bucket name without suffix, no special character",
				bucketName:    "bucket-name:1234567890123456789",
				expectedValue: "bucket-name",
			},
			{
				name:          "should return bucket name without suffix, special character",
				bucketName:    "bucket-name:1234567890123456789@us-central1",
				expectedValue: "bucket-name",
			},
			{
				name:          "should return bucket name without suffix, no colon with special character",
				bucketName:    "bucket-name@us-central1",
				expectedValue: "bucket-name@us-central1",
			},
			{
				name:          "should return bucket name without suffix, two colons",
				bucketName:    "bucket-name:1234567890123456789:12",
				expectedValue: "bucket-name",
			},
			{
				name:          "should return bucket name without suffix, no special character and no colon",
				bucketName:    "bucket-name",
				expectedValue: "bucket-name",
			},
			{
				name:          "should return bucket name without suffix, no bucket name",
				bucketName:    ":xyz",
				expectedValue: "",
			},
		}

		for _, tc := range testCases {
			t.Logf("test case: %s", tc.name)
			actual := parseVolumeID(tc.bucketName)
			if actual != tc.expectedValue {
				t.Errorf("Got value %v, but expected %v", actual, tc.expectedValue)
			}
		}
	})
}
func TestExtractErrorFromGcsFuseErrorFile(t *testing.T) {
	t.Parallel()
	t.Run("modifies error code to be returned for slo parsing", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name         string
			errorMessage []byte
			expectedCode codes.Code
		}{
			{
				name:         "bootstrap config error",
				errorMessage: []byte("ERROR: [xds] Attempt to set a bootstrap configuration even though one is already set via environment variables."),
				expectedCode: codes.Unavailable,
			},
			{
				name:         "deprecated flag error",
				errorMessage: []byte("Flag --stat-cache-ttl has been deprecated, This flag has been deprecated (starting v2.0) in favor of metadata-cache-ttl-secs."),
				expectedCode: codes.Unavailable,
			},
			{
				name:         "deprecated flag error 2",
				errorMessage: []byte("Flag --max-retry-duration has been deprecated, This is currently unused."),
				expectedCode: codes.Unavailable,
			},
			{
				name:         "bucket doesn't exist error",
				errorMessage: []byte("something went wrong: bucket doesn't exist"),
				expectedCode: codes.NotFound,
			},
			{
				name:         "authentication error",
				errorMessage: []byte("you set up gcsfuse without authentication, googleapi: Error 403: Anonymous users do not have storage.objects.list access to bucket, forbidden"),
				expectedCode: codes.PermissionDenied,
			},
			{
				name:         "killed",
				errorMessage: []byte("Something wen't wrong - signal: killed"),
				expectedCode: codes.ResourceExhausted,
			},
			{
				name:         "incrorrect usage error",
				errorMessage: []byte("Incorrect Usage: Missing argument 'BUCKET_NAME'"),
				expectedCode: codes.InvalidArgument,
			},
			{
				name:         "internal error",
				errorMessage: []byte("error that should be added to slo"),
				expectedCode: codes.Internal,
			},
		}

		for _, tc := range testCases {
			t.Logf("test case: %s", tc.name)
			actualCode, _ := extractErrorFromGcsFuseErrorFile(tc.errorMessage)
			if actualCode != tc.expectedCode {
				t.Errorf("Got value %v, but expected %v", actualCode, tc.expectedCode)
			}
		}
	})
}
func TestJoinMountOptions(t *testing.T) {
	t.Parallel()
	t.Run("joining mount options into one", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name            string
			existingOptions []string
			newOptions      []string
			expectedOptions []string
		}{
			{
				name:            "should return deduplicated options",
				existingOptions: []string{"o=noexec", "o=sync", "rw"},
				newOptions:      []string{"o=noexec", "implicit-dirs", "rw"},
				expectedOptions: []string{"o=noexec", "o=sync", "rw", "implicit-dirs"},
			},
			{
				name:            "should return deduplicated options with overwritable options",
				existingOptions: []string{"o=noexec", "o=sync", "gid=3003", "file-mode=664", "dir-mode=775"},
				newOptions:      []string{"o=noexec", "uid=1001", "gid=2002", "file-mode=644", "dir-mode=755"},
				expectedOptions: []string{"o=noexec", "o=sync", "uid=1001", "gid=2002", "file-mode=644", "dir-mode=755"},
			},
		}

		for _, tc := range testCases {
			t.Logf("test case: %s", tc.name)
			output := joinMountOptions(tc.existingOptions, tc.newOptions)

			less := func(a, b string) bool { return a > b }
			if diff := cmp.Diff(output, tc.expectedOptions, cmpopts.SortSlices(less)); diff != "" {
				t.Errorf("unexpected options args (-got, +want)\n%s", diff)
			}
		}
	})
}

func TestIsSidecarVersionSupportedForTokenServer(t *testing.T) {
	t.Parallel()
	t.Run("checking if sidecar version is supported for token server", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name              string
			imageName         string
			expectedSupported bool
		}{
			{
				name:              "should return true for supported sidecar version",
				imageName:         "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.18.3-gke.2@sha256:abcd",
				expectedSupported: true,
			},
			{
				name:              "should return true for supported sidecar version with container registory gke.gcr.io",
				imageName:         "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.18.3-gke.2@sha256:abcd",
				expectedSupported: true,
			},
			{
				name:              "should return false for unmanaged container registory with substring gke.gcr.io",
				imageName:         "random-gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.18.3-gke.2@sha256:abcd",
				expectedSupported: false,
			},
			{
				name:              "should return false for unmanaged container registory with subdir gke.gcr.io",
				imageName:         "randomhost.gcr.io/gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.18.3-gke.2@sha256:abcd",
				expectedSupported: false,
			},
			{
				name:              "should return true for supported sidecar version in staging gcr",
				imageName:         "gcr.io/gke-release-staging/gcs-fuse-csi-driver-sidecar-mounter:v1.17.2-gke.0@sha256:abcd",
				expectedSupported: true,
			},
			{
				name:              "should return false for unsupported sidecar version",
				imageName:         "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.16.7-gke.1@sha256:abcd",
				expectedSupported: false,
			},
			{
				name:              "should return false for private sidecar",
				imageName:         "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.17.2-gke.0@sha256:abcd",
				expectedSupported: false,
			},
		}

		for _, tc := range testCases {
			t.Logf("test case: %s", tc.name)
			actual := isSidecarVersionSupportedForTokenServer(tc.imageName)
			if actual != tc.expectedSupported {
				t.Errorf("Got supported %v, but expected %v", actual, tc.expectedSupported)
			}
		}
	})
}

func TestIsSidecarVersionSupportedForDefaultingFlags(t *testing.T) {
	t.Parallel()
	t.Run("checking if sidecar version is supported for defaulting flags", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name              string
			imageName         string
			expectedSupported bool
		}{
			{
				name:              "should return true for supported sidecar version (managed driver image)",
				imageName:         "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.99.0-gke.2@sha256:abcd",
				expectedSupported: true,
			},
			{
				name:              "should return true for supported sidecar version in staging gcr",
				imageName:         "gcr.io/gke-release-staging/gcs-fuse-csi-driver-sidecar-mounter:v1.99.0-gke.0@sha256:abcd",
				expectedSupported: true,
			},
			{
				name:              "should return true for supported sidecar version (non-managed driver image)",
				imageName:         "gcr.io/prow-gob-internal-boskos-447/gcs-fuse-csi-driver/gcs-fuse-csi-driver-sidecar-mounter:v1.15.1-gke.0-14-gf752039e_linux_amd64@sha:abcd",
				expectedSupported: true,
			},
			{
				name:              "should return false for unsupported sidecar version",
				imageName:         "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.14.0-gke.1@sha256:abcd",
				expectedSupported: false,
			},
			{
				name:              "should return false for private sidecar",
				imageName:         "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.12.2-gke.0@sha256:abcd",
				expectedSupported: false,
			},
		}

		for _, tc := range testCases {
			t.Logf("test case: %s", tc.name)
			actual := isSidecarVersionSupportedForGivenFeature(tc.imageName, MachineTypeAutoConfigSidecarMinVersion)
			if actual != tc.expectedSupported {
				t.Errorf("Got supported %v, but expected %v", actual, tc.expectedSupported)
			}
		}
	})
}

func TestParseVolumeAttributes(t *testing.T) {
	t.Parallel()
	t.Run("parsing volume attributes into mount options", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name                             string
			volumeContext                    map[string]string
			expectedMountOptions             []string
			expectedSkipBucketAccessCheck    bool
			expectedDisableMetricsCollection bool
			expectedOptInHostNetworkKSA      bool
			expectedIdentityProvider         string
			expectedErr                      bool
		}{
			{
				name:                 "should return correct fileCacheCapacity 1",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheCapacity: "500Gi"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheCapacity] + "512000"},
			},
			{
				name:                 "should return correct fileCacheCapacity 2",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheCapacity: "50000000"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheCapacity] + "50"},
			},
			{
				name:                 "should return correct fileCacheCapacity 3",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheCapacity: "50e6"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheCapacity] + "50"},
			},
			{
				name:                 "should return correct fileCacheCapacity 4",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheCapacity: "-1"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheCapacity] + "-1"},
			},
			{
				name:                 "should return correct fileCacheCapacity 5",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheCapacity: "-100"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheCapacity] + "-1"},
			},
			{
				name:                 "should return correct fileCacheCapacity 6",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheCapacity: "0"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheCapacity] + "0"},
			},
			{
				name:          "should throw error for invalid fileCacheCapacity",
				volumeContext: map[string]string{VolumeContextKeyFileCacheCapacity: "abc"},
				expectedErr:   true,
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 1",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "500Gi"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "512000"},
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 2",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "50000000"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "50"},
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 3",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "50e6"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "50"},
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 4",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "-1"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "-1"},
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 5",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "-100"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "-1"},
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 6",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "0"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "0"},
			},
			{
				name:          "should throw error for invalid metadataStatCacheCapacity",
				volumeContext: map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "abc"},
				expectedErr:   true,
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 1",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "500Gi"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "512000"},
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 2",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "50000000"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "50"},
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 3",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "50e6"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "50"},
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 4",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "-1"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "-1"},
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 5",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "-100"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "-1"},
			},
			{
				name:                 "should return correct metadataStatCacheCapacity 6",
				volumeContext:        map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "0"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "0"},
			},
			{
				name:          "should throw error for invalid metadataStatCacheCapacity",
				volumeContext: map[string]string{VolumeContextKeyMetadataStatCacheCapacity: "abc"},
				expectedErr:   true,
			},
			{
				name:                 "should return correct metadataTypeCacheCapacity 1",
				volumeContext:        map[string]string{VolumeContextKeyMetadataTypeCacheCapacity: "500Gi"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataTypeCacheCapacity] + "512000"},
			},
			{
				name:                 "should return correct metadataTypeCacheCapacity 2",
				volumeContext:        map[string]string{VolumeContextKeyMetadataTypeCacheCapacity: "50000000"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataTypeCacheCapacity] + "50"},
			},
			{
				name:                 "should return correct metadataTypeCacheCapacity 3",
				volumeContext:        map[string]string{VolumeContextKeyMetadataTypeCacheCapacity: "50e6"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataTypeCacheCapacity] + "50"},
			},
			{
				name:                 "should return correct metadataTypeCacheCapacity 4",
				volumeContext:        map[string]string{VolumeContextKeyMetadataTypeCacheCapacity: "-1"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataTypeCacheCapacity] + "-1"},
			},
			{
				name:                 "should return correct metadataTypeCacheCapacity 5",
				volumeContext:        map[string]string{VolumeContextKeyMetadataTypeCacheCapacity: "-100"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataTypeCacheCapacity] + "-1"},
			},
			{
				name:                 "should return correct metadataTypeCacheCapacity 6",
				volumeContext:        map[string]string{VolumeContextKeyMetadataTypeCacheCapacity: "0"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataTypeCacheCapacity] + "0"},
			},
			{
				name:          "should throw error for invalid metadataTypeCacheCapacity",
				volumeContext: map[string]string{VolumeContextKeyMetadataTypeCacheCapacity: "abc"},
				expectedErr:   true,
			},
			{
				name:                 "should return correct fileCacheForRangeRead 1",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheForRangeRead: util.TrueStr},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheForRangeRead] + util.TrueStr},
			},
			{
				name:                 "should return correct fileCacheForRangeRead 2",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheForRangeRead: "True"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheForRangeRead] + util.TrueStr},
			},
			{
				name:                 "should return correct fileCacheForRangeRead 3",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheForRangeRead: util.FalseStr},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheForRangeRead] + util.FalseStr},
			},
			{
				name:                 "should return correct fileCacheForRangeRead 4",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheForRangeRead: "False"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheForRangeRead] + util.FalseStr},
			},
			{
				name:                 "should return correct fileCacheForRangeRead 5",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheForRangeRead: "1"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheForRangeRead] + util.TrueStr},
			},
			{
				name:                 "should return correct fileCacheForRangeRead 6",
				volumeContext:        map[string]string{VolumeContextKeyFileCacheForRangeRead: "0"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheForRangeRead] + util.FalseStr},
			},
			{
				name:          "should throw error for invalid fileCacheForRangeRead",
				volumeContext: map[string]string{VolumeContextKeyFileCacheForRangeRead: "abc"},
				expectedErr:   true,
			},
			{
				name:                 "should return correct metadataCacheTTLSeconds 1",
				volumeContext:        map[string]string{VolumeContextKeyMetadataCacheTTLSeconds: "100"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataCacheTTLSeconds] + "100"},
			},
			{
				name:                 "should return correct metadataCacheTTLSeconds 2",
				volumeContext:        map[string]string{VolumeContextKeyMetadataCacheTTLSeconds: "0"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataCacheTTLSeconds] + "0"},
			},
			{
				name:                 "should return correct metadataCacheTTLSeconds 3",
				volumeContext:        map[string]string{VolumeContextKeyMetadataCacheTTLSeconds: "-1"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataCacheTTLSeconds] + "-1"},
			},
			{
				name:                 "should return correct metadataCacheTTLSeconds 4",
				volumeContext:        map[string]string{VolumeContextKeyMetadataCacheTTLSeconds: "-100"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataCacheTTLSeconds] + "-1"},
			},
			{
				name:          "should throw error for invalid metadataCacheTTLSeconds 1",
				volumeContext: map[string]string{VolumeContextKeyMetadataCacheTTLSeconds: "abc"},
				expectedErr:   true,
			},
			{
				name:          "should throw error for invalid metadataCacheTTLSeconds 2",
				volumeContext: map[string]string{VolumeContextKeyMetadataCacheTTLSeconds: "0.01"},
				expectedErr:   true,
			},
			{
				name:                 "should return correct metadataCacheTtlSeconds 1",
				volumeContext:        map[string]string{VolumeContextKeyMetadataCacheTtlSeconds: "100"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataCacheTtlSeconds] + "100"},
			},
			{
				name:                 "should return correct metadataCacheTtlSeconds 2",
				volumeContext:        map[string]string{VolumeContextKeyMetadataCacheTtlSeconds: "0"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataCacheTtlSeconds] + "0"},
			},
			{
				name:                 "should return correct metadataCacheTtlSeconds 3",
				volumeContext:        map[string]string{VolumeContextKeyMetadataCacheTtlSeconds: "-1"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataCacheTtlSeconds] + "-1"},
			},
			{
				name:                 "should return correct metadataCacheTtlSeconds 4",
				volumeContext:        map[string]string{VolumeContextKeyMetadataCacheTtlSeconds: "-100"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataCacheTtlSeconds] + "-1"},
			},
			{
				name:          "should throw error for invalid metadataCacheTtlSeconds 1",
				volumeContext: map[string]string{VolumeContextKeyMetadataCacheTtlSeconds: "abc"},
				expectedErr:   true,
			},
			{
				name:          "should throw error for invalid metadataCacheTtlSeconds 2",
				volumeContext: map[string]string{VolumeContextKeyMetadataCacheTtlSeconds: "0.01"},
				expectedErr:   true,
			},
			{
				name:                 "should return correct gcsfuseLoggingSeverity",
				volumeContext:        map[string]string{VolumeContextKeyGcsfuseLoggingSeverity: "trace"},
				expectedMountOptions: []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyGcsfuseLoggingSeverity] + TraceStr},
			},
			{
				name: "should return correct mount options",
				volumeContext: map[string]string{
					VolumeContextKeyMountOptions:              "implicit-dirs,uid=1001",
					VolumeContextKeyGcsfuseLoggingSeverity:    "trace",
					VolumeContextKeyFileCacheCapacity:         "500Gi",
					VolumeContextKeyFileCacheForRangeRead:     util.TrueStr,
					VolumeContextKeyMetadataStatCacheCapacity: "-100",
					VolumeContextKeyMetadataTypeCacheCapacity: "0",
					VolumeContextKeyMetadataCacheTTLSeconds:   "3600",
				},
				expectedMountOptions: []string{
					"implicit-dirs",
					"uid=1001",
					volumeAttributesToMountOptionsMapping[VolumeContextKeyGcsfuseLoggingSeverity] + "trace",
					volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheCapacity] + "512000",
					volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheForRangeRead] + util.TrueStr,
					volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "-1",
					volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataTypeCacheCapacity] + "0",
					volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataCacheTTLSeconds] + "3600",
				},
			},
			{
				name:                          "should return correct mount options, and skip bucket access check flag",
				expectedSkipBucketAccessCheck: true,
				volumeContext: map[string]string{
					VolumeContextKeyMountOptions:              "implicit-dirs,uid=1001",
					VolumeContextKeyGcsfuseLoggingSeverity:    "trace",
					VolumeContextKeyFileCacheCapacity:         "500Gi",
					VolumeContextKeyFileCacheForRangeRead:     util.TrueStr,
					VolumeContextKeyMetadataStatCacheCapacity: "-100",
					VolumeContextKeyMetadataTypeCacheCapacity: "0",
					VolumeContextKeyMetadataCacheTTLSeconds:   "3600",
					VolumeContextKeySkipCSIBucketAccessCheck:  util.TrueStr,
				},
				expectedMountOptions: []string{
					"implicit-dirs",
					"uid=1001",
					volumeAttributesToMountOptionsMapping[VolumeContextKeyGcsfuseLoggingSeverity] + "trace",
					volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheCapacity] + "512000",
					volumeAttributesToMountOptionsMapping[VolumeContextKeyFileCacheForRangeRead] + util.TrueStr,
					volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataStatCacheCapacity] + "-1",
					volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataTypeCacheCapacity] + "0",
					volumeAttributesToMountOptionsMapping[VolumeContextKeyMetadataCacheTTLSeconds] + "3600",
				},
				expectedOptInHostNetworkKSA: false,
				expectedIdentityProvider:    "",
			},
			{
				name: "should return correct mount options for hostnetwork pod ksa opt in",
				volumeContext: map[string]string{
					VolumeContextKeyHostNetworkPodKSA: util.TrueStr,
				},
				expectedMountOptions:        []string{},
				expectedOptInHostNetworkKSA: true,
				expectedIdentityProvider:    "",
			},
			{
				name: "should return correct mount options for private sidecar user's hostnetwork pod ksa opt in",
				volumeContext: map[string]string{
					VolumeContextKeyHostNetworkPodKSA: util.TrueStr,
					VolumeContextKeyIdentityProvider:  "https://container.googleapis.com/v1/projects/p/locations/us-central1/clusters/c",
				},
				expectedMountOptions:        []string{},
				expectedOptInHostNetworkKSA: true,
				expectedIdentityProvider:    "https://container.googleapis.com/v1/projects/p/locations/us-central1/clusters/c",
			},
			{
				name:          "unexpected value for VolumeContextKeySkipCSIBucketAccessCheck",
				volumeContext: map[string]string{VolumeContextKeySkipCSIBucketAccessCheck: "blah"},
				expectedErr:   true,
			},
			{
				name:          "unexpected value for VolumeContextKeyHostNetworkPodKSA",
				volumeContext: map[string]string{VolumeContextKeyHostNetworkPodKSA: "blah"},
				expectedErr:   true,
			},
			{
				name:                 "value set to false for VolumeContextKeySkipCSIBucketAccessCheck",
				volumeContext:        map[string]string{VolumeContextKeySkipCSIBucketAccessCheck: util.FalseStr},
				expectedMountOptions: []string{},
			},
			{
				name:          "unexpected value for VolumeContextKeyDisableMetrics",
				volumeContext: map[string]string{VolumeContextKeyDisableMetrics: "blah"},
				expectedErr:   true,
			},
			{
				name:                             "value set to true for VolumeContextKeyDisableMetrics",
				volumeContext:                    map[string]string{VolumeContextKeyDisableMetrics: util.TrueStr},
				expectedMountOptions:             []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyDisableMetrics] + util.TrueStr},
				expectedDisableMetricsCollection: true,
			},
			{
				name:                             "value set to false for VolumeContextKeyDisableMetrics",
				volumeContext:                    map[string]string{VolumeContextKeyDisableMetrics: util.FalseStr},
				expectedMountOptions:             []string{volumeAttributesToMountOptionsMapping[VolumeContextKeyDisableMetrics] + util.FalseStr},
				expectedDisableMetricsCollection: false,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Logf("test case: %s", tc.name)
				output, _, skipCSIBucketAccessCheck, disableMetricsCollection, _, err := parseVolumeAttributes([]string{}, tc.volumeContext)
				if (err != nil) != tc.expectedErr {
					t.Errorf("Got error %v, but expected error %v", err, tc.expectedErr)
				}

				if tc.expectedErr {
					return
				}
				if tc.expectedSkipBucketAccessCheck != skipCSIBucketAccessCheck {
					t.Errorf("Got skipBucketAccessCheck %v, but expected %v", skipCSIBucketAccessCheck, tc.expectedSkipBucketAccessCheck)
				}
				if tc.expectedDisableMetricsCollection != disableMetricsCollection {
					t.Errorf("Got disableMetricsCollection %v, but expected %v", disableMetricsCollection, tc.expectedDisableMetricsCollection)
				}

				less := func(a, b string) bool { return a > b }
				if diff := cmp.Diff(output, tc.expectedMountOptions, cmpopts.SortSlices(less)); diff != "" {
					t.Errorf("unexpected options args (-got, +want)\n%s", diff)
				}
			})
		}
	})
}

func TestExtractErrorMsgFromGcsFuseErrorFileSymlinkBypass(t *testing.T) {
	t.Parallel()

	t.Run("rejects symlinked .volumes middle component", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		hostSecretVol := filepath.Join(base, "host-etc", "vhvol")
		if err := os.MkdirAll(hostSecretVol, 0o750); err != nil {
			t.Fatalf("mkdir hostSecretVol: %v", err)
		}
		if err := os.WriteFile(filepath.Join(hostSecretVol, util.ErrorFileName), []byte("SECRET_HOST_BYTES_12345"), 0o600); err != nil {
			t.Fatalf("write secret error file: %v", err)
		}

		emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods/uid/volumes/kubernetes.io~empty-dir", webhook.SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			t.Fatalf("mkdir emptyDirRoot: %v", err)
		}
		if err := os.Symlink(filepath.Join(base, "host-etc"), filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir)); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}

		errorFilePath := filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir, "vhvol", util.ErrorFileName)
		got, err := extractErrorMsgFromGcsFuseErrorFile(errorFilePath)
		if err == nil {
			t.Fatalf("expected error reading through symlinked .volumes, got bytes=%q", string(got))
		}
		if !util.IsSymlinkError(err) {
			t.Errorf("expected symlink error, got: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("expected zero leaked bytes, got: %q", string(got))
		}
	})

	t.Run("reads legitimate error file", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		volDir := filepath.Join(base, "var/lib/kubelet/pods/uid/volumes/kubernetes.io~empty-dir", webhook.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir, "vhvol")
		if err := os.MkdirAll(volDir, 0o750); err != nil {
			t.Fatalf("mkdir volDir: %v", err)
		}
		errorFilePath := filepath.Join(volDir, util.ErrorFileName)
		if err := os.WriteFile(errorFilePath, []byte("bucket doesn't exist"), 0o600); err != nil {
			t.Fatalf("write error file: %v", err)
		}

		got, err := extractErrorMsgFromGcsFuseErrorFile(errorFilePath)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(got) != "bucket doesn't exist" {
			t.Errorf("got %q, want %q", string(got), "bucket doesn't exist")
		}
	})

	t.Run("returns nil when error file does not exist", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		volDir := filepath.Join(base, "var/lib/kubelet/pods/uid/volumes/kubernetes.io~empty-dir", webhook.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir, "vhvol")
		if err := os.MkdirAll(volDir, 0o750); err != nil {
			t.Fatalf("mkdir volDir: %v", err)
		}

		got, err := extractErrorMsgFromGcsFuseErrorFile(filepath.Join(volDir, util.ErrorFileName))
		if err != nil {
			t.Fatalf("expected nil error for missing file, got: %v", err)
		}
		if got != nil {
			t.Errorf("expected nil bytes, got: %q", string(got))
		}
	})
}

func TestPutFlagsFromDriverToTargetPathSymlinkBypass(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	hostVictim := filepath.Join(base, "host-etc")
	if err := os.MkdirAll(hostVictim, 0o750); err != nil {
		t.Fatalf("mkdir hostVictim: %v", err)
	}
	emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods/uid/volumes/kubernetes.io~empty-dir", webhook.SidecarContainerTmpVolumeName)
	if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
		t.Fatalf("mkdir emptyDirRoot: %v", err)
	}
	volumesLink := filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir)
	if err := os.Symlink(hostVictim, volumesLink); err != nil {
		t.Fatalf("symlink .volumes: %v", err)
	}

	targetPath := filepath.Join(base, "var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/vhvol/mount")
	err := PutFlagsFromDriverToTargetPath(map[string]string{"machine-type": "n2-standard-4"}, targetPath, FlagFileForDefaultingPath)
	if err == nil || !util.IsSymlinkError(err) {
		t.Fatalf("expected symlink error from PutFlagsFromDriverToTargetPath, got: %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(hostVictim, FlagFileForDefaultingPath)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("flag file was written into host victim directory through symlink (statErr=%v)", statErr)
	}
}

func TestSymlinkOrInternalCode(t *testing.T) {
	t.Parallel()

	if got := symlinkOrInternalCode(fmt.Errorf("wrapped: %w", util.ErrSymlinkDetected)); got != codes.PermissionDenied {
		t.Errorf("symlinkOrInternalCode(ErrSymlinkDetected) = %v, want %v", got, codes.PermissionDenied)
	}
	if got := symlinkOrInternalCode(fmt.Errorf("wrapped: %w", unix.ELOOP)); got != codes.PermissionDenied {
		t.Errorf("symlinkOrInternalCode(ELOOP) = %v, want %v", got, codes.PermissionDenied)
	}
	if got := symlinkOrInternalCode(errors.New("generic io failure")); got != codes.Internal {
		t.Errorf("symlinkOrInternalCode(generic) = %v, want %v", got, codes.Internal)
	}
}

func TestCheckGcsFuseErrSymlinkReturnsPermissionDenied(t *testing.T) {
	t.Parallel()

	runningSidecarPod := &corev1.Pod{
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: webhook.GcsFuseSidecarName,
					State: corev1.ContainerState{
						Running: &corev1.ContainerStateRunning{},
					},
				},
			},
		},
	}

	t.Run("symlinked .volumes rejected by PrepareEmptyDir returns PermissionDenied", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		hostDir := filepath.Join(base, "host-secret")
		if err := os.MkdirAll(filepath.Join(hostDir, "vol1"), 0o750); err != nil {
			t.Fatalf("mkdir hostDir: %v", err)
		}
		podDir := filepath.Join(base, "var/lib/kubelet/pods/uid-1/volumes")
		emptyDirRoot := filepath.Join(podDir, "kubernetes.io~empty-dir", webhook.SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			t.Fatalf("mkdir emptyDirRoot: %v", err)
		}
		if err := os.Symlink(hostDir, filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir)); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}

		targetPath := filepath.Join(podDir, "kubernetes.io~csi/vol1/mount")
		code, err := checkGcsFuseErr(false, runningSidecarPod, targetPath)
		if err == nil {
			t.Fatal("expected error for symlinked .volumes, got nil")
		}
		if code != codes.PermissionDenied {
			t.Errorf("checkGcsFuseErr code = %v, want %v (err=%v)", code, codes.PermissionDenied, err)
		}
	})

	t.Run("symlinked error file rejected by extractErrorMsgFromGcsFuseErrorFile returns PermissionDenied", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		secretFile := filepath.Join(base, "secret")
		if err := os.WriteFile(secretFile, []byte("top-secret"), 0o600); err != nil {
			t.Fatalf("write secretFile: %v", err)
		}
		podDir := filepath.Join(base, "var/lib/kubelet/pods/uid-2/volumes")
		volDir := filepath.Join(podDir, "kubernetes.io~empty-dir", webhook.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir, "vol1")
		if err := os.MkdirAll(volDir, 0o750); err != nil {
			t.Fatalf("mkdir volDir: %v", err)
		}
		if err := os.Symlink(secretFile, filepath.Join(volDir, util.ErrorFileName)); err != nil {
			t.Fatalf("symlink error file: %v", err)
		}

		targetPath := filepath.Join(podDir, "kubernetes.io~csi/vol1/mount")
		code, err := checkGcsFuseErr(false, runningSidecarPod, targetPath)
		if err == nil {
			t.Fatal("expected error for symlinked error file, got nil")
		}
		if code != codes.PermissionDenied {
			t.Errorf("checkGcsFuseErr code = %v, want %v (err=%v)", code, codes.PermissionDenied, err)
		}
	})
}

func TestParseRequestArgumentsValidBucketName(t *testing.T) {
	t.Parallel()

	capMount := &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{},
		},
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
	}

	testCases := []struct {
		name       string
		volumeID   string
		vc         map[string]string
		wantBucket string
	}{
		{
			name:       "pv_standard_bucket",
			volumeID:   "my-bucket",
			wantBucket: "my-bucket",
		},
		{
			name:       "pv_bucket_with_colon_suffix",
			volumeID:   "my-bucket:12345",
			wantBucket: "my-bucket",
		},
		{
			name:       "pv_dynamic_mount",
			volumeID:   "_",
			wantBucket: "_",
		},
		{
			name:     "ephemeral_standard_bucket",
			volumeID: "csi-1234567890",
			vc: map[string]string{
				VolumeContextKeyEphemeral:  util.TrueStr,
				VolumeContextKeyBucketName: "my-bucket",
			},
			wantBucket: "my-bucket",
		},
		{
			name:     "ephemeral_dynamic_mount",
			volumeID: "csi-1234567890",
			vc: map[string]string{
				VolumeContextKeyEphemeral:  util.TrueStr,
				VolumeContextKeyBucketName: "_",
			},
			wantBucket: "_",
		},
		{
			name:     "pv_with_custom_endpoint_mount_option",
			volumeID: "my-bucket",
			vc: map[string]string{
				VolumeContextKeyMountOptions: "custom-endpoint=https://storage.example.com:443",
			},
			wantBucket: "my-bucket",
		},
		{
			name:     "ephemeral_with_custom_endpoint_mount_option",
			volumeID: "csi-1234567890",
			vc: map[string]string{
				VolumeContextKeyEphemeral:    util.TrueStr,
				VolumeContextKeyBucketName:   "my-bucket",
				VolumeContextKeyMountOptions: "gcs-connection:custom-endpoint:storage.fakeapis.goog:443",
			},
			wantBucket: "my-bucket",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, got, _, _, _, _, _, err := parseRequestArguments(&csi.NodePublishVolumeRequest{VolumeId: tc.volumeID, VolumeCapability: capMount, TargetPath: "/mnt/target", VolumeContext: tc.vc})
			if err != nil {
				t.Fatalf("parseRequestArguments(%q, vc=%v) unexpected error: %v", tc.volumeID, tc.vc, err)
			}
			if got != tc.wantBucket {
				t.Errorf("parseRequestArguments(%q, vc=%v) bucketName = %q, want %q", tc.volumeID, tc.vc, got, tc.wantBucket)
			}
		})
	}
}

func TestParseRequestArgumentsInvalidBucketName(t *testing.T) {
	t.Parallel()

	capMount := &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{},
		},
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
	}

	testCases := []struct {
		name     string
		volumeID string
		vc       map[string]string
	}{
		{name: "pv_empty", volumeID: ""},
		{name: "pv_colon_only", volumeID: ":suffix"},
		{name: "pv_short_flag", volumeID: "-o"},
		{name: "pv_long_flag", volumeID: "--target=/tmp"},
		{name: "pv_long_flag_with_suffix", volumeID: "--target=/tmp:12345"},
		{name: "pv_uppercase", volumeID: "My-Bucket"},
		{name: "pv_path_separator", volumeID: "bucket/sub"},
		{name: "pv_too_short", volumeID: "ab"},
		{
			name:     "ephemeral_empty_bucket",
			volumeID: "csi-1234567890",
			vc: map[string]string{
				VolumeContextKeyEphemeral: util.TrueStr,
			},
		},
		{
			name:     "ephemeral_short_flag",
			volumeID: "csi-1234567890",
			vc: map[string]string{
				VolumeContextKeyEphemeral:  util.TrueStr,
				VolumeContextKeyBucketName: "-o",
			},
		},
		{
			name:     "ephemeral_long_flag",
			volumeID: "csi-1234567890",
			vc: map[string]string{
				VolumeContextKeyEphemeral:  util.TrueStr,
				VolumeContextKeyBucketName: "--key-file=/tmp/key",
			},
		},
		{
			name:     "ephemeral_uppercase",
			volumeID: "csi-1234567890",
			vc: map[string]string{
				VolumeContextKeyEphemeral:  util.TrueStr,
				VolumeContextKeyBucketName: "MyBucket",
			},
		},
		{
			name:     "ephemeral_path_separator",
			volumeID: "csi-1234567890",
			vc: map[string]string{
				VolumeContextKeyEphemeral:  util.TrueStr,
				VolumeContextKeyBucketName: "bucket/sub",
			},
		},
		{
			name:     "ephemeral_colon_suffix",
			volumeID: "csi-1234567890",
			vc: map[string]string{
				VolumeContextKeyEphemeral:  util.TrueStr,
				VolumeContextKeyBucketName: "my-bucket:suffix",
			},
		},
		{
			name:     "ephemeral_underscore_prefix",
			volumeID: "csi-1234567890",
			vc: map[string]string{
				VolumeContextKeyEphemeral:  util.TrueStr,
				VolumeContextKeyBucketName: "_foo",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, got, _, _, _, _, _, err := parseRequestArguments(&csi.NodePublishVolumeRequest{VolumeId: tc.volumeID, VolumeCapability: capMount, TargetPath: "/mnt/target", VolumeContext: tc.vc}); err == nil {
				t.Errorf("parseRequestArguments(%q, vc=%v) = %q, nil; want non-nil error", tc.volumeID, tc.vc, got)
			}
		})
	}
}
