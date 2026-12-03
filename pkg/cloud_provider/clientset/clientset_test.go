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

package clientset

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func TestConfigurePodLister(t *testing.T) {
	t.Parallel()

	var wantFSGroup int64 = 1000
	wantSA := "custom-sa"
	wantAnnotations := map[string]string{
		"traffic.sidecar.istio.io/excludeOutboundPorts":    "443",
		"traffic.sidecar.istio.io/excludeOutboundIPRanges": "169.254.169.254/32,34.126.0.0/18",
	}
	wantInitContainerNames := []string{webhook.GcsFuseSidecarName, "istio-init"}

	testPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-pod",
			Namespace:   "test-ns",
			Annotations: wantAnnotations,
		},
		Spec: corev1.PodSpec{
			NodeName:           "test-node",
			HostNetwork:        true,
			ServiceAccountName: wantSA,
			SecurityContext: &corev1.PodSecurityContext{
				FSGroup: ptr.To(wantFSGroup),
			},
			Containers: []corev1.Container{
				{Name: webhook.GcsFuseSidecarName, Image: "sidecar-regular-container-image"},
				{Name: "app", Image: "app-image-should-be-trimmed"},
			},
			InitContainers: []corev1.Container{
				{Name: webhook.GcsFuseSidecarName, Image: "sidecar-image"},
				{Name: "istio-init", Image: "istio-proxyv2-image"},
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(testPod)
	c := &Clientset{
		k8sClients:    fakeClient,
		runController: false,
	}

	c.ConfigurePodLister(t.Context(), "test-node", nil)

	gotPod, err := c.GetPod("test-ns", "test-pod")
	if err != nil {
		t.Fatalf("c.GetPod unexpected error: %v", err)
	}

	if gotPod.Spec.ServiceAccountName != wantSA {
		t.Errorf("got ServiceAccountName %q, want %q", gotPod.Spec.ServiceAccountName, wantSA)
	}

	if gotPod.Spec.SecurityContext == nil || gotPod.Spec.SecurityContext.FSGroup == nil || *gotPod.Spec.SecurityContext.FSGroup != wantFSGroup {
		t.Errorf("got SecurityContext %+v, want FSGroup %d", gotPod.Spec.SecurityContext, wantFSGroup)
	}

	foundRegularSidecar := false
	foundAppContainer := false
	for _, cont := range gotPod.Spec.Containers {
		if cont.Name == webhook.GcsFuseSidecarName {
			foundRegularSidecar = true
			if cont.Image != "sidecar-regular-container-image" {
				t.Errorf("got regular sidecar image %q, want %q", cont.Image, "sidecar-regular-container-image")
			}
		}
		if cont.Name == "app" {
			foundAppContainer = true
			if cont.Image != "" {
				t.Errorf("got app container image %q, want empty string (trimmed)", cont.Image)
			}
		}
	}
	if !foundRegularSidecar {
		t.Errorf("expected non-native sidecar in Spec.Containers to be preserved")
	}
	if !foundAppContainer {
		t.Errorf("expected app container in Spec.Containers to be present")
	}

	if diff := cmp.Diff(wantAnnotations, gotPod.Annotations); diff != "" {
		t.Errorf("got Annotations mismatch (-want +got):\n%s", diff)
	}

	if !gotPod.Spec.HostNetwork {
		t.Errorf("got HostNetwork %v, want true", gotPod.Spec.HostNetwork)
	}

	gotInitContainerNames := make([]string, 0, len(gotPod.Spec.InitContainers))
	for _, cont := range gotPod.Spec.InitContainers {
		gotInitContainerNames = append(gotInitContainerNames, cont.Name)
	}
	if diff := cmp.Diff(wantInitContainerNames, gotInitContainerNames); diff != "" {
		t.Errorf("got InitContainers order/names mismatch (-want +got):\n%s", diff)
	}
}

func TestConfigurePVLister(t *testing.T) {
	t.Parallel()

	labeledPV := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "labeled-gcsfuse-pv",
			Labels: map[string]string{
				webhook.GcsfuseProfilesManagedLabel: util.TrueStr,
			},
		},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver: "gcsfuse.csi.storage.gke.io",
				},
			},
		},
	}

	unlabeledPV := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "unlabeled-pv",
		},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver: "pd.csi.storage.gke.io",
				},
			},
		},
	}

	multiLabeledPV := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "multi-labeled-gcsfuse-pv",
			Labels: map[string]string{
				webhook.GcsfuseProfilesManagedLabel: util.TrueStr,
				"some-label":                        "some-value",
			},
		},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver: "gcsfuse.csi.storage.gke.io",
				},
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(labeledPV, unlabeledPV, multiLabeledPV)
	c := &Clientset{
		k8sClients: fakeClient,
		// We want to test the Node driver behavior (which filters the PV), so we set runController to false.
		runController: false,
	}

	c.ConfigurePVLister(t.Context(), nil)

	pvs, err := c.pvLister.List(labels.Everything())
	if err != nil {
		t.Fatalf("c.pvLister.List unexpected error: %v", err)
	}

	var gotPVNames []string
	for _, pv := range pvs {
		gotPVNames = append(gotPVNames, pv.Name)
	}

	wantPVNames := []string{"labeled-gcsfuse-pv", "multi-labeled-gcsfuse-pv"}
	less := func(a, b string) bool { return a < b }
	if diff := cmp.Diff(wantPVNames, gotPVNames, cmpopts.SortSlices(less)); diff != "" {
		t.Errorf("c.pvLister.List PV names mismatch (-want +got):\n%s", diff)
	}
}

func TestConfigureNodeLister(t *testing.T) {
	t.Parallel()

	wantMachineType := "ct6e-standard-4t"
	wantKubeletVersion := "v1.37.1-gke.1552000"
	wantPodCIDR := "10.88.0.0/24"
	wantPodCIDRs := []string{"10.88.0.0/24", "fd20::/112"}

	testNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				GkeMetaDataServerKey: "true",
				MachineTypeKey:       wantMachineType,
				"unneeded-label":     "should-be-trimmed",
			},
		},
		Spec: corev1.NodeSpec{
			PodCIDR:    wantPodCIDR,
			PodCIDRs:   wantPodCIDRs,
			ProviderID: "gce://test-project/us-central1-a/test-node",
		},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{
				KubeletVersion: wantKubeletVersion,
				OSImage:        "Container-Optimized OS from Google",
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(testNode)
	c := &Clientset{
		k8sClients:    fakeClient,
		runController: false,
	}

	c.ConfigureNodeLister(t.Context(), "test-node")

	gotNode, err := c.GetNode("test-node")
	if err != nil {
		t.Fatalf("c.GetNode unexpected error: %v", err)
	}

	if got := gotNode.Labels[MachineTypeKey]; got != wantMachineType {
		t.Errorf("got MachineType label %q, want %q", got, wantMachineType)
	}
	if _, exists := gotNode.Labels["unneeded-label"]; exists {
		t.Errorf("expected unneeded-label to be trimmed from Node labels, got %v", gotNode.Labels)
	}
	if got := gotNode.Spec.PodCIDR; got != wantPodCIDR {
		t.Errorf("got PodCIDR %q, want %q", got, wantPodCIDR)
	}
	if diff := cmp.Diff(wantPodCIDRs, gotNode.Spec.PodCIDRs); diff != "" {
		t.Errorf("got PodCIDRs mismatch (-want +got):\n%s", diff)
	}
	if got := gotNode.Spec.ProviderID; got != "" {
		t.Errorf("expected ProviderID to be trimmed from NodeSpec, got %q", got)
	}
	if got := gotNode.Status.NodeInfo.KubeletVersion; got != wantKubeletVersion {
		t.Errorf("got KubeletVersion %q, want %q", got, wantKubeletVersion)
	}
	if got := gotNode.Status.NodeInfo.OSImage; got != "" {
		t.Errorf("expected OSImage to be trimmed from NodeInfo, got %q", got)
	}
}

func newWatchLaggedNodeClientset(t *testing.T, nodeName string) (*Clientset, *fake.Clientset) {
	t.Helper()

	fakeClient := fake.NewSimpleClientset()
	fakeWatch := watch.NewFake()
	t.Cleanup(fakeWatch.Stop)
	fakeClient.PrependWatchReactor("pods", func(_ k8stesting.Action) (bool, watch.Interface, error) {
		return true, fakeWatch, nil
	})

	c := &Clientset{
		k8sClients:    fakeClient,
		runController: false,
	}
	c.ConfigurePodLister(t.Context(), nodeName, nil)
	return c, fakeClient
}

func TestGetPodFallbackSingleflight(t *testing.T) {
	t.Parallel()

	c, fakeClient := newWatchLaggedNodeClientset(t, "test-node")

	wantAnnotations := map[string]string{
		webhook.GcsFuseVolumeEnableAnnotation: "true",
	}
	laggedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "lagged-pod",
			Namespace:   "test-ns",
			Annotations: wantAnnotations,
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "kubelet"},
			},
		},
		Spec: corev1.PodSpec{
			NodeName:           "test-node",
			ServiceAccountName: "custom-sa",
			Containers: []corev1.Container{
				{Name: "app", Image: "app-image-should-be-trimmed"},
			},
			InitContainers: []corev1.Container{
				{Name: webhook.GcsFuseSidecarName, Image: "sidecar-image"},
				{Name: "istio-init", Image: "istio-image-should-be-trimmed"},
			},
		},
	}
	if err := fakeClient.Tracker().Add(laggedPod); err != nil {
		t.Fatalf("failed to add lagged pod to tracker: %v", err)
	}

	var getCalls atomic.Int32
	var mu sync.Mutex
	var observedRVs []string
	firstCallStarted := make(chan struct{})
	releaseGet := make(chan struct{})
	var startOnce sync.Once

	fakeClient.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getCalls.Add(1)
		if ga, ok := action.(interface{ GetGetOptions() metav1.GetOptions }); ok {
			mu.Lock()
			observedRVs = append(observedRVs, ga.GetGetOptions().ResourceVersion)
			mu.Unlock()
		}
		startOnce.Do(func() { close(firstCallStarted) })
		<-releaseGet
		return false, nil, nil
	})

	const numCallers = 5
	gotPods := make([]*corev1.Pod, numCallers)
	gotErrs := make([]error, numCallers)
	startBarrier := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(numCallers)
	for i := range numCallers {
		go func(idx int) {
			defer wg.Done()
			<-startBarrier
			gotPods[idx], gotErrs[idx] = c.GetPodWithFallback("test-ns", "lagged-pod")
		}(i)
	}

	close(startBarrier)
	<-firstCallStarted
	// Allow sibling callers to enter singleflight before completing the single API GET.
	time.Sleep(20 * time.Millisecond)
	close(releaseGet)
	wg.Wait()

	for i := range numCallers {
		if gotErrs[i] != nil {
			t.Fatalf("caller %d: c.GetPodWithFallback unexpected error: %v", i, gotErrs[i])
		}
		if gotPods[i] == nil {
			t.Fatalf("caller %d: c.GetPodWithFallback returned nil pod", i)
		}
		if gotPods[i].Name != "lagged-pod" {
			t.Errorf("caller %d: got pod name %q, want %q", i, gotPods[i].Name, "lagged-pod")
		}
		if gotPods[i].Spec.ServiceAccountName != "custom-sa" {
			t.Errorf("caller %d: got ServiceAccountName %q, want %q", i, gotPods[i].Spec.ServiceAccountName, "custom-sa")
		}
		if gotPods[i].ManagedFields != nil {
			t.Errorf("caller %d: expected ManagedFields to be trimmed, got %+v", i, gotPods[i].ManagedFields)
		}
		if len(gotPods[i].Spec.Containers) != 1 || gotPods[i].Spec.Containers[0].Image != "" {
			t.Errorf("caller %d: expected non-mounter container image to be trimmed, got %+v", i, gotPods[i].Spec.Containers)
		}
		if len(gotPods[i].Spec.InitContainers) != 2 ||
			gotPods[i].Spec.InitContainers[0].Image != "sidecar-image" ||
			gotPods[i].Spec.InitContainers[1].Image != "" {
			t.Errorf("caller %d: unexpected trimmed InitContainers: %+v", i, gotPods[i].Spec.InitContainers)
		}
	}

	if got := getCalls.Load(); got != 1 {
		t.Errorf("got %d API server pod GET calls across %d concurrent callers, want 1", got, numCallers)
	}
	if diff := cmp.Diff([]string{"0"}, observedRVs); diff != "" {
		t.Errorf("observed ResourceVersions mismatch (-want +got):\n%s", diff)
	}

	// Mutating one caller's returned Pod must not affect other callers.
	gotPods[0].Annotations["mutated"] = "true"
	if _, exists := gotPods[1].Annotations["mutated"]; exists {
		t.Errorf("mutating caller 0 pod leaked into caller 1 pod")
	}

	// Cache-only GetPod must remain NotFound because fallback intentionally leaves informer store unmutated.
	if _, err := c.GetPod("test-ns", "lagged-pod"); !apierrors.IsNotFound(err) {
		t.Errorf("cache-only c.GetPod got %v, want NotFound", err)
	}
}

func TestGetPodFallbackWatchCacheMissToQuorumRead(t *testing.T) {
	t.Parallel()

	c, fakeClient := newWatchLaggedNodeClientset(t, "test-node")

	laggedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "lagged-pod",
			Namespace: "test-ns",
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node",
		},
	}
	if err := fakeClient.Tracker().Add(laggedPod); err != nil {
		t.Fatalf("failed to add lagged pod to tracker: %v", err)
	}

	var mu sync.Mutex
	var observedRVs []string
	fakeClient.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ga, ok := action.(interface{ GetGetOptions() metav1.GetOptions })
		if !ok {
			return false, nil, nil
		}
		rv := ga.GetGetOptions().ResourceVersion
		mu.Lock()
		observedRVs = append(observedRVs, rv)
		mu.Unlock()
		if rv == "0" {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "lagged-pod")
		}
		return false, nil, nil
	})

	gotPod, err := c.GetPodWithFallback("test-ns", "lagged-pod")
	if err != nil {
		t.Fatalf("c.GetPodWithFallback unexpected error: %v", err)
	}
	if gotPod.Name != "lagged-pod" {
		t.Errorf("got pod name %q, want %q", gotPod.Name, "lagged-pod")
	}
	if diff := cmp.Diff([]string{"0", ""}, observedRVs); diff != "" {
		t.Errorf("observed ResourceVersions mismatch (-want +got):\n%s", diff)
	}

	// Cache-only GetPod remains NotFound because fallback does not mutate informer store.
	if _, err := c.GetPod("test-ns", "lagged-pod"); !apierrors.IsNotFound(err) {
		t.Errorf("cache-only c.GetPod got %v, want NotFound", err)
	}
}

func TestGetPodFallbackGenuineNotFound(t *testing.T) {
	t.Parallel()

	c, fakeClient := newWatchLaggedNodeClientset(t, "test-node")

	var mu sync.Mutex
	var observedRVs []string
	fakeClient.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if ga, ok := action.(interface{ GetGetOptions() metav1.GetOptions }); ok {
			mu.Lock()
			observedRVs = append(observedRVs, ga.GetGetOptions().ResourceVersion)
			mu.Unlock()
		}
		return false, nil, nil
	})

	// Empty namespace or name must return NotFound without issuing an API fallback GET.
	if _, err := c.GetPodWithFallback("", "missing-pod"); !apierrors.IsNotFound(err) {
		t.Errorf("c.GetPodWithFallback with empty namespace got err %v, want NotFound", err)
	}
	if _, err := c.GetPodWithFallback("test-ns", ""); !apierrors.IsNotFound(err) {
		t.Errorf("c.GetPodWithFallback with empty name got err %v, want NotFound", err)
	}
	if len(observedRVs) != 0 {
		t.Errorf("got %d API GET calls for empty namespace/name, want 0", len(observedRVs))
	}

	// Missing pod falls back to watch-cache read then quorum read and returns NotFound.
	if _, err := c.GetPodWithFallback("test-ns", "missing-pod"); !apierrors.IsNotFound(err) {
		t.Errorf("c.GetPodWithFallback for missing pod got err %v, want NotFound", err)
	}
	if diff := cmp.Diff([]string{"0", ""}, observedRVs); diff != "" {
		t.Errorf("observed ResourceVersions mismatch (-want +got):\n%s", diff)
	}
}

func TestGetPodFallbackCacheGuards(t *testing.T) {
	t.Parallel()

	t.Run("GetPod remains strictly cache-only on miss", func(t *testing.T) {
		t.Parallel()

		c, fakeClient := newWatchLaggedNodeClientset(t, "test-node")
		laggedPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "lagged-pod",
				Namespace: "test-ns",
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node",
			},
		}
		if err := fakeClient.Tracker().Add(laggedPod); err != nil {
			t.Fatalf("failed to add lagged pod: %v", err)
		}

		var getCalls atomic.Int32
		fakeClient.PrependReactor("get", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			getCalls.Add(1)
			return false, nil, nil
		})

		if _, err := c.GetPod("test-ns", "lagged-pod"); !apierrors.IsNotFound(err) {
			t.Errorf("cache-only c.GetPod got err %v, want NotFound", err)
		}
		if got := getCalls.Load(); got != 0 {
			t.Errorf("cache-only c.GetPod made %d API GET calls, want 0", got)
		}
	})

	t.Run("terminating pod is returned but not cached", func(t *testing.T) {
		t.Parallel()

		c, fakeClient := newWatchLaggedNodeClientset(t, "test-node")
		now := metav1.Now()
		terminatingPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "terminating-pod",
				Namespace:         "test-ns",
				DeletionTimestamp: &now,
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node",
			},
		}
		if err := fakeClient.Tracker().Add(terminatingPod); err != nil {
			t.Fatalf("failed to add terminating pod: %v", err)
		}

		gotPod, err := c.GetPodWithFallback("test-ns", "terminating-pod")
		if err != nil {
			t.Fatalf("c.GetPodWithFallback unexpected error: %v", err)
		}
		if gotPod.DeletionTimestamp == nil {
			t.Errorf("expected DeletionTimestamp to be preserved")
		}
		if _, err := c.GetPod("test-ns", "terminating-pod"); !apierrors.IsNotFound(err) {
			t.Errorf("cache-only c.GetPod got %v, want NotFound", err)
		}
	})

	t.Run("pod on another node is returned but not cached", func(t *testing.T) {
		t.Parallel()

		c, fakeClient := newWatchLaggedNodeClientset(t, "test-node")
		otherNodePod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "other-node-pod",
				Namespace: "test-ns",
			},
			Spec: corev1.PodSpec{
				NodeName: "other-node",
			},
		}
		if err := fakeClient.Tracker().Add(otherNodePod); err != nil {
			t.Fatalf("failed to add other-node pod: %v", err)
		}

		if _, err := c.GetPodWithFallback("test-ns", "other-node-pod"); err != nil {
			t.Fatalf("c.GetPodWithFallback unexpected error: %v", err)
		}
		if _, err := c.GetPod("test-ns", "other-node-pod"); !apierrors.IsNotFound(err) {
			t.Errorf("cache-only c.GetPod got %v, want NotFound", err)
		}
	})

	t.Run("controller mode does not call API server fallback", func(t *testing.T) {
		t.Parallel()

		fakeClient := fake.NewSimpleClientset()
		fakeWatch := watch.NewFake()
		t.Cleanup(fakeWatch.Stop)
		fakeClient.PrependWatchReactor("pods", func(_ k8stesting.Action) (bool, watch.Interface, error) {
			return true, fakeWatch, nil
		})

		c := &Clientset{
			k8sClients:            fakeClient,
			runController:         true,
			enableGCSFuseProfiles: true,
		}
		c.ConfigurePodLister(t.Context(), "", nil)

		controllerPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "controller-pod",
				Namespace: "test-ns",
			},
		}
		if err := fakeClient.Tracker().Add(controllerPod); err != nil {
			t.Fatalf("failed to add controller pod: %v", err)
		}

		var getCalls atomic.Int32
		fakeClient.PrependReactor("get", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			getCalls.Add(1)
			return false, nil, nil
		})

		if _, err := c.GetPodWithFallback("test-ns", "controller-pod"); !apierrors.IsNotFound(err) {
			t.Errorf("controller c.GetPodWithFallback got err %v, want NotFound", err)
		}
		if got := getCalls.Load(); got != 0 {
			t.Errorf("controller mode made %d API GET calls on cache miss, want 0", got)
		}
	})
}
