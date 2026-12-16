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

package sidecarmounter

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMountNilConfig(t *testing.T) {
	t.Parallel()

	err := New("true").Mount(t.Context(), nil)
	if err == nil {
		t.Fatal("Mount(nil) = nil, want Internal error")
	}
	if got := status.Code(err); got != codes.Internal {
		t.Errorf("Mount(nil) code = %v, want %v (err: %v)", got, codes.Internal, err)
	}
}

func TestMountInvalidBucketName(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name       string
		bucketName string
	}{
		{name: "empty", bucketName: ""},
		{name: "short_flag", bucketName: "-o"},
		{name: "long_flag", bucketName: "--key-file=/tmp/key"},
		{name: "uppercase", bucketName: "My-Bucket"},
		{name: "path_separator", bucketName: "bucket/sub"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tempDir := t.TempDir()
			mc := &MountConfig{
				BucketName: tc.bucketName,
				VolumeName: "test-volume",
				TempDir:    tempDir,
				BufferDir:  filepath.Join(tempDir, "buffer"),
				CacheDir:   filepath.Join(tempDir, "cache"),
			}

			mounter := New("true")
			err := mounter.Mount(t.Context(), mc)
			if err == nil {
				t.Fatalf("Mount(bucket=%q) = nil, want InvalidArgument error", tc.bucketName)
			}
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Errorf("Mount(bucket=%q) code = %v, want %v (err: %v)", tc.bucketName, got, codes.InvalidArgument, err)
			}
		})
	}
}

// TestMountTerminatesOptionParsing verifies that "--" precedes the positional arguments passed to gcsfuse.
func TestMountTerminatesOptionParsing(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	argsFile := filepath.Join(tempDir, "args")
	fakeGCSFuse := filepath.Join(tempDir, "gcsfuse")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %s.tmp && mv %s.tmp %s\n", argsFile, argsFile, argsFile)
	if err := os.WriteFile(fakeGCSFuse, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake gcsfuse: %v", err)
	}
	devNull, err := syscall.Open(os.DevNull, syscall.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}

	mc := &MountConfig{
		FileDescriptor:  devNull,
		BucketName:      "my-bucket",
		VolumeName:      "test-volume",
		TempDir:         tempDir,
		BufferDir:       filepath.Join(tempDir, "buffer"),
		CacheDir:        filepath.Join(tempDir, "cache"),
		ErrWriter:       NewErrorWriter(filepath.Join(tempDir, "error")),
		FlagMap:         map[string]string{"foreground": ""},
		GcsFuseNumaNode: -1,
	}
	mounter := New(fakeGCSFuse)
	if err := mounter.Mount(t.Context(), mc); err != nil {
		t.Fatalf("Mount() unexpected error: %v", err)
	}
	mounter.WaitGroup.Wait()

	got, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read recorded args: %v", err)
	}
	if want := "--foreground\n--\nmy-bucket\n/dev/fd/3\n"; string(got) != want {
		t.Errorf("gcsfuse args = %q, want %q", string(got), want)
	}
}
