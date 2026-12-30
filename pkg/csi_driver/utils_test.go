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
	"reflect"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/clientset"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
)

const (
	TraceStr = "trace"
)

func TestExtractErrorFromGcsFuseErrorFile(t *testing.T) {
	t.Parallel()
	t.Run("modifies error code to be returned for slo parsing", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name                string
			errorMessage        []byte
			expectedCode        codes.Code
			expectedErrorSubstr string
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
				name:         "invalid argument flag error",
				errorMessage: []byte(`Error: invalid argument "trve" for "--file-cache-cache-file-for-range-read" flag: strconv.ParseBool: parsing "trve": invalid syntax`),
				expectedCode: codes.InvalidArgument,
			},
			{
				name:         "invalid config error",
				errorMessage: []byte("Error: invalid config: error parsing parallel download config: file cache should be enabled for parallel download support"),
				expectedCode: codes.InvalidArgument,
			},
			{
				name:         "unknown config key error",
				errorMessage: []byte("Error: error while unmarshalling config: decoding failed due to the following error(s):\n\n'cfg.Config' has invalid keys: unknown-key"),
				expectedCode: codes.InvalidArgument,
			},
			{
				name:         "config unmarshalling type error",
				errorMessage: []byte("Error: error while unmarshalling config: decoding failed due to the following error(s):\n\n'file-cache.max-size-mb' expected type 'int64', got unconvertible type 'string'"),
				expectedCode: codes.InvalidArgument,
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
			{
				name:                "sidecar bucket access checked error bucket does not exist",
				errorMessage:        []byte(fmt.Sprintf("%v: bucket doesn't exist", util.SidecarBucketAccessCheckErrorPrefix)),
				expectedCode:        codes.NotFound,
				expectedErrorSubstr: fmt.Sprintf("%s", util.SidecarBucketAccessCheckErrorPrefix),
			},
			{
				name:                "sidecar bucket access checked error invalid bucket",
				errorMessage:        []byte(fmt.Sprintf("%v: bucket doesn't exist", util.SidecarBucketAccessCheckErrorPrefix)),
				expectedCode:        codes.NotFound,
				expectedErrorSubstr: fmt.Sprintf("%s", util.SidecarBucketAccessCheckErrorPrefix),
			},
			{
				name:                "sidecar bucket access checked permission denied",
				errorMessage:        []byte(fmt.Sprintf("%v: not have storage.objects.list access", util.SidecarBucketAccessCheckErrorPrefix)),
				expectedCode:        codes.PermissionDenied,
				expectedErrorSubstr: fmt.Sprintf("%s", util.SidecarBucketAccessCheckErrorPrefix),
			},
			{
				name:                "sidecar bucket access checked unauthorized access",
				errorMessage:        []byte(fmt.Sprintf("%v: %v", util.SidecarBucketAccessCheckErrorPrefix, util.StorageServiceErrorStr)),
				expectedCode:        codes.Unauthenticated,
				expectedErrorSubstr: fmt.Sprintf("%s", util.SidecarBucketAccessCheckErrorPrefix),
			},
		}

		for _, tc := range testCases {
			t.Logf("test case: %s", tc.name)
			actualCode, err := extractErrorFromGcsFuseErrorFile(tc.errorMessage)
			if actualCode != tc.expectedCode {
				t.Errorf("Got value %v, but expected %v", actualCode, tc.expectedCode)
			}
			if err == nil {
				if tc.expectedErrorSubstr != "" {
					t.Errorf("Got nil error, but expected error with prefix %q", tc.expectedErrorSubstr)
				}
				continue
			}
			if tc.expectedErrorSubstr != "" && !strings.Contains(err.Error(), tc.expectedErrorSubstr) {
				t.Errorf("Got value %v, but expected %v", err, tc.expectedErrorSubstr)
			}
		}
	})
}
func TestJoinMountOptions(t *testing.T) {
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
		{
			name:            "should add new local socket",
			existingOptions: []string{},
			newOptions:      []string{"experimental-local-socket-address=128.0.0.1"},
			expectedOptions: []string{"experimental-local-socket-address=128.0.0.1"},
		},
		{
			name:            "should keep existing local socket",
			existingOptions: []string{"experimental-local-socket-address=128.0.0.1"},
			newOptions:      []string{"experimental-local-socket-address=144.2.2.0"},
			expectedOptions: []string{"experimental-local-socket-address=128.0.0.1"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			output := joinMountOptions(tc.existingOptions, tc.newOptions)

			less := func(a, b string) bool { return a > b }
			if diff := cmp.Diff(output, tc.expectedOptions, cmpopts.SortSlices(less)); diff != "" {
				t.Errorf("unexpected options args (-got, +want)\n%s", diff)
			}
		})
	}
}

func TestJoinMountOptionsSorting(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name            string
		existingOptions []string
		newOptions      []string
		expectedOptions []string
	}{
		{
			name:            "should sort enable-sidecar-bucket-access-check=true and false to false, true (first-wins false override)",
			existingOptions: []string{"enable-sidecar-bucket-access-check=true"},
			newOptions:      []string{"enable-sidecar-bucket-access-check=false"},
			expectedOptions: []string{"enable-sidecar-bucket-access-check=false", "enable-sidecar-bucket-access-check=true"},
		},
		{
			name:            "should sort enable-sidecar-bucket-access-check=false and true to false, true",
			existingOptions: []string{"enable-sidecar-bucket-access-check=false"},
			newOptions:      []string{"enable-sidecar-bucket-access-check=true"},
			expectedOptions: []string{"enable-sidecar-bucket-access-check=false", "enable-sidecar-bucket-access-check=true"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			output := joinMountOptions(tc.existingOptions, tc.newOptions)
			// Assert exact ordering of the returned slice without sorting it in comparison
			if !reflect.DeepEqual(output, tc.expectedOptions) {
				t.Errorf("unexpected options sorting: got %+v, expected %+v", output, tc.expectedOptions)
			}
		})
	}
}

func TestIsSidecarVersionSupportedForGivenFeature(t *testing.T) {
	t.Parallel()
	t.Run("checking if sidecar version is supported for given version and feature", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name                       string
			imageName                  string
			expectedSupported          bool
			minFeatureVersionSupported string
		}{
			{
				name:                       "should return true for supported sidecar version (managed driver image) for flag defaulting",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.99.0-gke.2@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: MachineTypeAutoConfigSidecarMinVersion,
			},
			{
				name:                       "should return true for supported sidecar version in staging gcr for flag defaulting",
				imageName:                  "gcr.io/gke-release-staging/gcs-fuse-csi-driver-sidecar-mounter:v1.99.0-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: MachineTypeAutoConfigSidecarMinVersion,
			},
			{
				name:                       "should return true for supported sidecar version (non-managed driver image) for flag defaulting",
				imageName:                  "gcr.io/prow-gob-internal-boskos-447/gcs-fuse-csi-driver/gcs-fuse-csi-driver-sidecar-mounter:v1.15.1-gke.0-14-gf752039e_linux_amd64@sha:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: MachineTypeAutoConfigSidecarMinVersion,
			},
			{
				name:                       "should return false for unsupported sidecar version for flag defaulting",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.14.0-gke.1@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: MachineTypeAutoConfigSidecarMinVersion,
			},
			{
				name:                       "should return false for private sidecar for flag defaulting",
				imageName:                  "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.12.2-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: MachineTypeAutoConfigSidecarMinVersion,
			},
			{
				name:                       "sidecar bucket access check - should return false for unsupported sidecar version",
				imageName:                  "gcr.io/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.7.1-gke.3@sha256:380bd2a716b936d9469d09e3a83baf22dddca1586a04a0060d7006ea78930cac",
				expectedSupported:          false,
				minFeatureVersionSupported: SidecarBucketAccessCheckMinVersion,
			},
			{
				name:                       "sidecar bucket access check - should return false for private sidecar",
				imageName:                  "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.12.2-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: SidecarBucketAccessCheckMinVersion,
			},
			{
				name:                       "sidecar bucket access check - should return true for supported sidecar version (managed driver image)",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.23.7-gke.2@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: SidecarCloudProfilerMinVersion,
			},
			{
				name:                       "cloud profiler - should return false for unsupported sidecar version",
				imageName:                  "gcr.io/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.7.1-gke.3@sha256:380bd2a716b936d9469d09e3a83baf22dddca1586a04a0060d7006ea78930cac",
				expectedSupported:          false,
				minFeatureVersionSupported: SidecarCloudProfilerMinVersion,
			},
			{
				name:                       "cloud profiler - should return false for private sidecar",
				imageName:                  "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.20.2-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: SidecarCloudProfilerMinVersion,
			},
			{
				name:                       "cloud profiler - should return true for supported sidecar version (managed driver image)",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.99.0-gke.2@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: SidecarCloudProfilerMinVersion,
			},
			{
				name:                       "Token server - should return true for supported sidecar version",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.18.3-gke.2@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: TokenServerSidecarMinVersion,
			},
			{
				name:                       "Token server - should return true for supported sidecar version with container registry gke.gcr.io",
				imageName:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.18.3-gke.2@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: TokenServerSidecarMinVersion,
			},
			{
				name:                       "Token server - false for unsupported registry host suffix gke.gcr.io",
				imageName:                  "random-gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.18.3-gke.2@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: TokenServerSidecarMinVersion,
			},
			{
				name:                       "Token server - false for gke.gcr.io in image path",
				imageName:                  "randomhost.gcr.io/gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.18.3-gke.2@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: TokenServerSidecarMinVersion,
			},
			{
				name:                       "Token server - should return true for supported sidecar version in staging gcr",
				imageName:                  "gcr.io/gke-release-staging/gcs-fuse-csi-driver-sidecar-mounter:v1.17.2-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: TokenServerSidecarMinVersion,
			},
			{
				name:                       "Token server - should return false for unsupported sidecar version",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.16.7-gke.1@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: TokenServerSidecarMinVersion,
			},
			{
				name:                       "Token server - should return false for private sidecar",
				imageName:                  "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.17.2-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: TokenServerSidecarMinVersion,
			},
			{
				name:                       "GKE GCSFuse Profiles Internal - should return true for supported sidecar version",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.19.3-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: GCSFuseProfilesMinVersion,
			},
			{
				name:                       "GKE GCSFuse Profiles Internal - should return true for supported sidecar version with container registry gke.gcr.io",
				imageName:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.19.3-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: GCSFuseProfilesMinVersion,
			},
			{
				name:                       "GKE GCSFuse Profiles Internal - false for unsupported registry host suffix gke.gcr.io",
				imageName:                  "random-gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.19.3-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: GCSFuseProfilesMinVersion,
			},
			{
				name:                       "GKE GCSFuse Profiles Internal - false for gke.gcr.io in image path",
				imageName:                  "randomhost.gcr.io/gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.19.3-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: GCSFuseProfilesMinVersion,
			},
			{
				name:                       "GKE GCSFuse Profiles Internal - should return true for supported sidecar version in staging gcr",
				imageName:                  "gcr.io/gke-release-staging/gcs-fuse-csi-driver-sidecar-mounter:v1.19.3-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: GCSFuseProfilesMinVersion,
			},
			{
				name:                       "GKE GCSFuse Profiles Internal - should return false for unsupported sidecar version",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.19.2-gke.1@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: GCSFuseProfilesMinVersion,
			},
			{
				name:                       "GKE GCSFuse Profiles Internal - should return false for private sidecar",
				imageName:                  "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.19.3-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: GCSFuseProfilesMinVersion,
			},
			{
				name:                       "GCSFuse Kernel Params - should return true for supported sidecar version",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.22.0-gke.2@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "GCSFuse Kernel Params - should return true for supported sidecar version with container registry gke.gcr.io",
				imageName:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.22.0-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "GCSFuse Kernel Params - false for unsupported registry host suffix gke.gcr.io",
				imageName:                  "random-gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.22.0-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "GCSFuse Kernel Params - false for gke.gcr.io in image path",
				imageName:                  "randomhost.gcr.io/gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.22.0-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "GCSFuse Kernel Params - should return true for supported sidecar version in staging gcr",
				imageName:                  "gcr.io/gke-release-staging/gcs-fuse-csi-driver-sidecar-mounter:v1.22.0-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "GCSFuse Kernel Params - should return false for unsupported sidecar version",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.21.0-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "GCSFuse Kernel Params - should return false for private sidecar",
				imageName:                  "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.22.0-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "storage-endpoint-internal - should return true for supported sidecar version",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.23.14-gke.2@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: StorageEndpointInternalMinVersion,
			},
			{
				name:                       "storage-endpoint-internal - should return true for supported sidecar version with container registry gke.gcr.io",
				imageName:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.23.14-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: StorageEndpointInternalMinVersion,
			},
			{
				name:                       "storage-endpoint-internal - false for unsupported registry host suffix gke.gcr.io",
				imageName:                  "random-gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.23.14-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: StorageEndpointInternalMinVersion,
			},
			{
				name:                       "storage-endpoint-internal - false for gke.gcr.io in image path",
				imageName:                  "randomhost.gcr.io/gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.23.14-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: StorageEndpointInternalMinVersion,
			},
			{
				name:                       "storage-endpoint-internal - should return true for supported sidecar version in staging gcr",
				imageName:                  "gcr.io/gke-release-staging/gcs-fuse-csi-driver-sidecar-mounter:v1.23.14-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: StorageEndpointInternalMinVersion,
			},
			{
				name:                       "storage-endpoint-internal - should return false for unsupported sidecar version",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.23.13-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: StorageEndpointInternalMinVersion,
			},
			{
				name:                       "storage-endpoint-internal - should return false for private sidecar",
				imageName:                  "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.23.14-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: StorageEndpointInternalMinVersion,
			},
			{
				name:                       "enable-grpc-by-default - should return true for supported sidecar version in staging gcr",
				imageName:                  "gcr.io/gke-release-staging/gcs-fuse-csi-driver-sidecar-mounter:v1000.0.0-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: SidecarGrpcByDefaultMinVersion,
			},
			{
				name:                       "enable-grpc-by-default - should return false for unsupported sidecar version",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.24.0-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: SidecarGrpcByDefaultMinVersion,
			},
			{
				name:                       "enable-grpc-by-default - should return false for private sidecar",
				imageName:                  "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1000.0.0-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: SidecarGrpcByDefaultMinVersion,
			},
			{
				name:                       "customer tag - should return true for supported sidecar version with customer name in tag",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.22.29-customer-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "customer tag - should return true when major.minor.patch equals min version and customer name is lexically before gke",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.22.0-customera-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "customer tag - should return true for supported sidecar version with container registry gke.gcr.io",
				imageName:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.22.29-customer-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "customer tag - should return true for supported sidecar version in staging gcr",
				imageName:                  "gcr.io/gke-release-staging/gcs-fuse-csi-driver-sidecar-mounter:v1.22.29-customer-gke.0@sha256:abcd",
				expectedSupported:          true,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "customer tag - should return false for unsupported sidecar version with customer name in tag",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.21.0-customer-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "customer tag - should return false when gke patch is lower even if customer name is lexically after gke",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.22.0-customerz-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: "v1.22.0-gke.1",
			},
			{
				name:                       "customer tag - should return false for private sidecar with customer name in tag",
				imageName:                  "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.22.29-customer-gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
			{
				name:                       "customer tag - should return false for malformed tag with empty customer name",
				imageName:                  "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.22.29--gke.0@sha256:abcd",
				expectedSupported:          false,
				minFeatureVersionSupported: GCSFuseKernelParamsMinVersion,
			},
		}
		for _, tc := range testCases {
			t.Logf("test case: %s", tc.name)
			actual := util.IsSidecarVersionSupportedForGivenFeature(tc.imageName, tc.minFeatureVersionSupported, false)
			if actual != tc.expectedSupported {
				t.Errorf("Got supported %v, but expected %v", actual, tc.expectedSupported)
			}
		}
	})
}

func TestIsStrictManagedSidecarImage(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name      string
		imageName string
		want      bool
	}{
		{
			name:      "official regional GCR - should return true",
			imageName: "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.23.0-gke.1",
			want:      true,
		},
		{
			name:      "official strict staging GCR - should return true",
			imageName: "gcr.io/gke-release-staging/gcs-fuse-csi-driver-sidecar-mounter:v1.23.0-gke.1",
			want:      true,
		},
		{
			name:      "official strict regional docker pkg dev - should return true",
			imageName: "us-central1-docker.pkg.dev/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.23.0-gke.1",
			want:      true,
		},
		{
			name:      "official strict regional docker pkg dev staging - should return true",
			imageName: "us-central1-docker.pkg.dev/gke-release-staging/gcs-fuse-csi-driver-sidecar-mounter:v1.23.0-gke.1",
			want:      true,
		},
		{
			name:      "official gke.gcr.io host - should return true",
			imageName: "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.23.0-gke.1",
			want:      true,
		},
		{
			name:      "malicious suffix bypass AR - should return false",
			imageName: "docker.io/attacker/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.23.0-gke.1",
			want:      false,
		},
		{
			name:      "malicious suffix bypass GCR - should return false",
			imageName: "docker.io/attacker/gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.23.0-gke.1",
			want:      false,
		},
		{
			name:      "customer GCR - should return false",
			imageName: "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.23.0-gke.1",
			want:      false,
		},
		{
			name:      "malicious suffix bypass AR with gcr.io in path - should return false",
			imageName: "docker.io/attacker/something.gcr.io/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.23.0-gke.1",
			want:      false,
		},
		{
			name:      "official regional GCR with customer name in tag - should return true",
			imageName: "us-central1-artifactregistry.gcr.io/gke-release/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.22.29-customer-gke.0",
			want:      true,
		},
		{
			name:      "official gke.gcr.io host with customer name in tag - should return true",
			imageName: "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.22.29-customer-gke.0",
			want:      true,
		},
		{
			name:      "customer GCR with customer name in tag - should return false",
			imageName: "customer.gcr.io/dir/gcs-fuse-csi-driver-sidecar-mounter:v1.22.29-customer-gke.0",
			want:      false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := util.IsStrictManagedSidecarImage(tc.imageName)
			if got != tc.want {
				t.Errorf("IsStrictManagedSidecarImage(%q) = %v; want %v", tc.imageName, got, tc.want)
			}
		})
	}
}

func TestParseVolumeAttributes(t *testing.T) {
	testCases := []struct {
		name                                  string
		volumeContext                         map[string]string
		expectedMountOptions                  []string
		expectedSkipBucketAccessCheck         bool
		expectedDisableMetricsCollection      bool
		expectedOptInHostNetworkKSA           bool
		expectedIdentityProvider              string
		expectedErr                           bool
		expectedEnableCloudProfilerForSidecar bool
		expectedDisableHWGRO                  bool
		expectMultiNICIndex                   bool
		expectedMultiNICIndex                 int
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
		{
			name:                                  "value set to true for VolumeContextEnableCloudProfilerForSidecar",
			volumeContext:                         map[string]string{VolumeContextEnableCloudProfilerForSidecar: util.TrueStr},
			expectedMountOptions:                  []string{},
			expectedEnableCloudProfilerForSidecar: true,
		},
		{
			name:                 "value set to true for VolumeContextKeyDisableHWGRO",
			volumeContext:        map[string]string{VolumeContextKeyDisableHWGRO: util.TrueStr},
			expectedMountOptions: []string{},
			expectedDisableHWGRO: true,
		},
		{
			name:                 "case-insensitive key for VolumeContextKeyDisableHWGRO",
			volumeContext:        map[string]string{"disableHwGro": util.TrueStr},
			expectedMountOptions: []string{},
			expectedDisableHWGRO: true,
		},
		{
			name:                 "value set to false for VolumeContextKeyDisableHWGRO",
			volumeContext:        map[string]string{VolumeContextKeyDisableHWGRO: util.FalseStr},
			expectedMountOptions: []string{},
			expectedDisableHWGRO: false,
		},
		{
			name:          "unexpected value for VolumeContextKeyDisableHWGRO",
			volumeContext: map[string]string{VolumeContextKeyDisableHWGRO: "blah"},
			expectedErr:   true,
		},
		{
			name:                     "value set to true for VolumeContextKeyIdentityProvider",
			volumeContext:            map[string]string{VolumeContextKeyIdentityProvider: "some-string"},
			expectedErr:              false,
			expectedMountOptions:     []string{},
			expectedIdentityProvider: "some-string",
		},
		{
			name:                  "value set for VolumeContextKeyMultiNICIndex",
			volumeContext:         map[string]string{VolumeContextKeyMultiNICIndex: "1"},
			expectedErr:           false,
			expectedMountOptions:  []string{},
			expectMultiNICIndex:   true,
			expectedMultiNICIndex: 1,
		},
		{
			name:          "non-integrer value set for VolumeContextKeyMultiNICIndex",
			volumeContext: map[string]string{VolumeContextKeyMultiNICIndex: "foo"},
			expectedErr:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args, err := parseVolumeAttributes([]string{}, tc.volumeContext)
			if (err != nil) != tc.expectedErr {
				t.Errorf("Got error %v, but expected error %v", err, tc.expectedErr)
			}

			if tc.expectedErr {
				return
			}
			if tc.expectedSkipBucketAccessCheck != args.skipCSIBucketAccessCheck {
				t.Errorf("Got skipBucketAccessCheck %v, but expected %v", args.skipCSIBucketAccessCheck, tc.expectedSkipBucketAccessCheck)
			}
			if tc.expectedDisableMetricsCollection != args.disableMetricsCollection {
				t.Errorf("Got disableMetricsCollection %v, but expected %v", args.disableMetricsCollection, tc.expectedDisableMetricsCollection)
			}
			if tc.expectedEnableCloudProfilerForSidecar != args.enableCloudProfilerForSidecar {
				t.Errorf("Got enableCloudProfilerForSidecar %v, but expected %v", args.enableCloudProfilerForSidecar, tc.expectedEnableCloudProfilerForSidecar)
			}
			if tc.expectedDisableHWGRO != args.disableHWGRO {
				t.Errorf("Got disableHWGRO %v, but expected %v", args.disableHWGRO, tc.expectedDisableHWGRO)
			}

			less := func(a, b string) bool { return a > b }
			if diff := cmp.Diff(args.fuseMountOptions, tc.expectedMountOptions, cmpopts.SortSlices(less)); diff != "" {
				t.Errorf("unexpected options args (-got, +want)\n%s", diff)
			}

			if tc.expectMultiNICIndex {
				if args.multiNICIndex != tc.expectedMultiNICIndex {
					t.Errorf("Got multiNICIndex %d, expected %d", args.multiNICIndex, tc.expectedMultiNICIndex)
				}
			} else {
				if args.multiNICIndex != -1 {
					t.Errorf("Got multiNICIndex %d, expected none (-1)", args.multiNICIndex)
				}
			}
		})
	}
}

func TestRemoveDisallowedMountOptions(t *testing.T) {
	// Define test cases
	testCases := []struct {
		name            string
		mountOptions    []string
		disallowedFlags map[string]bool
		expected        []string
	}{
		{
			name:            "empty mount options, results in original mountOptions",
			mountOptions:    []string{},
			disallowedFlags: map[string]bool{"debug_fuse": true},
			expected:        []string{},
		},
		{
			name:            "nil disallowed flags, results in original mountOptions",
			mountOptions:    []string{"debug_fuse", "profile=aiml-serving"},
			disallowedFlags: nil,
			expected:        []string{"debug_fuse", "profile=aiml-serving"},
		},
		{
			name:            "no disallowed flags specified, results in original mountOptions",
			mountOptions:    []string{"debug_fuse", "profile=aiml-serving"},
			disallowedFlags: map[string]bool{"NA": true},
			expected:        []string{"debug_fuse", "profile=aiml-serving"},
		},
		{
			name:         "debug_fuse in disallowed flags, results in mountOptions stripped of debug_fuse",
			mountOptions: []string{"debug_gcs", "gid:1000", "debug_fuse"},
			disallowedFlags: map[string]bool{
				"debug_fuse": true,
			},
			expected: []string{"debug_gcs", "gid:1000"},
		},
		{
			name:         "all flags are disallowed, results in all flags stripped from mount options",
			mountOptions: []string{"debug_gcs", "profile=aiml-serving", "profile:aiml-serving"},
			disallowedFlags: map[string]bool{
				"debug_gcs": true,
				"profile":   true,
			},
			expected: []string{},
		},
		{
			name:            "no matching disallowed flags, results in noop",
			mountOptions:    []string{"uid:1001", "gid=1002"},
			disallowedFlags: map[string]bool{"debug_fuse": true},
			expected:        []string{"uid:1001", "gid=1002"},
		},
		{
			name:            "delimiter-only mount options with disallowed flags, results in mountOptions stripped of disallowed flags",
			mountOptions:    []string{"=", ":", ":=", ":::=", "debug_fuse"},
			disallowedFlags: map[string]bool{"debug_fuse": true},
			expected:        []string{"=", ":", ":=", ":::="},
		},
		{
			name:            "mixed delimiter-only and normal mount options with disallowed flags, results in mountOptions stripped of disallowed flags",
			mountOptions:    []string{"=", "uid:1001", ":", "debug_fuse", ":=", "implicit-dirs", ":::", "gid=1002"},
			disallowedFlags: map[string]bool{"debug_fuse": true},
			expected:        []string{"=", "uid:1001", ":", ":=", "implicit-dirs", ":::", "gid=1002"},
		},
	}

	// Run test cases
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := removeDisallowedMountOptions(tc.mountOptions, tc.disallowedFlags)

			if diff := cmp.Diff(actual, tc.expected); diff != "" {
				t.Errorf("test %q failed: got %v, but want %v", tc.name, actual, tc.expected)
			}
		})
	}
}

func TestGenerateDisallowedFlagsMap(t *testing.T) {
	t.Parallel()
	driver := initTestDriver(t, nil, clientset.NewFakeClientset())
	driver.config.FeatureOptions = &GCSDriverFeatureOptions{
		FeatureGCSFuseProfiles: &FeatureGCSFuseProfiles{
			EnableGcsfuseProfilesInternal: false,
			Enabled:                       false,
		},
	}
	cases := []struct {
		name                   string
		image                  string
		expectedMap            map[string]bool
		enableProfilesInternal bool
		enableProfiles         bool
		enableProfilesV2       bool
	}{
		{
			name:                   "nil sidecar image results in failed map generation",
			image:                  "",
			expectedMap:            map[string]bool{},
			enableProfilesInternal: false,
			enableProfiles:         false,
		},
		{
			name:                   "unsupported sidecar version for profiles mount option and file cache medium, should disallow both flags",
			image:                  "v1.18.0-gke.1",
			expectedMap:            map[string]bool{GCSFuseProfileFlag: true, util.FileCacheMediumConst: true},
			enableProfilesInternal: true,
			enableProfiles:         true,
		},
		{
			name:                   "enable-gcsfuse-profiles=false & enable-gcsfuse-profiles-internal=false - should disallow both flags",
			image:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.99.0-gke.0@sha256:abcd",
			expectedMap:            map[string]bool{GCSFuseProfileFlag: true, util.FileCacheMediumConst: true},
			enableProfilesInternal: false,
			enableProfiles:         false,
		},
		{
			name:                   "supported sidecar version for profiles mount option only - should disable file-cache-medium flag",
			image:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.20.0-gke.2@sha256:abcd",
			expectedMap:            map[string]bool{util.FileCacheMediumConst: true},
			enableProfilesInternal: true,
			enableProfiles:         true,
		},
		{
			name:                   "supported sidecar version for profiles and file cache medium, enable-gcsfuse-profiles-internal=false - should disable profile mount option only",
			image:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.21.0-gke.0@sha256:abcd",
			expectedMap:            map[string]bool{GCSFuseProfileFlag: true},
			enableProfilesInternal: false,
			enableProfiles:         true,
		},
		{
			name:                   "supported sidecar version for profiles and file cache medium, enable-gcsfuse-profiles=false - should disable file cache medium option only",
			image:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.21.0-gke.2@sha256:abcd",
			expectedMap:            map[string]bool{util.FileCacheMediumConst: true},
			enableProfilesInternal: true,
			enableProfiles:         false,
		},
		{
			name:                   "supported sidecar version for both profiles mount option and file cache medium - should enable both flags",
			image:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.21.0-gke.0@sha256:abcd",
			expectedMap:            map[string]bool{},
			enableProfilesInternal: true,
			enableProfiles:         true,
		},
		{
			name:                   "private sidecar with profiles V1 - should disallow both flags",
			image:                  "us-central1-docker.pkg.dev/my-project/my-repo/gcs-fuse-csi-driver-sidecar-mounter:v1.24.0-gke.0",
			expectedMap:            map[string]bool{GCSFuseProfileFlag: true, util.FileCacheMediumConst: true},
			enableProfilesInternal: true,
			enableProfiles:         true,
			enableProfilesV2:       false,
		},
		{
			name:                   "private sidecar with profiles V2 - should enable both flags",
			image:                  "us-central1-docker.pkg.dev/my-project/my-repo/gcs-fuse-csi-driver-sidecar-mounter:v1.24.0-gke.0",
			expectedMap:            map[string]bool{},
			enableProfilesInternal: true,
			enableProfiles:         true,
			enableProfilesV2:       true,
		},
		{
			name:                   "private sidecar with profiles V2 and enable-gcsfuse-profiles-internal=false - should disable profile mount option only",
			image:                  "us-central1-docker.pkg.dev/my-project/my-repo/gcs-fuse-csi-driver-sidecar-mounter:v1.24.0-gke.0",
			expectedMap:            map[string]bool{GCSFuseProfileFlag: true},
			enableProfilesInternal: false,
			enableProfiles:         true,
			enableProfilesV2:       true,
		},
		{
			name:                   "private sidecar with enable-gcsfuse-profiles=false and enable-gcsfuse-profiles-v2=true - should disallow both flags",
			image:                  "us-central1-docker.pkg.dev/my-project/my-repo/gcs-fuse-csi-driver-sidecar-mounter:v1.24.0-gke.0",
			expectedMap:            map[string]bool{GCSFuseProfileFlag: true, util.FileCacheMediumConst: true},
			enableProfilesInternal: true,
			enableProfiles:         false,
			enableProfilesV2:       true,
		},
		{
			name:                   "old managed sidecar with profiles V2 - should still disallow both flags",
			image:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.18.0-gke.0@sha256:abcd",
			expectedMap:            map[string]bool{GCSFuseProfileFlag: true, util.FileCacheMediumConst: true},
			enableProfilesInternal: true,
			enableProfiles:         true,
			enableProfilesV2:       true,
		},
		{
			name:                   "managed sidecar supporting profile only with profiles V2 - should still disallow file-cache-medium",
			image:                  "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.20.0-gke.2@sha256:abcd",
			expectedMap:            map[string]bool{util.FileCacheMediumConst: true},
			enableProfilesInternal: true,
			enableProfiles:         true,
			enableProfilesV2:       true,
		},
	}

	for _, test := range cases {
		driver.config.FeatureOptions.FeatureGCSFuseProfiles.EnableGcsfuseProfilesInternal = test.enableProfilesInternal
		driver.config.FeatureOptions.FeatureGCSFuseProfiles.Enabled = test.enableProfiles
		driver.config.FeatureOptions.FeatureGCSFuseProfiles.EnableProfilesV2 = test.enableProfilesV2
		resultMap := driver.generateDisallowedFlagsMap(test.image)
		if diff := cmp.Diff(resultMap, test.expectedMap); diff != "" {
			t.Errorf("error mismatch in test %s (-got +want):\n%s", test.name, diff)
		}
	}
}

func GotExpectedError(t *testing.T, wantErr error, gotErr error, testName string) {
	t.Helper()
	if wantErr == nil && gotErr == nil {
		return
	}
	if gotErr != nil && wantErr == nil {
		t.Errorf("%s: got error %v, want nil", testName, gotErr)
		return
	}
	if gotErr == nil && wantErr != nil {
		t.Errorf("%s: got nil, want error", testName)
		return
	}
	if gotErr.Error() != wantErr.Error() {
		t.Errorf("%s: got error message: %q, expected: %q", testName, gotErr.Error(), wantErr.Error())
	}
}

func TestTransformKeysToSet(t *testing.T) {
	tests := []struct {
		name     string
		inputMap map[string]string
		wantSet  map[string]struct{}
	}{
		{
			name:     "Basic case with multiple keys",
			inputMap: map[string]string{"key1": "valueA", "key2": "valueB", "key3": "valueC"},
			wantSet:  map[string]struct{}{"key1": {}, "key2": {}, "key3": {}},
		},
		{
			name:     "Empty input map",
			inputMap: map[string]string{},
			wantSet:  map[string]struct{}{},
		},
		{
			name:     "Map with single key",
			inputMap: map[string]string{"single": "value"},
			wantSet:  map[string]struct{}{"single": {}},
		},
		{
			name:     "Input map with empty string key",
			inputMap: map[string]string{"": "empty", "valid": "data"},
			wantSet:  map[string]struct{}{"": {}, "valid": {}},
		},
		{
			name:     "Nil input map",
			inputMap: nil,
			wantSet:  map[string]struct{}{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotSet := transformKeysToSet(tt.inputMap)

			if !reflect.DeepEqual(gotSet, tt.wantSet) {
				t.Errorf("transformKeysToSet() = %v, want %v", gotSet, tt.wantSet)
			}
		})
	}
}

func TestStorageEndpointFromUniverseDomain(t *testing.T) {
	testCases := []struct {
		name           string
		universeDomain string
		want           string
	}{
		{
			name:           "Fake domain",
			universeDomain: "fakeapis.goog",
			want:           "storage.fakeapis.goog:443",
		},
		{
			name:           "Empty domain",
			universeDomain: "",
			want:           "storage.googleapis.com:443", // Default
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := storageEndpointFromUniverseDomain(tc.universeDomain)
			if got != tc.want {
				t.Errorf("storageEndpointFromUniverseDomain(%q) = %q, want %q", tc.universeDomain, got, tc.want)
			}
		})
	}
}

func TestOverrideStorageEndpointInternal(t *testing.T) {
	t.Parallel()

	storageEndpoint := storageEndpointFromUniverseDomain("googleapis.com")

	testCases := []struct {
		name            string
		opts            []string
		expectedOptions []string
	}{
		{
			name: "should replace existing flag",
			opts: []string{
				"o=noexec",
				"storage-endpoint-internal=storage.faceapis:443",
				"rw",
			},
			expectedOptions: []string{
				"o=noexec",
				"rw",
				fmt.Sprintf("storage-endpoint-internal=%s", storageEndpoint),
			},
		},
		{
			name: "should append flag if no pre-existing flags exist",
			opts: []string{
				"o=noexec",
				"rw",
			},
			expectedOptions: []string{
				"o=noexec",
				"rw",
				fmt.Sprintf("storage-endpoint-internal=%s", storageEndpoint),
			},
		},
		{
			name: "should replace multiple flags if they co-exist",
			opts: []string{
				"storage-endpoint-internal=https://config-endpoint.com",
				"storage-endpoint-internal=https://old-config-endpoint.com",
			},
			expectedOptions: []string{
				fmt.Sprintf("storage-endpoint-internal=%s", storageEndpoint),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			output := overrideStorageEndpointInternal(tc.opts, storageEndpoint)

			if diff := cmp.Diff(output, tc.expectedOptions); diff != "" {
				t.Errorf("unexpected options slice (-got, +want)\n%s", diff)
			}
		})
	}
}

func TestGetInternalMountOptionValue(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		options  []string
		key      string
		expected string
	}{
		{
			name:     "key exists with value",
			options:  []string{"o=noexec", "enable-sidecar-bucket-access-check=true", "rw"},
			key:      "enable-sidecar-bucket-access-check",
			expected: "true",
		},
		{
			name:     "key exists without value",
			options:  []string{"o=noexec", "enable-sidecar-bucket-access-check", "rw"},
			key:      "enable-sidecar-bucket-access-check",
			expected: "",
		},
		{
			name:     "key does not exist",
			options:  []string{"o=noexec", "rw"},
			key:      "enable-sidecar-bucket-access-check",
			expected: "",
		},
		{
			name:     "empty options list",
			options:  []string{},
			key:      "enable-sidecar-bucket-access-check",
			expected: "",
		},
		{
			name:     "multiple occurrences - returns last one",
			options:  []string{"enable-sidecar-bucket-access-check=true", "enable-sidecar-bucket-access-check=false"},
			key:      "enable-sidecar-bucket-access-check",
			expected: "false",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := getInternalMountOptionValue(tc.options, tc.key)
			if got != tc.expected {
				t.Errorf("getInternalMountOptionValue(%v, %q) = %q; want %q", tc.options, tc.key, got, tc.expected)
			}
		})
	}
}

func TestWriteDriverFlagsFile(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		flagMap map[string]string
	}{
		{
			name: "valid flags",
			flagMap: map[string]string{
				"machine-type":       "n1-standard-1",
				"disable-autoconfig": "false",
			},
		},
		{
			name:    "empty flag map",
			flagMap: map[string]string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmpDir := t.TempDir()

			err := writeDriverFlagsFile(tc.flagMap, tmpDir)
			if err != nil {
				t.Fatalf("writeDriverFlagsFile failed: %v", err)
			}

			filePath := filepath.Join(tmpDir, FlagFileForDefaultingPath)
			content, err := os.ReadFile(filePath)
			if err != nil {
				t.Fatalf("failed to read flag file: %v", err)
			}

			parsed := ParseFlagMapFromFlagFile(string(content))
			if len(tc.flagMap) == 0 {
				if len(parsed) != 0 {
					t.Errorf("parsed flags %v, want empty map", parsed)
				}
			} else if !reflect.DeepEqual(parsed, tc.flagMap) {
				t.Errorf("parsed flags %v, want %v", parsed, tc.flagMap)
			}
		})
	}
}

func TestParseFlagMapFromFlagFile(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		content  string
		expected map[string]string
	}{
		{
			name:     "empty content",
			content:  "",
			expected: map[string]string{},
		},
		{
			name:    "valid key value pairs",
			content: "machine-type:n1-standard-1\ndisable-autoconfig:false\n",
			expected: map[string]string{
				"machine-type":       "n1-standard-1",
				"disable-autoconfig": "false",
			},
		},
		{
			name:    "malformed lines without colon",
			content: "machine-type:n1-standard-1\nmalformed_line_no_colon\ndisable-autoconfig:false\n",
			expected: map[string]string{
				"machine-type":       "n1-standard-1",
				"disable-autoconfig": "false",
			},
		},
		{
			name:    "value contains colon",
			content: "custom-flag:value:with:colons\n",
			expected: map[string]string{
				"custom-flag": "value:with:colons",
			},
		},
		{
			name:     "empty key skipped",
			content:  ":value_without_key\n",
			expected: map[string]string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ParseFlagMapFromFlagFile(tc.content)
			if !reflect.DeepEqual(got, tc.expected) {
				t.Errorf("ParseFlagMapFromFlagFile(%q) = %v, want %v", tc.content, got, tc.expected)
			}
		})
	}
}

func TestCheckContainerStatusErr(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name         string
		cs           *corev1.ContainerStatus
		expectedCode codes.Code
		expectErr    bool
		expectedErr  string
	}{
		{
			name:         "nil container status - should return Internal error",
			cs:           nil,
			expectedCode: codes.Internal,
			expectErr:    true,
			expectedErr:  "container status is nil",
		},
		{
			name: "running container - should return OK",
			cs: &corev1.ContainerStatus{
				Name: "gke-gcsfuse-sidecar",
				State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{},
				},
			},
			expectedCode: codes.OK,
			expectErr:    false,
		},
		{
			name: "terminated with exit code 0 - should return OK",
			cs: &corev1.ContainerStatus{
				Name: "gke-gcsfuse-sidecar",
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 0,
					},
				},
			},
			expectedCode: codes.OK,
			expectErr:    false,
		},
		{
			name: "terminated with OOMKilled - should return ResourceExhausted",
			cs: &corev1.ContainerStatus{
				Name: "gke-gcsfuse-sidecar",
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 137,
						Reason:   "OOMKilled",
					},
				},
			},
			expectedCode: codes.ResourceExhausted,
			expectErr:    true,
			expectedErr:  `the "gke-gcsfuse-sidecar" container terminated due to OOMKilled, exit code: 137`,
		},
		{
			name: "terminated with exit code 137 - should return ResourceExhausted",
			cs: &corev1.ContainerStatus{
				Name: "gcsfusecsi-mount-test",
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 137,
						Reason:   "Error",
					},
				},
			},
			expectedCode: codes.ResourceExhausted,
			expectErr:    true,
			expectedErr:  `the "gcsfusecsi-mount-test" container terminated due to Error, exit code: 137`,
		},
		{
			name: "terminated with non-zero exit code - should return Internal",
			cs: &corev1.ContainerStatus{
				Name: "gke-gcsfuse-sidecar",
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Reason:   "Error",
					},
				},
			},
			expectedCode: codes.Internal,
			expectErr:    true,
			expectedErr:  `the "gke-gcsfuse-sidecar" container terminated due to Error, exit code: 1`,
		},
		{
			name: "restarted container with OOM in LastTerminationState - should return ResourceExhausted",
			cs: &corev1.ContainerStatus{
				Name:         "gke-gcsfuse-sidecar",
				RestartCount: 1,
				LastTerminationState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 137,
						Reason:   "OOMKilled",
					},
				},
			},
			expectedCode: codes.ResourceExhausted,
			expectErr:    true,
			expectedErr:  `the "gke-gcsfuse-sidecar" container terminated due to OOMKilled, exit code: 137`,
		},
		{
			name: "restarted container with non-zero exit in LastTerminationState - should return Internal",
			cs: &corev1.ContainerStatus{
				Name:         "gcsfusecsi-mount-test",
				RestartCount: 1,
				LastTerminationState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 2,
						Reason:   "Error",
					},
				},
			},
			expectedCode: codes.Internal,
			expectErr:    true,
			expectedErr:  `the "gcsfusecsi-mount-test" container terminated due to Error, exit code: 2`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, err := checkContainerStatusErr(tc.cs)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if code != tc.expectedCode {
					t.Errorf("expected code %v, got %v", tc.expectedCode, code)
				}
				if tc.expectedErr != "" && err.Error() != tc.expectedErr {
					t.Errorf("expected error %q, got %q", tc.expectedErr, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				if code != tc.expectedCode {
					t.Errorf("expected code %v, got %v", tc.expectedCode, code)
				}
			}
		})
	}
}

func TestGetMounterPodContainerStatus(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name         string
		pod          *corev1.Pod
		expectErr    bool
		expectedName string
	}{
		{
			name:      "nil pod - should return error",
			pod:       nil,
			expectErr: true,
		},
		{
			name: "pod with no container statuses - should return error",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{},
			},
			expectErr: true,
		},
		{
			name: "pod with sidecar container only - should return error",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: "gke-gcsfuse-sidecar"},
					},
				},
			},
			expectErr: true,
		},
		{
			name: "pod with exact mounter container name - should succeed",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: util.MounterPodNamePrefix},
					},
				},
			},
			expectErr:    false,
			expectedName: util.MounterPodNamePrefix,
		},
		{
			name: "pod with prefixed mounter container name - should succeed",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: util.MounterPodNamePrefix + "-12345"},
					},
				},
			},
			expectErr:    false,
			expectedName: util.MounterPodNamePrefix + "-12345",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cs, err := getMounterPodContainerStatus(tc.pod)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
			} else {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				if cs.Name != tc.expectedName {
					t.Errorf("expected container name %q, got %q", tc.expectedName, cs.Name)
				}
			}
		})
	}
}

func TestGetSidecarContainerStatus(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name            string
		isInitContainer bool
		pod             *corev1.Pod
		expectErr       bool
		expectedName    string
	}{
		{
			name:            "nil pod - should return error",
			isInitContainer: false,
			pod:             nil,
			expectErr:       true,
		},
		{
			name:            "pod with no container statuses - should return error",
			isInitContainer: false,
			pod: &corev1.Pod{
				Status: corev1.PodStatus{},
			},
			expectErr: true,
		},
		{
			name:            "regular sidecar container found - should succeed",
			isInitContainer: false,
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: webhook.GcsFuseSidecarName},
					},
				},
			},
			expectErr:    false,
			expectedName: webhook.GcsFuseSidecarName,
		},
		{
			name:            "init sidecar container found - should succeed",
			isInitContainer: true,
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: webhook.GcsFuseSidecarName},
					},
				},
			},
			expectErr:    false,
			expectedName: webhook.GcsFuseSidecarName,
		},
		{
			name:            "init sidecar requested but only regular exists - should return error",
			isInitContainer: true,
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{Name: webhook.GcsFuseSidecarName},
					},
				},
			},
			expectErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cs, err := getSidecarContainerStatus(tc.isInitContainer, tc.pod)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
			} else {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				if cs.Name != tc.expectedName {
					t.Errorf("expected container name %q, got %q", tc.expectedName, cs.Name)
				}
			}
		})
	}
}

func TestOnlyDirPrefix(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name string
		opts []string
		want string
	}{
		{name: "empty mount options - should return empty prefix", want: ""},
		{name: "equals syntax - should append trailing slash", opts: []string{"only-dir=team-a"}, want: "team-a/"},
		{name: "colon syntax with slashes - should trim and append trailing slash", opts: []string{"only-dir:/team-a/sub/"}, want: "team-a/sub/"},
		{name: "equals syntax with colon in value - should preserve colon", opts: []string{"only-dir=team:a/sub"}, want: "team:a/sub/"},
		{name: "cli and config both set - should prefer cli flag", opts: []string{"only-dir=cli-dir", "only-dir:cfg-dir"}, want: "cli-dir/"},
		{name: "comma in directory name - should preserve comma", opts: []string{"only-dir=dataset,v2/train"}, want: "dataset,v2/train/"},
		{name: "unclean relative path - should clean path", opts: []string{"only-dir=./a//b/../c"}, want: "a/c/"},
		{name: "root slash only - should return empty prefix", opts: []string{"only-dir=/"}, want: ""},
		{name: "empty value - should return empty prefix", opts: []string{"only-dir="}, want: ""},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := onlyDirPrefix(tc.opts); got != tc.want {
				t.Errorf("onlyDirPrefix(%v) = %q, want %q", tc.opts, got, tc.want)
			}
		})
	}
}

func TestIsAnonymousAccess(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name string
		opts []string
		want bool
	}{
		{name: "empty mount options - should return false", want: false},
		{name: "bare flag - should return true", opts: []string{"anonymous-access"}, want: true},
		{name: "flag true - should return true", opts: []string{"anonymous-access=true"}, want: true},
		{name: "flag false - should return false", opts: []string{"anonymous-access=false"}, want: false},
		{name: "config true - should return true", opts: []string{"gcs-auth:anonymous-access:true"}, want: true},
		{name: "config false - should return false", opts: []string{"gcs-auth:anonymous-access:false"}, want: false},
		{name: "cli and config both set - should prefer cli flag", opts: []string{"anonymous-access=false", "gcs-auth:anonymous-access:true"}, want: false},
		{name: "comma inside only-dir value - should not treat as anonymous-access", opts: []string{"only-dir=dir,anonymous-access"}, want: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isAnonymousAccess(tc.opts); got != tc.want {
				t.Errorf("isAnonymousAccess(%v) = %v, want %v", tc.opts, got, tc.want)
			}
		})
	}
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

		emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods/uid/volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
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
		volDir := filepath.Join(base, "var/lib/kubelet/pods/uid/volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir, "vhvol")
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
		volDir := filepath.Join(base, "var/lib/kubelet/pods/uid/volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir, "vhvol")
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

func TestWriteDriverFlagsFileSymlinkBypass(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	hostVictim := filepath.Join(base, "host-etc")
	if err := os.MkdirAll(hostVictim, 0o750); err != nil {
		t.Fatalf("mkdir hostVictim: %v", err)
	}
	emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods/uid/volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
	if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
		t.Fatalf("mkdir emptyDirRoot: %v", err)
	}
	volumesLink := filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir)
	if err := os.Symlink(hostVictim, volumesLink); err != nil {
		t.Fatalf("symlink .volumes: %v", err)
	}

	err := writeDriverFlagsFile(map[string]string{"machine-type": "n2-standard-4"}, volumesLink)
	if err == nil || !util.IsSymlinkError(err) {
		t.Fatalf("expected symlink error from writeDriverFlagsFile, got: %v", err)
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
		emptyDirRoot := filepath.Join(podDir, "kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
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
		volDir := filepath.Join(podDir, "kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir, "vol1")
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

func TestCheckMounterPodErrorFileSymlinkReturnsPermissionDenied(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	secretFile := filepath.Join(base, "secret")
	if err := os.WriteFile(secretFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("write secretFile: %v", err)
	}
	emptyDir := filepath.Join(base, "var/lib/kubelet/pods/uid-3/volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
	if err := os.MkdirAll(emptyDir, 0o750); err != nil {
		t.Fatalf("mkdir emptyDir: %v", err)
	}
	if err := os.Symlink(secretFile, filepath.Join(emptyDir, util.ErrorFileName)); err != nil {
		t.Fatalf("symlink error file: %v", err)
	}

	code, err := checkMounterPodErrorFile(emptyDir)
	if err == nil {
		t.Fatal("expected error for symlinked mounter error file, got nil")
	}
	if code != codes.PermissionDenied {
		t.Errorf("checkMounterPodErrorFile code = %v, want %v (err=%v)", code, codes.PermissionDenied, err)
	}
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
			got, err := parseRequestArguments(tc.volumeID, false, capMount, tc.vc)
			if err != nil {
				t.Fatalf("parseRequestArguments(%q, vc=%v) unexpected error: %v", tc.volumeID, tc.vc, err)
			}
			if got.bucketName != tc.wantBucket {
				t.Errorf("parseRequestArguments(%q, vc=%v).bucketName = %q, want %q", tc.volumeID, tc.vc, got.bucketName, tc.wantBucket)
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
			if got, err := parseRequestArguments(tc.volumeID, false, capMount, tc.vc); err == nil {
				t.Errorf("parseRequestArguments(%q, vc=%v) = %+v, nil; want non-nil error", tc.volumeID, tc.vc, got)
			}
		})
	}
}
