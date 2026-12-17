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

package util

import (
	"context"
	"crypto/sha1"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var defaultCsiMountOptions = []string{
	"nodev",
	"nosuid",
	"allow_other",
	"default_permissions",
	"rootmode=40000",
	fmt.Sprintf("user_id=%d", os.Getuid()),
	fmt.Sprintf("group_id=%d", os.Getgid()),
}

func TestConvertLabelsStringToMap(t *testing.T) {
	t.Parallel()
	t.Run("parsing labels string into map", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name           string
			labels         string
			expectedOutput map[string]string
			expectedError  bool
		}{
			// Success test cases
			{
				name:           "should return empty map when labels string is empty",
				labels:         "",
				expectedOutput: map[string]string{},
				expectedError:  false,
			},
			{
				name:   "single label string",
				labels: "key=value",
				expectedOutput: map[string]string{
					"key": "value",
				},
				expectedError: false,
			},
			{
				name:   "multiple label string",
				labels: "key1=value1,key2=value2",
				expectedOutput: map[string]string{
					"key1": "value1",
					"key2": "value2",
				},
				expectedError: false,
			},
			{
				name:   "multiple labels string with whitespaces gets trimmed",
				labels: "key1=value1, key2=value2",
				expectedOutput: map[string]string{
					"key1": "value1",
					"key2": "value2",
				},
				expectedError: false,
			},
			// Failure test cases
			{
				name:           "malformed labels string (no keys and values)",
				labels:         ",,",
				expectedOutput: nil,
				expectedError:  true,
			},
			{
				name:           "malformed labels string (incorrect format)",
				labels:         "foo,bar",
				expectedOutput: nil,
				expectedError:  true,
			},
			{
				name:           "malformed labels string (missing key)",
				labels:         "key1=value1,=bar",
				expectedOutput: nil,
				expectedError:  true,
			},
			{
				name:           "malformed labels string (missing key and value)",
				labels:         "key1=value1,=bar,=",
				expectedOutput: nil,
				expectedError:  true,
			},
		}

		for _, tc := range testCases {
			t.Logf("test case: %s", tc.name)
			output, err := ConvertLabelsStringToMap(tc.labels)
			if tc.expectedError && err == nil {
				t.Errorf("Expected error but got none")
			}
			if err != nil {
				if !tc.expectedError {
					t.Errorf("Did not expect error but got: %v", err)
				}

				continue
			}

			if !reflect.DeepEqual(output, tc.expectedOutput) {
				t.Errorf("Got labels %v, but expected %v", output, tc.expectedOutput)
			}
		}
	})

	t.Run("checking google requirements", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			name          string
			labels        string
			expectedError bool
		}{
			{
				name: "64 labels at most",
				labels: `k1=v,k2=v,k3=v,k4=v,k5=v,k6=v,k7=v,k8=v,k9=v,k10=v,k11=v,k12=v,k13=v,k14=v,k15=v,k16=v,k17=v,k18=v,k19=v,k20=v,
                         k21=v,k22=v,k23=v,k24=v,k25=v,k26=v,k27=v,k28=v,k29=v,k30=v,k31=v,k32=v,k33=v,k34=v,k35=v,k36=v,k37=v,k38=v,k39=v,k40=v,
                         k41=v,k42=v,k43=v,k44=v,k45=v,k46=v,k47=v,k48=v,k49=v,k50=v,k51=v,k52=v,k53=v,k54=v,k55=v,k56=v,k57=v,k58=v,k59=v,k60=v,
                         k61=v,k62=v,k63=v,k64=v,k65=v`,
				expectedError: true,
			},
			{
				name:          "label key must have atleast 1 char",
				labels:        "=v",
				expectedError: true,
			},
			{
				name:          "label key can only contain lowercase chars, digits, _ and -)",
				labels:        "k*=v",
				expectedError: true,
			},
			{
				name:          "label key can only contain lowercase chars)",
				labels:        "K=v",
				expectedError: true,
			},
			{
				name:          "label key may not have over 63 characters",
				labels:        "abcdefghijabcdefghijabcdefghijabcdefghijabcdefghijabcdefghij1234=v",
				expectedError: true,
			},
			{
				name:          "label value can only contain lowercase chars, digits, _ and -)",
				labels:        "k1=###",
				expectedError: true,
			},
			{
				name:          "label value can only contain lowercase chars)",
				labels:        "k1=V",
				expectedError: true,
			},
			{
				name:          "label key cannot contain . and /",
				labels:        "kubernetes.io/created-for/pvc/namespace=v",
				expectedError: true,
			},
			{
				name:          "label value cannot contain . and /",
				labels:        "kubernetes_io_created-for_pvc_namespace=v./",
				expectedError: true,
			},
			{
				name:          "label value may not have over 63 chars",
				labels:        "v=abcdefghijabcdefghijabcdefghijabcdefghijabcdefghijabcdefghij1234",
				expectedError: true,
			},
			{
				name:          "label key can have up to 63 chars",
				labels:        "abcdefghijabcdefghijabcdefghijabcdefghijabcdefghijabcdefghij123=v",
				expectedError: false,
			},
			{
				name:          "label value can have up to 63 chars",
				labels:        "k=abcdefghijabcdefghijabcdefghijabcdefghijabcdefghijabcdefghij123",
				expectedError: false,
			},
			{
				name:          "label key can contain - and _",
				labels:        "abcdefghijabcdefghijabcdefghijabcdefghijabcdefghijabcdefghij-_=v",
				expectedError: false,
			},
			{
				name:          "label value can contain - and _",
				labels:        "k=abcdefghijabcdefghijabcdefghijabcdefghijabcdefghijabcdefghij-_",
				expectedError: false,
			},
			{
				name:          "label value can have 0 chars",
				labels:        "kubernetes_io_created-for_pvc_namespace=",
				expectedError: false,
			},
		}

		for _, tc := range testCases {
			t.Logf("test case: %s", tc.name)
			_, err := ConvertLabelsStringToMap(tc.labels)

			if tc.expectedError && err == nil {
				t.Errorf("Expected error but got none")
			}

			if !tc.expectedError && err != nil {
				t.Errorf("Did not expect error but got: %v", err)
			}
		}
	})
}

func TestParseEndpoint(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name            string
		endpoint        string
		expectedScheme  string
		expectedAddress string
		expectedError   bool
	}{
		{
			name:            "should parse unix endpoint correctly",
			endpoint:        "unix:/csi/csi.sock",
			expectedScheme:  "unix",
			expectedAddress: "/csi/csi.sock",
			expectedError:   false,
		},
	}

	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		scheme, address, err := ParseEndpoint(tc.endpoint, false)
		if tc.expectedError && err == nil {
			t.Errorf("Expected error but got none")
		}
		if err != nil {
			if !tc.expectedError {
				t.Errorf("Did not expect error but got: %v", err)
			}

			continue
		}

		if !reflect.DeepEqual(scheme, tc.expectedScheme) {
			t.Errorf("Got scheme %v, but expected %v", scheme, tc.expectedScheme)
		}

		if !reflect.DeepEqual(address, tc.expectedAddress) {
			t.Errorf("Got address %v, but expected %v", address, tc.expectedAddress)
		}
	}
}

func TestParsePodIDVolumeFromTargetpath(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name           string
		targetPath     string
		expectedPodID  string
		expectedVolume string
		expectedError  bool
	}{
		{
			name:           "should parse Pod ID correctly",
			targetPath:     "/var/lib/kubelet/pods/d2013878-3d56-45f9-89ec-0826612c89b6/volumes/kubernetes.io~csi/test-volume/mount",
			expectedPodID:  "d2013878-3d56-45f9-89ec-0826612c89b6",
			expectedVolume: "test-volume",
			expectedError:  false,
		},
		{
			name:           "should return error",
			targetPath:     "/foo/bar/volumes",
			expectedPodID:  "",
			expectedVolume: "",
			expectedError:  true,
		},
	}

	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		podID, volume, err := ParsePodIDVolumeFromTargetpath(tc.targetPath)
		if tc.expectedError && err == nil {
			t.Errorf("Expected error but got none")
		}
		if err != nil {
			if !tc.expectedError {
				t.Errorf("Did not expect error but got: %v", err)
			}

			continue
		}

		if !reflect.DeepEqual(podID, tc.expectedPodID) {
			t.Errorf("Got pod ID %v, but expected %v", podID, tc.expectedPodID)
		}
		if !reflect.DeepEqual(volume, tc.expectedVolume) {
			t.Errorf("Got volume %v, but expected %v", volume, tc.expectedVolume)
		}
	}
}

func TestPrepareEmptyDir(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name                     string
		targetPath               string
		expectedEmptyDirBasePath string
		expectedError            bool
	}{
		{
			name:                     "should return emptyDir path correctly",
			targetPath:               "/var/lib/kubelet/pods/d2013878-3d56-45f9-89ec-0826612c89b6/volumes/kubernetes.io~csi/test-volume/mount",
			expectedEmptyDirBasePath: fmt.Sprintf("/var/lib/kubelet/pods/d2013878-3d56-45f9-89ec-0826612c89b6/volumes/kubernetes.io~empty-dir/%v/.volumes/test-volume", SidecarContainerTmpVolumeName),
			expectedError:            false,
		},
		{
			name:                     "should return error",
			targetPath:               "/foo/bar/volumes",
			expectedEmptyDirBasePath: "",
			expectedError:            true,
		},
	}

	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		emptyDirBasePath, err := PrepareEmptyDir(tc.targetPath, false)
		if tc.expectedError && err == nil {
			t.Errorf("Expected error but got none")
		}
		if err != nil {
			if !tc.expectedError {
				t.Errorf("Did not expect error but got: %v", err)
			}

			continue
		}

		if !reflect.DeepEqual(emptyDirBasePath, tc.expectedEmptyDirBasePath) {
			t.Errorf("Got emptyDirBasePath %v, but expected %v", emptyDirBasePath, tc.expectedEmptyDirBasePath)
		}
	}
}

func TestGetSocketBasePath(t *testing.T) {
	t.Parallel()
	fuseSocketDir := "/tmp/fuse-sockets"

	testCases := []struct {
		expectedBase string
		podUID       string
		volumeName   string
	}{
		{
			podUID:       "pod-xyz123",
			volumeName:   "pvc-abc456",
			expectedBase: filepath.Join(fuseSocketDir, fmt.Sprintf("%x", sha1.Sum([]byte("pod-xyz123_pvc-abc456")))),
		},
		{
			podUID:       "pod-def789",
			volumeName:   "data-uvw012",
			expectedBase: filepath.Join(fuseSocketDir, fmt.Sprintf("%x", sha1.Sum([]byte("pod-def789_data-uvw012")))),
		},
	}

	// Create the fuse socket directory for the test
	err := os.MkdirAll(fuseSocketDir, 0755)
	if err != nil {
		t.Fatalf("failed to create fuse socket directory: %v", err)
	}
	defer os.RemoveAll(fuseSocketDir) // Clean up after the test

	for _, tc := range testCases {
		actualBase := GetSocketBasePath(tc.podUID, tc.volumeName, fuseSocketDir)
		if actualBase != tc.expectedBase {
			t.Errorf("GetSocketBasePath(%q, %q, %q) = %q, expected %q", tc.podUID, tc.volumeName, fuseSocketDir, actualBase, tc.expectedBase)
		}
	}
}

func TestCheckAndDeleteStaleFile(t *testing.T) {

	t.Parallel()
	base, err := os.MkdirTemp("", "stale-file-test")
	if err != nil {
		t.Fatalf("failed to setup testdir: %v", err)
	}
	defer os.RemoveAll(base)

	testCases := []struct {
		fileName      string
		expectExist   bool
		expectedError error
	}{
		{
			fileName:      "socket",
			expectExist:   false,
			expectedError: nil,
		},
		{
			fileName:      "token.sock",
			expectExist:   true,
			expectedError: nil,
		},
	}

	for _, tc := range testCases {
		filePath := filepath.Join(base, tc.fileName)
		if tc.expectExist {
			_, err := os.Create(filePath)
			if err != nil {
				t.Errorf("got error: %v", err)
			}
			defer os.Remove(filePath)
		}

		actualErr := CheckAndDeleteStaleFile(base, tc.fileName)
		if actualErr != tc.expectedError {
			t.Errorf("got error: %v but expected: %v", actualErr, tc.expectedError)
		}
	}
}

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
			actual := ParseVolumeID(tc.bucketName)
			if actual != tc.expectedValue {
				t.Errorf("Got value %v, but expected %v", actual, tc.expectedValue)
			}
		}
	})
}

func TestIsGKEIdentityProvider(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name                          string
		identityProvider              string
		expectedIsGKEIdentityProvider bool
	}{
		{
			name:                          "should return true for prod GKE identity provider",
			identityProvider:              "https://container.googleapis.com/v1/projects/my-project/locations/us-central1/clusters/my-cluster",
			expectedIsGKEIdentityProvider: true,
		},
		{
			name:                          "should return true for staging GKE identity provider",
			identityProvider:              "https://staging-container.sandbox.googleapis.com/v1/projects/my-project/locations/us-central1/clusters/my-cluster",
			expectedIsGKEIdentityProvider: true,
		},
		{
			name:                          "should return true for staging2 GKE identity provider",
			identityProvider:              "https://staging2-container.sandbox.googleapis.com/v1/projects/my-project/locations/us-central1/clusters/my-cluster",
			expectedIsGKEIdentityProvider: true,
		},
		{
			name:                          "should return true for test GKE identity provider",
			identityProvider:              "https://test-container.sandbox.googleapis.com/v1/projects/my-project/locations/us-central1/clusters/my-cluster",
			expectedIsGKEIdentityProvider: true,
		},
		{
			name:                          "should return true for dev sandbox GKE identity provider",
			identityProvider:              "https://amacaskill-gke-sandbox-test-container.sandbox.googleapis.com/v1/projects/my-project/locations/us-central1/clusters/my-cluster",
			expectedIsGKEIdentityProvider: true,
		},
		{
			name:                          "should return false for custom identityProvider",
			identityProvider:              "//iam.googleapis.com/projects/326181500027/locations/global/workloadIdentityPools/wi-pool-amacaskill-k8s-cluster-3/providers/wi-p-amacaskill-k8s-cluster-3",
			expectedIsGKEIdentityProvider: false,
		},
		{
			name:                          "should return false for missing https, identityProvider",
			identityProvider:              "//container.googleapis.com/v1/projects/my-project/locations/us-central1/clusters/my-cluster",
			expectedIsGKEIdentityProvider: false,
		},
		{
			name:                          "should return false, extra fields after gke identity provider",
			identityProvider:              "https://container.googleapis.com/v1/projects/my-project/locations/us-central1/clusters/my-cluster/extra",
			expectedIsGKEIdentityProvider: false,
		},
	}

	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		gotIsGKEIdentityProvider := IsGKEIdentityProvider(tc.identityProvider)
		if tc.expectedIsGKEIdentityProvider != gotIsGKEIdentityProvider {
			t.Errorf("got isGKEIdentityProvider = %t for identityProvider %q, but expected %t", gotIsGKEIdentityProvider, tc.identityProvider, tc.expectedIsGKEIdentityProvider)
		}
	}
}

func TestGetCloudProfilerServiceVersion(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                   string
		podName                string
		podUID                 string
		expectedServiceVersion string
	}{
		{
			name:                   "both empty",
			podName:                "",
			podUID:                 "",
			expectedServiceVersion: "",
		},
		{
			name:                   "short pod name and standard uid",
			podName:                "test-pod",
			podUID:                 "12345678-1234-1234-1234-123456789012",
			expectedServiceVersion: "test-pod_12345678-1234-1234-1234-123456789012",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := GetCloudProfilerServiceVersion(tc.podName, tc.podUID)
			if got != tc.expectedServiceVersion {
				t.Errorf("GetCloudProfilerServiceVersion(%q, %q) = %q (len %d), want %q (len %d)", tc.podName, tc.podUID, got, len(got), tc.expectedServiceVersion, len(tc.expectedServiceVersion))
			}
		})
	}
}

func TestCheckNotSymlink(t *testing.T) {
	t.Parallel()

	// Set up a temporary directory for the test files
	base, err := os.MkdirTemp("", "symlink-test")
	if err != nil {
		t.Fatalf("failed to setup testdir: %v", err)
	}
	defer os.RemoveAll(base)

	// Create test files, directories, and symlinks
	normalFile := filepath.Join(base, "normal.txt")
	os.WriteFile(normalFile, []byte("test data"), 0644)

	normalDir := filepath.Join(base, "normal_dir")
	os.MkdirAll(normalDir, 0755)

	symlinkToFile := filepath.Join(base, "symlink_file")
	os.Symlink(normalFile, symlinkToFile)

	symlinkToDir := filepath.Join(base, "symlink_dir")
	os.Symlink(normalDir, symlinkToDir)

	nonExistentPath := filepath.Join(base, "does_not_exist")

	testCases := []struct {
		name          string
		path          string
		expectedError bool
	}{
		{
			name:          "regular file should pass",
			path:          normalFile,
			expectedError: false,
		},
		{
			name:          "regular directory should pass",
			path:          normalDir,
			expectedError: false,
		},
		{
			name:          "symlink to file should fail",
			path:          symlinkToFile,
			expectedError: true,
		},
		{
			name:          "symlink to directory should fail",
			path:          symlinkToDir,
			expectedError: true,
		},
		{
			name:          "non-existent path should fail",
			path:          nonExistentPath,
			expectedError: true, // os.Lstat returns an error for non-existent files
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckNotSymlink(tc.path)

			if tc.expectedError && err == nil {
				t.Errorf("Expected error but got none")
			}

			if !tc.expectedError && err != nil {
				t.Errorf("Did not expect error but got: %v", err)
			}
		})
	}
}

func TestIsDirMounted(t *testing.T) {
	tempDir := t.TempDir()
	fakeProcMounts := filepath.Join(tempDir, "mounts")
	mountedPath := "/path/to/mounted"
	content := fmt.Sprintf("device %s fuse.gcsfuse rw 0 0\n", mountedPath)
	if err := os.WriteFile(fakeProcMounts, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write fake proc mounts: %v", err)
	}

	oldProcMountsPath := procMountsPath
	procMountsPath = fakeProcMounts
	t.Cleanup(func() {
		procMountsPath = oldProcMountsPath
	})

	mounted, err := IsDirMounted(mountedPath)
	if err != nil {
		t.Fatalf("IsDirMounted failed: %v", err)
	}
	if !mounted {
		t.Errorf("expected path %q to be mounted", mountedPath)
	}

	notMounted, err := IsDirMounted("/path/to/not/mounted")
	if err != nil {
		t.Fatalf("IsDirMounted failed: %v", err)
	}
	if notMounted {
		t.Errorf("expected path not to be mounted")
	}
}

func TestWaitForPathMounted(t *testing.T) {
	mountedPath := "/path/to/mounted"
	mountContent := fmt.Sprintf("device %s fuse.gcsfuse rw 0 0\n", mountedPath)

	t.Run("already mounted", func(t *testing.T) {
		tempDir := t.TempDir()
		fakeProcMounts := filepath.Join(tempDir, "mounts")
		if err := os.WriteFile(fakeProcMounts, []byte(mountContent), 0644); err != nil {
			t.Fatalf("failed to write fake proc mounts: %v", err)
		}

		oldProcMountsPath := procMountsPath
		procMountsPath = fakeProcMounts
		t.Cleanup(func() {
			procMountsPath = oldProcMountsPath
		})

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		if err := WaitForPathMounted(ctx, mountedPath); err != nil {
			t.Fatalf("WaitForPathMounted failed: %v", err)
		}
	})

	t.Run("mounted after delay", func(t *testing.T) {
		tempDir := t.TempDir()
		fakeProcMounts := filepath.Join(tempDir, "mounts")
		if err := os.WriteFile(fakeProcMounts, []byte(""), 0644); err != nil {
			t.Fatalf("failed to write fake proc mounts: %v", err)
		}

		oldProcMountsPath := procMountsPath
		procMountsPath = fakeProcMounts
		t.Cleanup(func() {
			procMountsPath = oldProcMountsPath
		})

		timer := time.AfterFunc(500*time.Millisecond, func() {
			_ = os.WriteFile(fakeProcMounts, []byte(mountContent), 0644)
		})
		defer timer.Stop()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := WaitForPathMounted(ctx, mountedPath); err != nil {
			t.Fatalf("WaitForPathMounted failed: %v", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		tempDir := t.TempDir()
		fakeProcMounts := filepath.Join(tempDir, "mounts")
		if err := os.WriteFile(fakeProcMounts, []byte(""), 0644); err != nil {
			t.Fatalf("failed to write fake proc mounts: %v", err)
		}

		oldProcMountsPath := procMountsPath
		procMountsPath = fakeProcMounts
		t.Cleanup(func() {
			procMountsPath = oldProcMountsPath
		})

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()

		err := WaitForPathMounted(ctx, mountedPath)
		if err == nil {
			t.Fatal("expected error on timeout, got nil")
		}
		if st, ok := status.FromError(err); !ok || st.Code() != codes.DeadlineExceeded {
			t.Errorf("expected DeadlineExceeded error code, got %v", err)
		}
	})

	t.Run("context canceled", func(t *testing.T) {
		tempDir := t.TempDir()
		fakeProcMounts := filepath.Join(tempDir, "mounts")
		if err := os.WriteFile(fakeProcMounts, []byte(""), 0644); err != nil {
			t.Fatalf("failed to write fake proc mounts: %v", err)
		}

		oldProcMountsPath := procMountsPath
		procMountsPath = fakeProcMounts
		t.Cleanup(func() {
			procMountsPath = oldProcMountsPath
		})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := WaitForPathMounted(ctx, mountedPath)
		if err == nil {
			t.Fatal("expected error on canceled context, got nil")
		}
		if st, ok := status.FromError(err); !ok || st.Code() != codes.Canceled {
			t.Errorf("expected Canceled error code, got %v", err)
		}
	})
}
func TestPrepareMountOptions(t *testing.T) {
	t.Parallel()

	pageSizeKB := max(minPageSizeKB, int64(os.Getpagesize()/KiB))

	testCases := []struct {
		name                        string
		inputMountOptions           []string
		initialCsiMountOptions      []string
		expectedCsiMountOptions     []string
		expectedSidecarMountOptions []string
		expectedSysfsBDI            map[string]int64
		expectedFuseMaxPagesLimit   *int64
		expectErr                   bool
	}{
		{
			name:                        "should return valid options correctly with empty input and default csi mount options",
			inputMountOptions:           []string{},
			initialCsiMountOptions:      defaultCsiMountOptions,
			expectedCsiMountOptions:     defaultCsiMountOptions,
			expectedSidecarMountOptions: []string{},
			expectedSysfsBDI:            map[string]int64{},
		},
		{
			name:                        "should return valid options correctly with nil initial mount options",
			inputMountOptions:           []string{"ro", "o=noexec"},
			initialCsiMountOptions:      nil,
			expectedCsiMountOptions:     append(defaultCsiMountOptions, "ro", "noexec"),
			expectedSidecarMountOptions: []string{},
			expectedSysfsBDI:            map[string]int64{},
		},
		{
			name:                        "should return valid options correctly with shared mount initial options",
			inputMountOptions:           []string{"ro", "o=noexec", "implicit-dirs"},
			initialCsiMountOptions:      []string{"allow_other,default_permissions"},
			expectedCsiMountOptions:     []string{"allow_other,default_permissions", "ro", "noexec"},
			expectedSidecarMountOptions: []string{"implicit-dirs"},
			expectedSysfsBDI:            map[string]int64{},
		},
		{
			name:                        "should return valid options correctly with CSI mount options only",
			inputMountOptions:           []string{"ro", "o=noexec", "o=noatime", "o=invalid"},
			initialCsiMountOptions:      defaultCsiMountOptions,
			expectedCsiMountOptions:     append(defaultCsiMountOptions, "ro", "noexec", "noatime"),
			expectedSidecarMountOptions: []string{},
			expectedSysfsBDI:            map[string]int64{},
		},
		{
			name:                        "should return valid options correctly with sidecar mount options only",
			inputMountOptions:           []string{"implicit-dirs", "max-conns-per-host=10"},
			expectedCsiMountOptions:     defaultCsiMountOptions,
			expectedSidecarMountOptions: []string{"implicit-dirs", "max-conns-per-host=10"},
			expectedSysfsBDI:            map[string]int64{},
		},
		{
			name:                        "should return valid options correctly with CSI and sidecar mount options",
			inputMountOptions:           []string{"ro", "implicit-dirs", "max-conns-per-host=10", "o=noexec", "o=noatime", "o=invalid"},
			expectedCsiMountOptions:     append(defaultCsiMountOptions, "ro", "noexec", "noatime"),
			expectedSidecarMountOptions: []string{"implicit-dirs", "max-conns-per-host=10"},
			expectedSysfsBDI:            map[string]int64{},
		},
		{
			name:                        "should return valid options correctly with CSI and sidecar mount options with read ahead configs",
			inputMountOptions:           []string{"ro", "implicit-dirs", "max-conns-per-host=10", "o=noexec", "o=noatime", "o=invalid", "read_ahead_kb=4096"},
			expectedCsiMountOptions:     append(defaultCsiMountOptions, "ro", "noexec", "noatime"),
			expectedSidecarMountOptions: []string{"implicit-dirs", "max-conns-per-host=10"},
			expectedSysfsBDI:            map[string]int64{"read_ahead_kb": 4096},
		},
		{
			name:              "invalid read ahead - not int",
			inputMountOptions: append(defaultCsiMountOptions, "read_ahead_kb=abc"),
			expectErr:         true,
		},
		{
			name:              "invalid read ahead - negative",
			inputMountOptions: append(defaultCsiMountOptions, "read_ahead_kb=-1"),
			expectErr:         true,
		},
		{
			name:                        "should return valid options correctly with node_fuse_max_request_limit_kb",
			inputMountOptions:           []string{"ro", "implicit-dirs", "node_fuse_max_request_limit_kb=8192"},
			expectedCsiMountOptions:     append(defaultCsiMountOptions, "ro"),
			expectedSidecarMountOptions: []string{"implicit-dirs"},
			expectedSysfsBDI:            map[string]int64{},
			expectedFuseMaxPagesLimit:   ptr(8192 / pageSizeKB),
		},
		{
			name:              "invalid node_fuse_max_request_limit_kb - not int",
			inputMountOptions: []string{"node_fuse_max_request_limit_kb=abc"},
			expectErr:         true,
		},
		{
			name:              "invalid node_fuse_max_request_limit_kb - negative",
			inputMountOptions: []string{"node_fuse_max_request_limit_kb=-100"},
			expectErr:         true,
		},
		{
			name:                        "should return valid options correctly with node_fuse_max_request_limit_kb - not multiple of page size (ceil up)",
			inputMountOptions:           []string{"node_fuse_max_request_limit_kb=8193"},
			expectedCsiMountOptions:     defaultCsiMountOptions,
			expectedSidecarMountOptions: []string{},
			expectedSysfsBDI:            map[string]int64{},
			expectedFuseMaxPagesLimit:   ptr(CeilDiv64(8193, pageSizeKB)),
		},
		{
			name:                        "should return valid options correctly with node_fuse_max_request_limit_kb at maximum allowed limit",
			inputMountOptions:           []string{fmt.Sprintf("node_fuse_max_request_limit_kb=%d", maxFuseMaxPagesLimit*pageSizeKB)},
			expectedCsiMountOptions:     defaultCsiMountOptions,
			expectedSidecarMountOptions: []string{},
			expectedSysfsBDI:            map[string]int64{},
			expectedFuseMaxPagesLimit:   ptr(int64(maxFuseMaxPagesLimit)),
		},
		{
			name:              "invalid node_fuse_max_request_limit_kb - exceeds max limit",
			inputMountOptions: []string{fmt.Sprintf("node_fuse_max_request_limit_kb=%d", maxFuseMaxPagesLimit*pageSizeKB+1)},
			expectErr:         true,
		},
		{
			name:                        "should return valid options correctly with node_fuse_max_request_limit_kb=0",
			inputMountOptions:           []string{"node_fuse_max_request_limit_kb=0"},
			expectedCsiMountOptions:     defaultCsiMountOptions,
			expectedSidecarMountOptions: []string{},
			expectedSysfsBDI:            map[string]int64{},
			expectedFuseMaxPagesLimit:   ptr(int64(0)),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			t.Logf("test case: %s", tc.name)

			initialOpts := tc.initialCsiMountOptions
			if initialOpts == nil {
				initialOpts = defaultCsiMountOptions
			}

			c, s, sysfsBDI, fuseMaxPagesLimit, err := prepareMountOptions(tc.inputMountOptions, initialOpts)

			if tc.expectErr && err == nil {
				t.Errorf("test %q failed: expected an error, but got nil", tc.name)

				return
			}
			if !tc.expectErr && err != nil {
				t.Errorf("test %q failed: unexpected error: %v", tc.name, err)

				return
			}
			if tc.expectErr {
				return
			}

			if !reflect.DeepEqual(countOptionOccurrence(c), countOptionOccurrence(tc.expectedCsiMountOptions)) {
				t.Errorf("Got options %v, but expected %v", c, tc.expectedCsiMountOptions)
			}

			if !reflect.DeepEqual(countOptionOccurrence(s), countOptionOccurrence(tc.expectedSidecarMountOptions)) {
				t.Errorf("Got options %v, but expected %v", s, tc.expectedSidecarMountOptions)
			}

			if !reflect.DeepEqual(sysfsBDI, tc.expectedSysfsBDI) {
				t.Errorf("Got sysfsBDI %v, expected %v", sysfsBDI, tc.expectedSysfsBDI)
			}

			expectedPages := CeilDiv64(defaultNodeFuseMaxRequestLimitKB, pageSizeKB)
			if tc.expectedFuseMaxPagesLimit != nil {
				expectedPages = *tc.expectedFuseMaxPagesLimit
			}
			if fuseMaxPagesLimit != expectedPages {
				t.Errorf("Got fuseMaxPagesLimit %d, expected %d", fuseMaxPagesLimit, expectedPages)
			}
		})
	}
}

func countOptionOccurrence(options []string) map[string]int {
	dict := make(map[string]int)
	for _, o := range options {
		dict[o]++
	}

	return dict
}

func TestPrepareSharedMountOptions(t *testing.T) {
	t.Parallel()

	pageSizeKB := max(minPageSizeKB, int64(os.Getpagesize()/KiB))

	testCases := []struct {
		name                      string
		options                   []string
		expectedGcsfuseMO         []string
		expectedFuseMaxPagesLimit *int64
		expectErr                 bool
	}{
		{
			name:    "empty options",
			options: []string{},
			expectedGcsfuseMO: []string{
				"o=allow_other,default_permissions",
			},
		},
		{
			name:    "with allowed linux options and sidecar options",
			options: []string{"ro", "o=noexec", "implicit-dirs"},
			expectedGcsfuseMO: []string{
				"o=allow_other,default_permissions",
				"o=ro",
				"o=noexec",
				"implicit-dirs",
			},
		},
		{
			name:    "with custom node_fuse_max_request_limit_kb",
			options: []string{"ro", "implicit-dirs", "node_fuse_max_request_limit_kb=8192"},
			expectedGcsfuseMO: []string{
				"o=allow_other,default_permissions",
				"o=ro",
				"implicit-dirs",
			},
			expectedFuseMaxPagesLimit: ptr(8192 / pageSizeKB),
		},
		{
			name:      "invalid node_fuse_max_request_limit_kb",
			options:   []string{"node_fuse_max_request_limit_kb=-1"},
			expectErr: true,
		},
		{
			name:      "invalid read_ahead_kb",
			options:   []string{"read_ahead_kb=-1"},
			expectErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, _, fuseMaxPagesLimit, err := PrepareSharedMountOptions(tc.options)
			if (err != nil) != tc.expectErr {
				t.Fatalf("expected error: %v, got: %v", tc.expectErr, err)
			}
			if tc.expectErr {
				return
			}
			if !reflect.DeepEqual(got, tc.expectedGcsfuseMO) {
				t.Errorf("PrepareSharedMountOptions() = %v, want %v", got, tc.expectedGcsfuseMO)
			}
			expectedPages := CeilDiv64(defaultNodeFuseMaxRequestLimitKB, pageSizeKB)
			if tc.expectedFuseMaxPagesLimit != nil {
				expectedPages = *tc.expectedFuseMaxPagesLimit
			}
			if fuseMaxPagesLimit != expectedPages {
				t.Errorf("Got fuseMaxPagesLimit %d, expected %d", fuseMaxPagesLimit, expectedPages)
			}
		})
	}
}

func ptr[T any](v T) *T {
	return &v
}

func TestCheckForKernelReader(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		options  []string
		expected bool
	}{
		{
			name:     "empty options",
			options:  []string{},
			expected: false,
		},
		{
			name:     "unrelated options",
			options:  []string{"ro", "implicit-dirs", "node_fuse_max_request_limit_kb=8192"},
			expected: false,
		},
		{
			name:     "enable-kernel-reader flag only",
			options:  []string{"enable-kernel-reader"},
			expected: true,
		},
		{
			name:     "enable-kernel-reader=true flag",
			options:  []string{"enable-kernel-reader=true"},
			expected: true,
		},
		{
			name:     "enable-kernel-reader=false flag",
			options:  []string{"enable-kernel-reader=false"},
			expected: false,
		},
		{
			name:     "file-system:enable-kernel-reader:true config",
			options:  []string{"file-system:enable-kernel-reader:true"},
			expected: true,
		},
		{
			name:     "file-system:enable-kernel-reader:false config",
			options:  []string{"file-system:enable-kernel-reader:false"},
			expected: false,
		},
		{
			name:     "multiple options with enable-kernel-reader",
			options:  []string{"ro", "implicit-dirs", "enable-kernel-reader=true", "node_fuse_max_request_limit_kb=8192"},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := CheckForKernelReader(tc.options)
			if got != tc.expected {
				t.Errorf("CheckForKernelReader() = %v, expected %v", got, tc.expected)
			}
		})
	}
}

func TestIsSidecarVersionSupportedForGivenFeature(t *testing.T) {
	t.Parallel()

	const minVersion = "v1.24.17-gke.0"
	testCases := []struct {
		name                     string
		imageName                string
		assumeGoodSidecarVersion bool
		expected                 bool
	}{
		{
			name:      "empty image",
			imageName: "",
			expected:  false,
		},
		{
			name:                     "empty image with assume good sidecar version",
			imageName:                "",
			assumeGoodSidecarVersion: true,
			expected:                 false,
		},
		{
			name:                     "assume good sidecar version",
			imageName:                "us-docker.pkg.dev/my-project/my-repo/gcs-fuse-csi-driver-sidecar-mounter:v1.0.0",
			assumeGoodSidecarVersion: true,
			expected:                 true,
		},
		{
			name:      "prow boskos image",
			imageName: "gcr.io/prow-gob-internal-boskos-447/gcs-fuse-csi-driver/gcs-fuse-csi-driver-sidecar-mounter:v1.15.1-gke.0-14-gf752039e_linux_amd64",
			expected:  true,
		},
		{
			name:      "oss-gcp-community image",
			imageName: "gcr.io/oss-gcp-community/gcs-fuse-csi-driver-sidecar-mounter:v1.15.1-gke.0-14-gf752039e",
			expected:  true,
		},
		{
			name:      "same version as the minimum",
			imageName: "gcr.io/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.24.17-gke.0",
			expected:  true,
		},
		{
			name:      "older version",
			imageName: "gcr.io/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.24.16-gke.3",
			expected:  false,
		},
		{
			name:      "newer gke build with digest",
			imageName: "gcr.io/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.24.17-gke.1@sha256:c8f4f9e2b6a0d1e3f5a7b9c1d3e5f7a9b1c3d5e7f9a1b3c5d7e9f1a3b5c7d9e1",
			expected:  true,
		},
		{
			name:      "customer name in the tag",
			imageName: "gcr.io/gke-release/gcs-fuse-csi-driver-sidecar-mounter:v1.24.17-magellan-gke.0",
			expected:  true,
		},
		{
			name:      "gke.gcr.io image",
			imageName: "gke.gcr.io/gcs-fuse-csi-driver-sidecar-mounter:v1.25.0-gke.2",
			expected:  true,
		},
		{
			name:      "custom image with a newer version",
			imageName: "us-docker.pkg.dev/my-project/my-repo/gcs-fuse-csi-driver-sidecar-mounter:v1.30.0",
			expected:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := IsSidecarVersionSupportedForGivenFeature(tc.imageName, minVersion, tc.assumeGoodSidecarVersion)
			if got != tc.expected {
				t.Errorf("IsSidecarVersionSupportedForGivenFeature(%q, %q, %v) = %v, expected %v", tc.imageName, minVersion, tc.assumeGoodSidecarVersion, got, tc.expected)
			}
		})
	}
}

func TestValidateBucketNameValid(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		bucketName string
	}{
		{name: "dynamic_mount_sentinel", bucketName: "_"},
		{name: "min_length_letters", bucketName: "abc"},
		{name: "min_length_digits", bucketName: "000"},
		{name: "min_length_hyphen", bucketName: "a-b"},
		{name: "min_length_underscore", bucketName: "a_b"},
		{name: "min_length_dot", bucketName: "a.b"},
		{name: "standard_bucket", bucketName: "my-gcs_bucket-123"},
		{name: "digits_start_end", bucketName: "0-bucket-9"},
		{name: "consecutive_hyphens_and_underscores", bucketName: "a--b__c"},
		{name: "dotted_with_underscore_and_hyphen", bucketName: "my_bucket.sub-1.com"},
		{name: "max_length_without_dots", bucketName: strings.Repeat("a", 63)},
		{name: "dotted_domain_name", bucketName: "storage.example.com"},
		{name: "single_char_dot_labels", bucketName: "a.b.c"},
		{name: "max_label_length_with_dots", bucketName: strings.Repeat("a", 63) + "." + strings.Repeat("b", 63)},
		{
			name:       "max_length_with_dots_222",
			bucketName: strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 30),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := ValidateBucketName(tc.bucketName); err != nil {
				t.Errorf("ValidateBucketName(%q) = %v, want nil", tc.bucketName, err)
			}
		})
	}
}

func TestValidateBucketNameInvalid(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		bucketName string
	}{
		{name: "empty", bucketName: ""},
		{name: "single_char_letter", bucketName: "a"},
		{name: "single_char_dash", bucketName: "-"},
		{name: "single_char_dot", bucketName: "."},
		{name: "two_chars", bucketName: "ab"},
		{name: "two_underscores", bucketName: "__"},
		{name: "double_dash", bucketName: "--"},
		{name: "leading_dash", bucketName: "-bucket"},
		{name: "trailing_dash", bucketName: "bucket-"},
		{name: "leading_dot", bucketName: ".bucket"},
		{name: "trailing_dot", bucketName: "bucket."},
		{name: "leading_underscore", bucketName: "_bucket"},
		{name: "trailing_underscore", bucketName: "bucket_"},
		{name: "short_flag", bucketName: "-o"},
		{name: "short_flag_with_path", bucketName: "-T/tmp/custom"},
		{name: "long_flag", bucketName: "--target=/tmp"},
		{name: "long_flag_key_file", bucketName: "--key-file=/tmp/key"},
		{name: "long_flag_token_url", bucketName: "--token-url=http://example.com"},
		{name: "uppercase_mixed", bucketName: "My-Bucket"},
		{name: "uppercase_all", bucketName: "BUCKET"},
		{name: "path_separator", bucketName: "bucket/subpath"},
		{name: "path_traversal", bucketName: "../other"},
		{name: "gs_uri_scheme", bucketName: "gs://my-bucket"},
		{name: "colon_suffix", bucketName: "my-bucket:12345"},
		{name: "hash_separator", bucketName: "my-bucket#suffix"},
		{name: "whitespace", bucketName: "my bucket"},
		{name: "trailing_newline", bucketName: "my-bucket\n"},
		{name: "embedded_newline", bucketName: "my-bucket\nother"},
		{name: "shell_metachar", bucketName: "bucket;id"},
		{name: "non_ascii", bucketName: "b\u00fccket"},
		{name: "too_long_without_dots_64", bucketName: strings.Repeat("a", 64)},
		{
			name:       "too_long_with_dots_223",
			bucketName: strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 31),
		},
		{name: "consecutive_dots", bucketName: "my..bucket"},
		{name: "first_dot_label_exceeds_63", bucketName: strings.Repeat("a", 64) + ".b"},
		{name: "middle_dot_label_exceeds_63", bucketName: "a." + strings.Repeat("b", 64) + ".c"},
		{name: "dot_label_exceeds_63", bucketName: "a." + strings.Repeat("b", 64)},
		{name: "null_byte", bucketName: "my-bucket\x00"},
		{name: "carriage_return", bucketName: "my-bucket\r"},
		{name: "tab_char", bucketName: "my\tbucket"},
		{name: "three_underscores", bucketName: "___"},
		{name: "template_placeholder", bucketName: "${BUCKET_NAME}"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := ValidateBucketName(tc.bucketName); err == nil {
				t.Errorf("ValidateBucketName(%q) = nil, want non-nil error", tc.bucketName)
			}
		})
	}
}
