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
	"reflect"
	"testing"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"golang.org/x/net/context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	testVolumeID = "test-volume-id"
)

func initTestController(t *testing.T) csi.ControllerServer {
	t.Helper()
	driver := initTestDriver(t, nil)
	cs, err := newControllerServer(driver, driver.config.StorageServiceManager, &GCSDriverFeatureOptions{FeatureGCSFuseProfiles: &FeatureGCSFuseProfiles{}})
	if err != nil {
		t.Fatalf("newControllerServer failed: %v", err)
	}
	return cs
}

func TestCreateVolume(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		req       *csi.CreateVolumeRequest
		resp      *csi.CreateVolumeResponse
		expectErr error
	}{
		{
			name: "valid defaults",
			req: &csi.CreateVolumeRequest{
				Name: testVolumeID,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Secrets: map[string]string{
					"projectID":               "test-project",
					"serviceAccountName":      "test-sa-name",
					"serviceAccountNamespace": "test-sa-namespace",
				},
			},
			resp: &csi.CreateVolumeResponse{
				Volume: &csi.Volume{
					CapacityBytes: 1 * util.MiB,
					VolumeId:      testVolumeID,
				},
			},
		},
		{
			name: "empty name",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
			},
			expectErr: status.Error(codes.InvalidArgument, "CreateVolume name must be provided"),
		},
	}

	for _, test := range cases {
		cs := initTestController(t)
		resp, err := cs.CreateVolume(context.TODO(), test.req)
		if test.expectErr == nil && err != nil {
			t.Errorf("test %q failed:\ngot error %q,\nexpected error nil", test.name, err)
		}
		if test.expectErr != nil && !errors.Is(err, test.expectErr) {
			t.Errorf("test %q failed:\ngot error %q,\nexpected error %q", test.name, err, test.expectErr)
		}
		if !reflect.DeepEqual(resp, test.resp) {
			t.Errorf("test %q failed:\ngot resp %+v,\nexpected resp %+v", test.name, resp, test.resp)
		}
	}
}

func TestDeleteVolume(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		req       *csi.DeleteVolumeRequest
		resp      *csi.DeleteVolumeResponse
		expectErr error
	}{
		{
			name: "valid",
			req: &csi.DeleteVolumeRequest{
				VolumeId: testVolumeID,
				Secrets: map[string]string{
					"projectID":               "test-project",
					"serviceAccountName":      "test-sa-name",
					"serviceAccountNamespace": "test-sa-namespace",
				},
			},
			resp: &csi.DeleteVolumeResponse{},
		},
		{
			name: "invalid id",
			req: &csi.DeleteVolumeRequest{
				VolumeId: "abc",
				Secrets: map[string]string{
					"projectID":               "test-project",
					"serviceAccountName":      "test-sa-name",
					"serviceAccountNamespace": "test-sa-namespace",
				},
			},
			resp: &csi.DeleteVolumeResponse{},
		},
		{
			name:      "empty id",
			req:       &csi.DeleteVolumeRequest{},
			expectErr: status.Error(codes.InvalidArgument, "DeleteVolume volumeID must be provided"),
		},
	}

	for _, test := range cases {
		cs := initTestController(t)
		resp, err := cs.DeleteVolume(context.TODO(), test.req)
		if test.expectErr == nil && err != nil {
			t.Errorf("test %q failed:\ngot error %q,\nexpected error nil", test.name, err)
		}
		if test.expectErr != nil && !errors.Is(err, test.expectErr) {
			t.Errorf("test %q failed:\ngot error %q,\nexpected error %q", test.name, err, test.expectErr)
		}
		if !reflect.DeepEqual(resp, test.resp) {
			t.Errorf("test %q failed:\ngot resp %+v,\nexpected resp %+v", test.name, resp, test.resp)
		}
	}
}

func TestValidateVolumeCapabilitiesInvalidBucketName(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		req  *csi.ValidateVolumeCapabilitiesRequest
	}{
		{
			name: "empty_volume_id",
			req: &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "",
				VolumeCapabilities: []*csi.VolumeCapability{testVolumeCapability},
			},
		},
		{
			name: "pv_short_flag",
			req: &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "-o",
				VolumeCapabilities: []*csi.VolumeCapability{testVolumeCapability},
			},
		},
		{
			name: "pv_long_flag",
			req: &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "--target=/tmp",
				VolumeCapabilities: []*csi.VolumeCapability{testVolumeCapability},
			},
		},
		{
			name: "pv_flag_with_colon_suffix",
			req: &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "--target=/tmp:12345",
				VolumeCapabilities: []*csi.VolumeCapability{testVolumeCapability},
			},
		},
		{
			name: "pv_uppercase",
			req: &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "My-Bucket",
				VolumeCapabilities: []*csi.VolumeCapability{testVolumeCapability},
			},
		},
		{
			name: "pv_path_traversal",
			req: &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "../other",
				VolumeCapabilities: []*csi.VolumeCapability{testVolumeCapability},
			},
		},
		{
			name: "pv_too_short",
			req: &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "ab",
				VolumeCapabilities: []*csi.VolumeCapability{testVolumeCapability},
			},
		},
		{
			name: "ephemeral_long_flag",
			req: &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "--target=/tmp",
				VolumeContext:      map[string]string{VolumeContextKeyEphemeral: util.TrueStr},
				VolumeCapabilities: []*csi.VolumeCapability{testVolumeCapability},
			},
		},
		{
			name: "ephemeral_colon_suffix_not_stripped",
			req: &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           "my-bucket:12345",
				VolumeContext:      map[string]string{VolumeContextKeyEphemeral: util.TrueStr},
				VolumeCapabilities: []*csi.VolumeCapability{testVolumeCapability},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cs := initTestController(t)
			resp, err := cs.ValidateVolumeCapabilities(t.Context(), tc.req)
			if err == nil {
				t.Fatalf("ValidateVolumeCapabilities(%q) = %+v, nil; want InvalidArgument error", tc.req.GetVolumeId(), resp)
			}
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Errorf("ValidateVolumeCapabilities(%q) code = %v, want %v (err: %v)", tc.req.GetVolumeId(), got, codes.InvalidArgument, err)
			}
		})
	}
}

func TestValidateVolumeCapabilitiesValidBucketName(t *testing.T) {
	t.Parallel()

	secrets := map[string]string{
		"projectID":               "test-project",
		"serviceAccountName":      "test-sa-name",
		"serviceAccountNamespace": "test-sa-namespace",
	}

	testCases := []struct {
		name       string
		bucketName string
		volumeID   string
	}{
		{
			name:       "standard_bucket",
			bucketName: testVolumeID,
			volumeID:   testVolumeID,
		},
		{
			name:       "bucket_with_colon_suffix",
			bucketName: testVolumeID,
			volumeID:   testVolumeID + ":12345",
		},
		{
			name:       "dynamic_mount_sentinel",
			bucketName: "_",
			volumeID:   "_",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cs := initTestController(t)
			if _, err := cs.CreateVolume(t.Context(), &csi.CreateVolumeRequest{
				Name:               tc.bucketName,
				VolumeCapabilities: []*csi.VolumeCapability{testVolumeCapability},
				Secrets:            secrets,
			}); err != nil {
				t.Fatalf("CreateVolume(%q) setup failed: %v", tc.bucketName, err)
			}

			resp, err := cs.ValidateVolumeCapabilities(t.Context(), &csi.ValidateVolumeCapabilitiesRequest{
				VolumeId:           tc.volumeID,
				VolumeCapabilities: []*csi.VolumeCapability{testVolumeCapability},
				Secrets:            secrets,
			})
			if err != nil {
				t.Fatalf("ValidateVolumeCapabilities(%q) unexpected error: %v", tc.volumeID, err)
			}
			if resp.GetConfirmed() == nil {
				t.Errorf("ValidateVolumeCapabilities(%q).Confirmed = nil, want non-nil", tc.volumeID)
			}
		})
	}
}
