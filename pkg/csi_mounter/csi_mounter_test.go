/*
Copyright 2026 The Kubernetes Authors.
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

package csimounter

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/cloud_provider/clientset"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles"
	sidecarmounter "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/sidecar_mounter"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/mount-utils"
)

func TestCleanupSocketSymlinkBypass(t *testing.T) {
	t.Parallel()

	t.Run("does not unlink host file when .volumes is swapped for symlink", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		fuseSocketDir := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "vhvol"

		victimVol := filepath.Join(base, "victim", volName)
		if err := os.MkdirAll(victimVol, 0o750); err != nil {
			t.Fatalf("mkdir victimVol: %v", err)
		}
		victimSocket := filepath.Join(victimVol, socketName)
		if err := os.WriteFile(victimSocket, []byte("host-socket"), 0o600); err != nil {
			t.Fatalf("write victim socket: %v", err)
		}

		emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			t.Fatalf("mkdir emptyDirRoot: %v", err)
		}
		if err := os.Symlink(filepath.Join(base, "victim"), filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir)); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}

		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")
		emptyDirVolPath := filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir, volName)
		socketBasePath := util.GetSocketBasePath(podUID, volName, fuseSocketDir)
		if err := os.Symlink(emptyDirVolPath, socketBasePath); err != nil {
			t.Fatalf("create driver socketBasePath symlink: %v", err)
		}

		m := &Mounter{fuseSocketDir: fuseSocketDir}
		m.CleanupSocket(targetPath)

		if _, err := os.Lstat(victimSocket); err != nil {
			t.Fatalf("CleanupSocket unlinked host file through symlinked .volumes: %v", err)
		}
		if _, err := os.Lstat(socketBasePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected driver socketBasePath symlink to be removed, stat err=%v", err)
		}
	})

	t.Run("cleans up legitimate socket and socketBasePath symlink", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		fuseSocketDir := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "vhvol"

		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")
		emptyDirVolPath, err := util.PrepareEmptyDir(targetPath, true)
		if err != nil {
			t.Fatalf("PrepareEmptyDir: %v", err)
		}
		sockFile := filepath.Join(emptyDirVolPath, socketName)
		if err := os.WriteFile(sockFile, []byte("sock"), 0o600); err != nil {
			t.Fatalf("write sockFile: %v", err)
		}
		socketBasePath := util.GetSocketBasePath(podUID, volName, fuseSocketDir)
		if err := os.Symlink(emptyDirVolPath, socketBasePath); err != nil {
			t.Fatalf("create socketBasePath symlink: %v", err)
		}

		m := &Mounter{fuseSocketDir: fuseSocketDir}
		m.CleanupSocket(targetPath)

		if _, err := os.Lstat(sockFile); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected legitimate socket file to be removed, stat err=%v", err)
		}
		if _, err := os.Lstat(socketBasePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected socketBasePath symlink to be removed, stat err=%v", err)
		}
	})
}

func TestCreateSocketSymlinkBypassAndHappyPath(t *testing.T) {
	// Override fchown/fchownat seams so tests work without CAP_CHOWN while
	// still asserting the exact fd-pinned bind and symlink protections.
	origFchown := fchownFunc
	origFchownat := fchownatFunc
	fchownFunc = func(fd int, uid, gid int) error { return nil }
	fchownatFunc = func(dirfd int, path string, uid, gid, flags int) error { return nil }
	t.Cleanup(func() {
		fchownFunc = origFchown
		fchownatFunc = origFchownat
	})

	t.Run("rejects symlinked .volumes before socket bind or chown", func(t *testing.T) {
		base := t.TempDir()
		fuseSocketDir := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "vhvol"

		hostVictim := filepath.Join(base, "host-victim")
		if err := os.MkdirAll(filepath.Join(hostVictim, volName), 0o750); err != nil {
			t.Fatalf("mkdir hostVictim: %v", err)
		}
		emptyDirRoot := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName)
		if err := os.MkdirAll(emptyDirRoot, 0o750); err != nil {
			t.Fatalf("mkdir emptyDirRoot: %v", err)
		}
		if err := os.Symlink(hostVictim, filepath.Join(emptyDirRoot, util.EmptyDirVolumesSubdir)); err != nil {
			t.Fatalf("symlink .volumes: %v", err)
		}

		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")
		m := &Mounter{fuseSocketDir: fuseSocketDir}
		l, err := m.createSocket(targetPath, "[test]")
		if l != nil {
			_ = l.Close()
		}
		if err == nil || !util.IsSymlinkError(err) {
			t.Fatalf("expected symlink error from createSocket, got: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(hostVictim, volName, socketName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("socket was planted inside host victim directory through symlink (statErr=%v)", statErr)
		}
	})

	t.Run("rejects symlinked volume directory before socket bind", func(t *testing.T) {
		base := t.TempDir()
		fuseSocketDir := t.TempDir()
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "vhvol"

		hostVictim := filepath.Join(base, "host-victim")
		if err := os.MkdirAll(hostVictim, 0o750); err != nil {
			t.Fatalf("mkdir hostVictim: %v", err)
		}
		volumesDir := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir)
		if err := os.MkdirAll(volumesDir, 0o750); err != nil {
			t.Fatalf("mkdir volumesDir: %v", err)
		}
		if err := os.Symlink(hostVictim, filepath.Join(volumesDir, volName)); err != nil {
			t.Fatalf("symlink volName: %v", err)
		}

		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")
		m := &Mounter{fuseSocketDir: fuseSocketDir}
		l, err := m.createSocket(targetPath, "[test]")
		if l != nil {
			_ = l.Close()
		}
		if err == nil || !util.IsSymlinkError(err) {
			t.Fatalf("expected symlink error from createSocket, got: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(hostVictim, socketName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("socket was planted inside host victim directory through volume symlink (statErr=%v)", statErr)
		}
	})

	t.Run("binds via /proc/self/fd and accepts client connection", func(t *testing.T) {
		base := t.TempDir()
		// Keep fuseSocketDir short so the test client's net.Dial path stays under
		// the 108-byte AF_UNIX sun_path limit (matching /sockets in production).
		fuseSocketDir, err := os.MkdirTemp("/tmp", "s-")
		if err != nil {
			t.Fatalf("MkdirTemp fuseSocketDir: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(fuseSocketDir) })
		podUID := "d2013878-3d56-45f9-89ec-0826612c89b6"
		volName := "valid-vol"
		targetPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~csi", volName, "mount")

		// Seed stale files to verify createSocket cleans them via pinned volDirFd.
		emptyDirVolPath := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir, volName)
		if err := os.MkdirAll(emptyDirVolPath, 0o750); err != nil {
			t.Fatalf("mkdir emptyDirVolPath: %v", err)
		}
		staleFiles := []string{util.ConfigFileName, util.ErrorFileName, util.ReadyFileName, util.GCSFuseKernelParamsFileName}
		for _, f := range staleFiles {
			if err := os.WriteFile(filepath.Join(emptyDirVolPath, f), []byte("stale"), 0o600); err != nil {
				t.Fatalf("write stale %q: %v", f, err)
			}
		}

		m := &Mounter{fuseSocketDir: fuseSocketDir}
		l, err := m.createSocket(targetPath, "[test]")
		if err != nil {
			t.Fatalf("createSocket failed on valid path: %v", err)
		}
		defer func() {
			_ = l.Close()
			m.CleanupSocket(targetPath)
		}()

		for _, f := range staleFiles {
			if _, statErr := os.Lstat(filepath.Join(emptyDirVolPath, f)); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("expected stale file %q to be deleted by createSocket, statErr=%v", f, statErr)
			}
		}

		socketBasePath := util.GetSocketBasePath(podUID, volName, fuseSocketDir)
		clientConn, err := net.Dial("unix", filepath.Join(socketBasePath, socketName))
		if err != nil {
			t.Fatalf("failed to connect to bound Unix socket: %v", err)
		}
		defer clientConn.Close()

		serverConn, err := l.Accept()
		if err != nil {
			t.Fatalf("listener Accept failed: %v", err)
		}
		_ = serverConn.Close()

		// Verify socket inode exists inside emptyDir and is a real Unix socket.
		emptyDirSocket := filepath.Join(base, "var/lib/kubelet/pods", podUID, "volumes/kubernetes.io~empty-dir", util.SidecarContainerTmpVolumeName, util.EmptyDirVolumesSubdir, volName, socketName)
		var st unix.Stat_t
		if err := unix.Lstat(emptyDirSocket, &st); err != nil {
			t.Fatalf("lstat socket: %v", err)
		}
		if (st.Mode & unix.S_IFMT) != unix.S_IFSOCK {
			t.Fatalf("expected S_IFSOCK at %q, got mode %#o", emptyDirSocket, st.Mode)
		}
	})
}

func newTestV2Profile(t *testing.T, volName, locationType, ephemeralStorage string, userOpts ...string) (*profiles.ProfileConfig, []string) {
	t.Helper()
	fakeClient := clientset.NewFakeClientset()
	fakeClient.CreateNode(clientset.FakeNodeConfig{
		Annotations: map[string]string{clientset.GkeAppliedNodeLabelsAnnotationKey: "cloud.google.com/gke-ephemeral-storage-local-ssd=true"},
		Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("100Mi"), corev1.ResourceEphemeralStorage: resource.MustParse(ephemeralStorage),
			corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
		}},
	})
	fakeClient.CreatePod(clientset.FakePodConfig{Name: "test-pod", Namespace: "test-ns"})
	fakeClient.CreatePV(clientset.FakePVConfig{Name: volName, SCName: "gcsfusecsi-training"})
	fakeClient.CreateSC(clientset.FakeSCConfig{
		Name: "gcsfusecsi-training", Labels: map[string]string{"gke-gcsfuse/profile": util.TrueStr},
		Parameters: map[string]string{"fuseFileCacheMediumPriority": "gpu:lssd", "fuseEphemeralStorageAllocatableFactor": "1.0", "fuseMemoryAllocatableFactor": "1.0"},
	})
	pod, err := fakeClient.GetPod("test-ns", "test-pod")
	if err != nil {
		t.Fatalf("GetPod() error = %v", err)
	}
	cfg, err := profiles.BuildProfileConfig(&profiles.BuildProfileConfigParams{
		VolumeName: volName, ContainerName: webhook.GcsFuseSidecarName,
		TargetPath: filepath.Join("/var/lib/kubelet/pods/pod-1/volumes/kubernetes.io~csi", volName, "mount"),
		Clientset:  fakeClient, NodeName: "test-gpu-node", Pod: pod, EnableProfilesV2: true,
	})
	if err != nil {
		t.Fatalf("BuildProfileConfig() error = %v", err)
	}
	cfg.SetBucketLocationType(locationType)
	opts, err := cfg.MergeRecommendedMountOptionsOnMissingKeys(userOpts)
	if err != nil {
		t.Fatalf("MergeRecommendedMountOptionsOnMissingKeys() error = %v", err)
	}
	_, sidecarOpts, _, _, err := util.PrepareSidecarMountOptions(opts)
	if err != nil {
		t.Fatalf("PrepareSidecarMountOptions() error = %v", err)
	}
	return cfg, sidecarOpts
}

func TestStartAcceptConnProfileCacheSplit(t *testing.T) {
	t.Parallel()

	type volSpec struct {
		podID, name, sockName, locationType string
		userOpts, wantOpts                  []string
		nonProfile, closeBeforeDial         bool
		wantNoMediumFlag                    bool
	}

	testCases := []struct {
		name           string
		concurrentDial bool
		volumes        []volSpec
	}{
		{name: "single V2 LSSD volume - should keep full stat and LSSD budgets", volumes: []volSpec{
			{name: "vol-1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:100", "file-cache:max-size-mb:200"}},
		}},
		{name: "two V2 LSSD and one non-profile volume - should split only across profile volumes", volumes: []volSpec{
			{name: "vol-1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:50", "file-cache:max-size-mb:100"}},
			{name: "vol-plain", nonProfile: true, wantOpts: []string{"file-cache:max-size-mb:0"}},
			{name: "vol-2", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:50", "file-cache:max-size-mb:100"}},
		}},
		{name: "two regional LSSD and one zonal volume - should split stat cache 3 ways and LSSD 2 ways", volumes: []volSpec{
			{name: "vol-1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:100"}},
			{name: "vol-zonal", locationType: "zone", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:0"}},
			{name: "vol-2", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:100"}},
		}},
		{name: "two finite LSSD overrides and one LSSD volume - should sum overrides then subtract", volumes: []volSpec{
			{name: "vol-o1", userOpts: []string{"file-cache:max-size-mb:50"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:50"}},
			{name: "vol-o2", userOpts: []string{"file-cache:max-size-mb:40"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:40"}},
			{name: "vol-1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:110"}},
		}},
		{name: "same override volume registered twice - should not double-subtract overrides", volumes: []volSpec{
			{name: "vol-o", sockName: "vol-o-a", userOpts: []string{"metadata-cache:stat-cache-max-size-mb:30", "file-cache:max-size-mb:50"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:30", "file-cache:max-size-mb:50"}},
			{name: "vol-o", sockName: "vol-o-b", userOpts: []string{"metadata-cache:stat-cache-max-size-mb:30", "file-cache:max-size-mb:50"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:30", "file-cache:max-size-mb:50"}},
			{name: "vol-1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:70", "file-cache:max-size-mb:150"}},
		}},
		{name: "finite LSSD override and two LSSD volumes - should subtract override then split remainder", volumes: []volSpec{
			{name: "vol-override", userOpts: []string{"file-cache:max-size-mb:50"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:50"}},
			{name: "vol-1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:75"}},
			{name: "vol-2", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:75"}},
		}},
		{name: "finite LSSD override exceeding budget and LSSD volume - should keep override and disable file cache on the LSSD volume", volumes: []volSpec{
			{name: "vol-override", userOpts: []string{"file-cache:max-size-mb:250"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:50", "file-cache:max-size-mb:250"}},
			{name: "vol-1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:50", "file-cache:max-size-mb:0"}, wantNoMediumFlag: true},
		}},
		{name: "infinite LSSD override and two LSSD volumes - should keep infinite override and split LSSD volumes", volumes: []volSpec{
			{name: "vol-inf", userOpts: []string{"file-cache:max-size-mb:-1"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:-1"}},
			{name: "vol-1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:100"}},
			{name: "vol-2", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:100"}},
		}},
		{name: "finite stat cache overrides and two stat cache volumes - should sum overrides then split remainder", volumes: []volSpec{
			{name: "vol-o1", locationType: "zone", userOpts: []string{"metadata-cache:stat-cache-max-size-mb:20"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:20"}},
			{name: "vol-o2", locationType: "zone", userOpts: []string{"metadata-cache:stat-cache-max-size-mb:10"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:10"}},
			{name: "vol-1", locationType: "zone", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:35"}},
			{name: "vol-2", locationType: "zone", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:35"}},
		}},
		{name: "zero and infinite stat cache overrides with two stat cache volumes - should ignore zero and split remaining", volumes: []volSpec{
			{name: "vol-zero", locationType: "zone", userOpts: []string{"metadata-cache:stat-cache-max-size-mb:0"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:0"}},
			{name: "vol-inf", locationType: "zone", userOpts: []string{"metadata-cache:stat-cache-max-size-mb:-1"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:-1"}},
			{name: "vol-1", locationType: "zone", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:50"}},
			{name: "vol-2", locationType: "zone", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:50"}},
		}},
		{name: "finite stat cache override exceeding budget - should disable stat cache on sibling", volumes: []volSpec{
			{name: "vol-big", locationType: "zone", userOpts: []string{"metadata-cache:stat-cache-max-size-mb:120"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:120"}},
			{name: "vol-1", locationType: "zone", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:0"}},
		}},
		{name: "mixed cross-cache overrides - should subtract each override from its own budget only", volumes: []volSpec{
			{name: "vol-stat-override", userOpts: []string{"metadata-cache:stat-cache-max-size-mb:40"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:40", "file-cache:max-size-mb:150"}},
			{name: "vol-lssd-override", userOpts: []string{"file-cache:max-size-mb:50"}, wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:60", "file-cache:max-size-mb:50"}},
		}},
		{name: "three V2 volumes dialing sequentially - should all receive one-third budgets", volumes: []volSpec{
			{name: "vol-1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:67"}},
			{name: "vol-2", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:67"}},
			{name: "vol-3", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:67"}},
		}},
		{name: "three V2 volumes dialing concurrently - should all receive one-third budgets", concurrentDial: true, volumes: []volSpec{
			{name: "vol-1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:67"}},
			{name: "vol-2", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:67"}},
			{name: "vol-3", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:34", "file-cache:max-size-mb:67"}},
		}},
		{name: "two pods on same mounter - should keep counts and cleanup isolated", volumes: []volSpec{
			{podID: "pod-a", name: "vol-a1", sockName: "a1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:50", "file-cache:max-size-mb:100"}},
			{podID: "pod-b", name: "vol-b1", sockName: "b1", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:100", "file-cache:max-size-mb:200"}},
			{podID: "pod-a", name: "vol-a2", sockName: "a2", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:50", "file-cache:max-size-mb:100"}},
		}},
		{name: "same volume registered twice - should deduplicate count and clean up when both exit", volumes: []volSpec{
			{name: "vol-1", sockName: "vol-1-a", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:100", "file-cache:max-size-mb:200"}},
			{name: "vol-1", sockName: "vol-1-b", wantOpts: []string{"metadata-cache:stat-cache-max-size-mb:100", "file-cache:max-size-mb:200"}},
		}},
		{name: "listener closed before sidecar connects - should clean up podProfiles state", volumes: []volSpec{
			{name: "vol-1", closeBeforeDial: true},
		}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sockDir, err := os.MkdirTemp("/tmp", "s-")
			if err != nil {
				t.Fatalf("MkdirTemp() error = %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

			m := &Mounter{}
			type runningVol struct {
				spec     volSpec
				sockPath string
				listener net.Listener
				done     chan struct{}
			}
			var running []runningVol

			// Phase 1: simulate all NodePublishVolume calls registering before the sidecar starts.
			for _, v := range tc.volumes {
				podID, sockName, loc := v.podID, v.sockName, v.locationType
				if podID == "" {
					podID = "pod-uid-1"
				}
				if sockName == "" {
					sockName = v.name
				}
				if loc == "" {
					loc = "region"
				}
				sockPath := filepath.Join(sockDir, sockName+".sock")
				l, err := net.Listen("unix", sockPath)
				if err != nil {
					t.Fatalf("net.Listen(%q) error = %v", sockPath, err)
				}
				t.Cleanup(func() { _ = l.Close() })

				pr, pw, err := os.Pipe()
				if err != nil {
					t.Fatalf("os.Pipe() error = %v", err)
				}
				t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })

				var prof *profiles.ProfileConfig
				var sidecarOpts []string
				var preMarshaled []byte
				if v.nonProfile {
					sidecarOpts = []string{"file-cache:max-size-mb:0"}
				} else {
					prof, sidecarOpts = newTestV2Profile(t, v.name, loc, "200Mi", v.userOpts...)
					if prof.NeedsPodCacheTracking() {
						m.addProfileVolume(podID, v.name, prof)
					} else {
						prof = nil
					}
				}
				if !needsDeferredSplit(prof) {
					preMarshaled, err = json.Marshal(sidecarmounter.MountConfig{BucketName: "bucket-" + v.name, Options: sidecarOpts})
					if err != nil {
						t.Fatalf("json.Marshal() error = %v", err)
					}
				}

				_, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func(l net.Listener, v volSpec, podID string, opts []string, prof *profiles.ProfileConfig, msg []byte, fd int, cancel context.CancelFunc, done chan struct{}) {
					defer close(done)
					defer l.Close()
					m.startAcceptConn(l, "[test]", "bucket-"+v.name, podID, opts, prof, msg, fd, cancel)
				}(l, v, podID, sidecarOpts, prof, preMarshaled, int(pr.Fd()), cancel, done)

				running = append(running, runningVol{spec: v, sockPath: sockPath, listener: l, done: done})
			}

			dialAndCheck := func(rv runningVol) {
				if rv.spec.closeBeforeDial {
					_ = rv.listener.Close()
					<-rv.done
					return
				}
				conn, err := net.Dial("unix", rv.sockPath)
				if err != nil {
					t.Errorf("net.Dial(%q) error = %v", rv.sockPath, err)
					return
				}
				recvFD, rawMsg, err := util.RecvMsg(conn)
				_ = conn.Close()
				if err != nil {
					t.Errorf("RecvMsg(%q) error = %v", rv.spec.name, err)
					return
				}
				if recvFD >= 0 {
					_ = syscall.Close(recvFD)
				}
				var mc sidecarmounter.MountConfig
				if err := json.Unmarshal(rawMsg, &mc); err != nil {
					t.Errorf("json.Unmarshal(%q) error = %v", rv.spec.name, err)
					return
				}
				for _, wantOpt := range rv.spec.wantOpts {
					if !slices.Contains(mc.Options, wantOpt) {
						t.Errorf("volume %s: expected option %q in %v", rv.spec.name, wantOpt, mc.Options)
					}
				}
				if rv.spec.wantNoMediumFlag && slices.Contains(mc.Options, "file-cache-medium=lssd") {
					t.Errorf("volume %s: expected file-cache-medium=lssd to be removed in %v", rv.spec.name, mc.Options)
				}
				<-rv.done
			}

			// Phase 2: simulate the sidecar connecting to each volume.
			if tc.concurrentDial {
				var wg sync.WaitGroup
				for _, rv := range running {
					wg.Add(1)
					go func(rv runningVol) {
						defer wg.Done()
						dialAndCheck(rv)
					}(rv)
				}
				wg.Wait()
			} else {
				for _, rv := range running {
					dialAndCheck(rv)
				}
			}

			m.profileMu.Lock()
			remaining := len(m.podProfiles)
			m.profileMu.Unlock()
			if remaining != 0 {
				t.Errorf("expected podProfiles map to be empty after listeners exit, got %d entries", remaining)
			}
		})
	}
}

type spyForceMounter struct {
	*mount.FakeMounter
	mountCalled bool
}

func (s *spyForceMounter) MountSensitiveWithoutSystemdWithMountFlags(source, target, fstype string, options, sensitiveOptions, mountFlags []string) error {
	s.mountCalled = true
	return s.FakeMounter.MountSensitiveWithoutSystemdWithMountFlags(source, target, fstype, options, sensitiveOptions, mountFlags)
}

func (s *spyForceMounter) UnmountWithForce(target string, _ time.Duration) error {
	return s.FakeMounter.Unmount(target)
}

func TestMounterMountValidation(t *testing.T) {
	t.Parallel()

	const validTarget = "/var/lib/kubelet/pods/test-pod/volumes/kubernetes.io~csi/test-vol/mount"

	testCases := []struct {
		name   string
		source string
		target string
	}{
		{name: "empty_source", source: "", target: validTarget},
		{name: "source_short_flag", source: "-o", target: validTarget},
		{name: "source_long_flag", source: "--target=/tmp", target: validTarget},
		{name: "source_short_flag_with_path", source: "-T/tmp/custom", target: validTarget},
		{name: "source_uppercase", source: "My-Bucket", target: validTarget},
		{name: "source_path_separator", source: "bucket/sub", target: validTarget},
		{name: "source_colon_suffix", source: "my-bucket:12345", target: validTarget},
		{name: "source_too_short", source: "ab", target: validTarget},
		{name: "empty_target", source: "my-bucket", target: ""},
		{name: "relative_target", source: "my-bucket", target: "relative/mount"},
		{name: "dot_relative_target", source: "my-bucket", target: "./mount"},
		{name: "flag_like_target", source: "my-bucket", target: "--target=/tmp"},
		{name: "short_flag_target_with_dynamic_source", source: "_", target: "-a"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spy := &spyForceMounter{FakeMounter: mount.NewFakeMounter(nil)}
			m := &Mounter{MounterForceUnmounter: spy}

			if err := m.Mount(tc.source, tc.target, "fuse", nil); err == nil {
				t.Errorf("Mount(%q, %q) = nil, want non-nil error", tc.source, tc.target)
			}
			if spy.mountCalled {
				t.Errorf("Mount(%q, %q) invoked underlying mount binary, want rejected before mount", tc.source, tc.target)
			}

			spy.mountCalled = false
			if err := m.MountWithProfile(tc.source, tc.target, "fuse", nil, nil); err == nil {
				t.Errorf("MountWithProfile(%q, %q) = nil, want non-nil error", tc.source, tc.target)
			}
			if spy.mountCalled {
				t.Errorf("MountWithProfile(%q, %q) invoked underlying mount binary, want rejected before mount", tc.source, tc.target)
			}
		})
	}
}

func TestMounterMountWithProfileRejectsInvalidInputs(t *testing.T) {
	t.Parallel()

	const validTarget = "/var/lib/kubelet/pods/pod-1/volumes/kubernetes.io~csi/test-vol/mount"

	testCases := []struct {
		name   string
		source string
		target string
	}{
		{name: "invalid_source_flag", source: "--target=/tmp", target: validTarget},
		{name: "invalid_source_colon_suffix", source: "my-bucket:12345", target: validTarget},
		{name: "invalid_target_relative", source: "my-bucket", target: "relative/mount"},
		{name: "invalid_target_flag", source: "my-bucket", target: "-a"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			profile, opts := newTestV2Profile(t, "test-vol", "region", "200Mi")
			if !profile.NeedsPodCacheTracking() {
				t.Fatal("newTestV2Profile() produced profile with NeedsPodCacheTracking() == false, want true")
			}

			spy := &spyForceMounter{FakeMounter: mount.NewFakeMounter(nil)}
			m := &Mounter{MounterForceUnmounter: spy}

			if err := m.MountWithProfile(tc.source, tc.target, "fuse", opts, profile); err == nil {
				t.Errorf("MountWithProfile(%q, %q) = nil, want non-nil error", tc.source, tc.target)
			}
			if spy.mountCalled {
				t.Errorf("MountWithProfile(%q, %q) invoked underlying mount binary, want rejected before mount", tc.source, tc.target)
			}
			if len(m.podProfiles) != 0 {
				t.Errorf("MountWithProfile(%q, %q) recorded podProfiles %+v, want empty", tc.source, tc.target, m.podProfiles)
			}
		})
	}
}
