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
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
	compute "google.golang.org/api/compute/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

const (
	KiB = 1024
	MiB = 1024 * KiB

	TrueStr  = "true"
	FalseStr = "false"

	// mount options that both CSI mounter and sidecar mounter should understand.
	DisableMetricsForGKE                = "disable-metrics-for-gke"
	EnableSidecarBucketAccessCheckConst = "enable-sidecar-bucket-access-check"
	TokenServerIdentityPoolConst        = "token-server-identity-pool"
	ServiceAccountNameConst             = "service-account-name"
	PodNamespaceConst                   = "pod-namespace"
	PodNameConst                        = "pod-name"
	PodUIDConst                         = "pod-uid"
	TokenServerIdentityProviderConst    = "token-server-identity-provider"
	FileCacheMediumConst                = "file-cache-medium"
	EnableGCSFuseKernelParams           = "enable-gcsfuse-kernel-params"
	GCSFuseKernelParamsFileName         = "kernel-params.json"
	ConfigFileName                      = "config.yaml"
	ErrorFileName                       = "error"
	MediumRAM                           = "ram"
	MediumLSSD                          = "lssd"
	OptInHnw                            = "hnw-ksa"
	EnableCloudProfilerForSidecarConst  = "enable-cloud-profiler-for-sidecar"
	EnableCloudProfilerConst            = "enable-cloud-profiler"
	SidecarContainerTmpVolumeName       = "gke-gcsfuse-tmp"
	SidecarBucketAccessCheckErrorPrefix = "sidecar bucket access check error"
	StorageServiceErrorStr              = "failed to setup storage service"
	GCSFuseCsiDriverName                = "gcsfuse.csi.storage.gke.io"
	GCSFuseNumaNodeArg                  = "gcs-fuse-numa-node"
	GCSFuseAppNameArg                   = "app-name"
	CustomEndpointConfigFileFlag        = "gcs-connection:custom-endpoint"
	CustomEndpointCLIFlag               = "custom-endpoint"
	EnableAutoGoMemLimitConst           = "enable-auto-gomemlimit"
	AutoGoMemLimitRatioConst            = "auto-gomemlimit-ratio"
	GoMemLimitCgroupPercentage          = 0.95
	StorageEndpointInternal             = "storage-endpoint-internal"
)

var (
	volumeIDRegEx = regexp.MustCompile(`:.*$`)
	// validBucketNameRegex matches the Cloud Storage bucket naming rules
	// (https://cloud.google.com/storage/docs/buckets#naming): 3-222 lowercase
	// alphanumeric, '.', '_', or '-' characters starting and ending with a
	// letter or digit.
	validBucketNameRegex     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]$`)
	targetPathRegexp         = regexp.MustCompile(`/var/lib/kubelet/pods/(.*)/volumes/kubernetes\.io~csi/(.*)/mount`)
	emptyReplacementRegexp   = regexp.MustCompile(`kubernetes\.io~csi/(.*)/mount`)
	gkeIdentityProviderRegex = regexp.MustCompile(
		`^https://(?:[a-z0-9-]+-)?container(?:\.sandbox)?\.googleapis\.com/v1/projects/[^/]+/locations/[^/]+/clusters/[^/]+$`,
	)
)

// ConvertLabelsStringToMap converts the labels from string to map
// example: "key1=value1,key2=value2" gets converted into {"key1": "value1", "key2": "value2"}
func ConvertLabelsStringToMap(labels string) (map[string]string, error) {
	const labelsDelimiter = ","
	const labelsKeyValueDelimiter = "="

	labelsMap := make(map[string]string)
	if labels == "" {
		return labelsMap, nil
	}

	// Following rules enforced for label keys
	// 1. Keys have a minimum length of 1 character and a maximum length of 63 characters, and cannot be empty.
	// 2. Keys and values can contain only lowercase letters, numeric characters, underscores, and dashes.
	// 3. Keys must start with a lowercase letter.
	regexKey := regexp.MustCompile(`^\p{Ll}[\p{Ll}0-9_-]{0,62}$`)
	checkLabelKeyFn := func(key string) error {
		if !regexKey.MatchString(key) {
			return fmt.Errorf("label value %q is invalid (should start with lowercase letter / lowercase letter, digit, _ and - chars are allowed / 1-63 characters", key)
		}

		return nil
	}

	// Values can be empty, and have a maximum length of 63 characters.
	regexValue := regexp.MustCompile(`^[\p{Ll}0-9_-]{0,63}$`)
	checkLabelValueFn := func(value string) error {
		if !regexValue.MatchString(value) {
			return fmt.Errorf("label value %q is invalid (lowercase letter, digit, _ and - chars are allowed / 0-63 characters", value)
		}

		return nil
	}

	keyValueStrings := strings.Split(labels, labelsDelimiter)
	for _, keyValue := range keyValueStrings {
		keyValue := strings.Split(keyValue, labelsKeyValueDelimiter)

		if len(keyValue) != 2 {
			return nil, fmt.Errorf("labels %q are invalid, correct format: 'key1=value1,key2=value2'", labels)
		}

		key := strings.TrimSpace(keyValue[0])
		if err := checkLabelKeyFn(key); err != nil {
			return nil, err
		}

		value := strings.TrimSpace(keyValue[1])
		if err := checkLabelValueFn(value); err != nil {
			return nil, err
		}

		labelsMap[key] = value
	}

	const maxNumberOfLabels = 64
	if len(labelsMap) > maxNumberOfLabels {
		return nil, fmt.Errorf("more than %d labels is not allowed, given: %d", maxNumberOfLabels, len(labelsMap))
	}

	return labelsMap, nil
}

func ParseEndpoint(endpoint string, cleanupSocket bool) (string, string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		klog.Fatal(err.Error())
	}

	var addr string
	switch u.Scheme {
	case "unix":
		addr = u.Path
		if cleanupSocket {
			if err := os.Remove(addr); err != nil && !os.IsNotExist(err) {
				klog.Fatalf("Failed to remove %s, error: %s", addr, err)
			}
		}
	case "tcp":
		addr = u.Host
	default:
		klog.Fatalf("%v endpoint scheme not supported", u.Scheme)
	}

	return u.Scheme, addr, nil
}

func ParsePodIDVolumeFromTargetpath(targetPath string) (string, string, error) {
	matched := targetPathRegexp.FindStringSubmatch(targetPath)
	if len(matched) < 3 {
		return "", "", fmt.Errorf("targetPath %v does not contain Pod ID or volume information", targetPath)
	}
	podID := matched[1]
	volume := matched[2]

	return podID, volume, nil
}

func PrepareEmptyDir(targetPath string, createEmptyDir bool) (string, error) {
	_, volumeName, err := ParsePodIDVolumeFromTargetpath(targetPath)
	if err != nil {
		return "", fmt.Errorf("failed to parse volume name from target path %q: %w", targetPath, err)
	}
	if err := validatePathComponent(volumeName); err != nil {
		return "", fmt.Errorf("invalid volume name in target path %q: %w", targetPath, err)
	}

	emptyDirBasePath := emptyReplacementRegexp.ReplaceAllString(targetPath, fmt.Sprintf("kubernetes.io~empty-dir/%v/%v/$1", SidecarContainerTmpVolumeName, EmptyDirVolumesSubdir))
	emptyDirRoot := filepath.Dir(filepath.Dir(emptyDirBasePath))

	if createEmptyDir {
		// Ensure the trusted kubelet emptyDir root exists (no-op in production where
		// kubelet pre-creates gke-gcsfuse-tmp; supports synthetic temp trees in tests).
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			return "", fmt.Errorf("mkdir failed for emptyDir root %q: %w", emptyDirRoot, err)
		}
		// Walk/create ".volumes/<volumeName>" component-by-component with O_NOFOLLOW
		// so a tenant-swapped ".volumes" symlink cannot redirect directory creation.
		dirFd, err := OpenDirNoFollow(emptyDirRoot, []string{EmptyDirVolumesSubdir, volumeName}, true, 0o750)
		if err != nil {
			return "", fmt.Errorf("mkdir failed for path %q: %w", emptyDirBasePath, err)
		}
		_ = unix.Close(dirFd)
	} else {
		// Even when not creating directories, reject any symlink planted at ".volumes"
		// or "<volumeName>" if the emptyDir root already exists on disk.
		dirFd, err := OpenDirNoFollow(emptyDirRoot, []string{EmptyDirVolumesSubdir, volumeName}, false, 0)
		if err == nil {
			_ = unix.Close(dirFd)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("failed to verify emptyDir path %q: %w", emptyDirBasePath, err)
		}
	}

	return emptyDirBasePath, nil
}

// sha1Hash function takes a string as input and returns its SHA1 hash as a hexadecimal string.
func sha1Hash(str string) string {
	return fmt.Sprintf("%x", sha1.Sum([]byte(str)))
}

// GetSocketBasePath constructs the base path for a Unix domain socket.
// It takes the target path and the directory where Fuse sockets are stored as input.
func GetSocketBasePath(targetPath, fuseSocketDir string) string {
	podID, volumeName, _ := ParsePodIDVolumeFromTargetpath(targetPath)

	// We hash the combined pod ID and volume name because Unix domain socket paths
	// have a length limitation (often around 104 characters). Directly using potentially
	// long pod IDs and volume names could easily violate this limit. SHA1 provides a
	// fixed-length, short representation (40 hexadecimal characters) that ensures
	// we stay within these constraints while still providing a unique identifier
	// based on the pod and volume.
	return filepath.Join(fuseSocketDir, sha1Hash(podID+"_"+volumeName))
}

func CheckAndDeleteStaleFile(dirPath, fileName string) error {
	if dirPath == "" {
		return fmt.Errorf("empty directory path for stale file %q", fileName)
	}
	if err := validatePathComponent(fileName); err != nil {
		return fmt.Errorf("invalid stale file name %q: %w", fileName, err)
	}

	// Traverse untrusted components under gke-gcsfuse-tmp with O_NOFOLLOW and
	// unlink via unix.Unlinkat on the pinned directory descriptor so a swapped
	// ".volumes" or "<vol>" symlink cannot redirect privileged file deletion.
	filePath := filepath.Join(dirPath, fileName)
	if err := SafeUnlinkFileNoFollow(filePath); err != nil {
		return fmt.Errorf("failed to delete stale file %q: %w", filePath, err)
	}

	return nil
}

func FetchK8sTokenFromFile(tokenPath string) (string, error) {
	token, err := os.ReadFile(tokenPath)
	if err != nil {
		return "", fmt.Errorf("error reading token file: %w", err)
	}

	return strings.TrimSpace(string(token)), nil
}

// The format allows customers to specify a fake volume handle for static provisioning,
// enabling multiple PVs in the same pod to mount the same bucket. This prevents Kubelet from
// skipping mounts of volumes with the same volume handle, which can cause the pod to be stuck in container creation.
func ParseVolumeID(bucketHandle string) string {
	return volumeIDRegEx.ReplaceAllString(bucketHandle, "")
}

// ValidateBucketName checks that bucketName is either the dynamic-mount
// sentinel "_" or conforms to the Cloud Storage bucket naming rules (3-222
// characters of lowercase letters, digits, hyphens, underscores, or dots;
// starting and ending with a letter or digit; at most 63 characters when no
// dots are present, or 1-63 characters per dot-separated component).
func ValidateBucketName(bucketName string) error {
	if bucketName == "_" {
		return nil
	}
	if !validBucketNameRegex.MatchString(bucketName) {
		return fmt.Errorf("invalid GCS bucket name %q: must be %q or 3-222 characters of lowercase letters, digits, hyphens, underscores, or dots, starting and ending with a letter or digit", bucketName, "_")
	}
	if !strings.Contains(bucketName, ".") {
		if len(bucketName) > 63 {
			return fmt.Errorf("invalid GCS bucket name %q: names without dots must be at most 63 characters", bucketName)
		}
		return nil
	}
	for _, label := range strings.Split(bucketName, ".") {
		if len(label) == 0 || len(label) > 63 {
			return fmt.Errorf("invalid GCS bucket name %q: dot-separated components must be 1-63 characters", bucketName)
		}
	}
	return nil
}

func GetZonesForALocation(ctx context.Context, projectNumber string, computeService *compute.Service, location string) ([]string, error) {
	klog.Info("Getting zones for location: ", location, " in project: ", projectNumber)

	// Validating inputs.
	if projectNumber == "" {
		return []string{}, status.Errorf(codes.Internal, "no project number provided")
	}
	if computeService == nil {
		return []string{}, status.Errorf(codes.Internal, "compute service can't be nil")
	}

	// Handle the zonal cluster case.
	_, err := computeService.Zones.Get(projectNumber, location).Context(ctx).Do()
	if err == nil {
		return []string{location}, nil
	}
	errs := []error{err}

	// Handle the regional cluster case.
	regionObj, err := computeService.Regions.Get(projectNumber, location).Context(ctx).Do()
	if err == nil {
		var zones []string
		for _, zoneURL := range regionObj.Zones {
			zoneName := path.Base(zoneURL)
			zones = append(zones, zoneName)
		}
		return zones, nil
	}
	errs = append(errs, err)

	// region and zonal API errors are both non-nil. The API request failed either because it's not a zone nor a region or some internal error.
	return []string{}, fmt.Errorf("failed to get location %s: %v", location, errors.Join(errs...))
}

// Returns true if the identity provider is a GKE identity provider in the format:
// https://container.googleapis.com/v1/projects/{project_id}/locations/{location}/clusters/{cluster_name}.
// Other GKE environments (staging, staging2, test, sandbox) are supported as well.
func IsGKEIdentityProvider(identityProvider string) bool {
	return gkeIdentityProviderRegex.MatchString(identityProvider)
}

func ParseBool(str string) (bool, error) {
	switch str {
	case "True", "true":
		return true, nil
	case "False", "false":
		return false, nil
	default:
		return false, fmt.Errorf("could not parse string to bool: the acceptable values for %q are 'True', 'true', 'false' or 'False'", str)
	}
}

// GetCloudProfilerServiceVersion returns the service version for Cloud Profiler.
// It returns the provided podName and podUID joined by an underscore.
// If both podName and podUID are empty, it returns an empty string.
func GetCloudProfilerServiceVersion(podName, podUID string) string {
	if podName == "" && podUID == "" {
		return ""
	}
	return fmt.Sprintf("%s_%s", podName, podUID)
}

// CeilDiv64 performs integer division of 'a' by 'b', rounding the result up.
func CeilDiv64(a, b int64) int64 {
	return (a + b - 1) / b
}
