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

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	putil "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var istioContainer = corev1.Container{
	Name: IstioSidecarName,
}
var testNamespace = "default"

func TestPrepareConfig(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		prefix      string
		annotations map[string]string
		wantConfig  *Config
		expectErr   bool
	}{
		{
			name:   "use default values if no annotation is found",
			prefix: sidecarPrefixMap[GcsFuseSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation: "true",
			},
			wantConfig: &Config{
				ContainerImage:          FakeConfig().ContainerImage,
				ImagePullPolicy:         FakeConfig().ImagePullPolicy,
				CPULimit:                FakeConfig().CPULimit,
				CPURequest:              FakeConfig().CPURequest,
				MemoryLimit:             FakeConfig().MemoryLimit,
				MemoryRequest:           FakeConfig().MemoryRequest,
				EphemeralStorageLimit:   FakeConfig().EphemeralStorageLimit,
				EphemeralStorageRequest: FakeConfig().EphemeralStorageRequest,
			},
			expectErr: false,
		},
		{
			name:   "only limits are specified",
			prefix: sidecarPrefixMap[GcsFuseSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation:   "true",
				cpuLimitAnnotation:              "500m",
				memoryLimitAnnotation:           "1Gi",
				ephemeralStorageLimitAnnotation: "50Gi",
			},
			wantConfig: &Config{
				ContainerImage:          FakeConfig().ContainerImage,
				ImagePullPolicy:         FakeConfig().ImagePullPolicy,
				CPULimit:                resource.MustParse("500m"),
				CPURequest:              resource.MustParse("500m"),
				MemoryLimit:             resource.MustParse("1Gi"),
				MemoryRequest:           resource.MustParse("1Gi"),
				EphemeralStorageLimit:   resource.MustParse("50Gi"),
				EphemeralStorageRequest: resource.MustParse("50Gi"),
			},
			expectErr: false,
		},
		{
			name:   "only requests are specified",
			prefix: sidecarPrefixMap[GcsFuseSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation:     "true",
				cpuRequestAnnotation:              "500m",
				memoryRequestAnnotation:           "1Gi",
				ephemeralStorageRequestAnnotation: "50Gi",
			},
			wantConfig: &Config{
				ContainerImage:          FakeConfig().ContainerImage,
				ImagePullPolicy:         FakeConfig().ImagePullPolicy,
				CPULimit:                resource.MustParse("500m"),
				CPURequest:              resource.MustParse("500m"),
				MemoryLimit:             resource.MustParse("1Gi"),
				MemoryRequest:           resource.MustParse("1Gi"),
				EphemeralStorageLimit:   resource.MustParse("50Gi"),
				EphemeralStorageRequest: resource.MustParse("50Gi"),
			},
			expectErr: false,
		},
		{
			name:   "limits are set to '0'",
			prefix: sidecarPrefixMap[GcsFuseSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation:   "true",
				cpuLimitAnnotation:              "0",
				memoryLimitAnnotation:           "0",
				ephemeralStorageLimitAnnotation: "0",
			},
			wantConfig: &Config{
				ContainerImage:          FakeConfig().ContainerImage,
				ImagePullPolicy:         FakeConfig().ImagePullPolicy,
				CPULimit:                resource.Quantity{},
				CPURequest:              FakeConfig().CPURequest,
				MemoryLimit:             resource.Quantity{},
				MemoryRequest:           FakeConfig().MemoryRequest,
				EphemeralStorageLimit:   resource.Quantity{},
				EphemeralStorageRequest: FakeConfig().EphemeralStorageRequest,
			},
			expectErr: false,
		},
		{
			name:   "requests are set to '0'",
			prefix: sidecarPrefixMap[GcsFuseSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation:     "true",
				cpuRequestAnnotation:              "0",
				memoryRequestAnnotation:           "0",
				ephemeralStorageRequestAnnotation: "0",
			},
			wantConfig: &Config{
				ContainerImage:          FakeConfig().ContainerImage,
				ImagePullPolicy:         FakeConfig().ImagePullPolicy,
				CPULimit:                resource.Quantity{},
				CPURequest:              resource.Quantity{},
				MemoryLimit:             resource.Quantity{},
				MemoryRequest:           resource.Quantity{},
				EphemeralStorageLimit:   resource.Quantity{},
				EphemeralStorageRequest: resource.Quantity{},
			},
			expectErr: false,
		},
		{
			name:   "requests and limits are explicitly set",
			prefix: sidecarPrefixMap[GcsFuseSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation:     "true",
				cpuLimitAnnotation:                "500m",
				memoryLimitAnnotation:             "1Gi",
				ephemeralStorageLimitAnnotation:   "50Gi",
				cpuRequestAnnotation:              "100m",
				memoryRequestAnnotation:           "500Mi",
				ephemeralStorageRequestAnnotation: "10Gi",
			},
			wantConfig: &Config{
				ContainerImage:          FakeConfig().ContainerImage,
				ImagePullPolicy:         FakeConfig().ImagePullPolicy,
				CPULimit:                resource.MustParse("500m"),
				CPURequest:              resource.MustParse("100m"),
				MemoryLimit:             resource.MustParse("1Gi"),
				MemoryRequest:           resource.MustParse("500Mi"),
				EphemeralStorageLimit:   resource.MustParse("50Gi"),
				EphemeralStorageRequest: resource.MustParse("10Gi"),
			},
			expectErr: false,
		},
		{
			name:   "requests and limits are explicitly set with '0' limits",
			prefix: sidecarPrefixMap[GcsFuseSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation:     "true",
				cpuLimitAnnotation:                "0",
				memoryLimitAnnotation:             "0",
				ephemeralStorageLimitAnnotation:   "0",
				cpuRequestAnnotation:              "100m",
				memoryRequestAnnotation:           "500Mi",
				ephemeralStorageRequestAnnotation: "10Gi",
			},
			wantConfig: &Config{
				ContainerImage:          FakeConfig().ContainerImage,
				ImagePullPolicy:         FakeConfig().ImagePullPolicy,
				CPULimit:                resource.Quantity{},
				CPURequest:              resource.MustParse("100m"),
				MemoryLimit:             resource.Quantity{},
				MemoryRequest:           resource.MustParse("500Mi"),
				EphemeralStorageLimit:   resource.Quantity{},
				EphemeralStorageRequest: resource.MustParse("10Gi"),
			},
			expectErr: false,
		},
		{
			name:   "requests and limits are explicitly set with '0' requests",
			prefix: sidecarPrefixMap[GcsFuseSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation:     "true",
				cpuLimitAnnotation:                "500m",
				memoryLimitAnnotation:             "1Gi",
				ephemeralStorageLimitAnnotation:   "50Gi",
				cpuRequestAnnotation:              "0",
				memoryRequestAnnotation:           "0",
				ephemeralStorageRequestAnnotation: "0",
			},
			wantConfig: &Config{
				ContainerImage:          FakeConfig().ContainerImage,
				ImagePullPolicy:         FakeConfig().ImagePullPolicy,
				CPULimit:                resource.MustParse("500m"),
				CPURequest:              resource.Quantity{},
				MemoryLimit:             resource.MustParse("1Gi"),
				MemoryRequest:           resource.Quantity{},
				EphemeralStorageLimit:   resource.MustParse("50Gi"),
				EphemeralStorageRequest: resource.Quantity{},
			},
			expectErr: false,
		},
		{
			name:   "metadata prefetch requests and limits are provided",
			prefix: sidecarPrefixMap[MetadataPrefetchSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation:           "true",
				cpuLimitAnnotation:                      "500m",
				memoryLimitAnnotation:                   "1Gi",
				ephemeralStorageLimitAnnotation:         "50Gi",
				cpuRequestAnnotation:                    "0",
				memoryRequestAnnotation:                 "0",
				ephemeralStorageRequestAnnotation:       "0",
				metadataPrefetchMemoryLimitAnnotation:   "20Mi",
				metadataPrefetchMemoryRequestAnnotation: "20Mi",
			},
			wantConfig: &Config{
				ContainerImage:          FakePrefetchConfig().ContainerImage,
				ImagePullPolicy:         FakePrefetchConfig().ImagePullPolicy,
				CPULimit:                resource.MustParse("50m"),
				CPURequest:              resource.MustParse("10m"),
				MemoryLimit:             resource.MustParse("20Mi"),
				MemoryRequest:           resource.MustParse("20Mi"),
				EphemeralStorageLimit:   resource.MustParse("0"),
				EphemeralStorageRequest: resource.MustParse("10Mi"),
			},
			expectErr: false,
		},
		{
			name:   "metadata prefetch memory limits are provided",
			prefix: sidecarPrefixMap[MetadataPrefetchSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation:         "true",
				cpuLimitAnnotation:                    "500m",
				memoryLimitAnnotation:                 "1Gi",
				ephemeralStorageLimitAnnotation:       "50Gi",
				cpuRequestAnnotation:                  "0",
				memoryRequestAnnotation:               "0",
				ephemeralStorageRequestAnnotation:     "0",
				metadataPrefetchMemoryLimitAnnotation: "20Mi",
			},
			wantConfig: &Config{
				ContainerImage:          FakePrefetchConfig().ContainerImage,
				ImagePullPolicy:         FakePrefetchConfig().ImagePullPolicy,
				CPULimit:                resource.MustParse("50m"),
				CPURequest:              resource.MustParse("10m"),
				MemoryLimit:             resource.MustParse("20Mi"),
				MemoryRequest:           resource.MustParse("20Mi"),
				EphemeralStorageLimit:   resource.MustParse("0"),
				EphemeralStorageRequest: resource.MustParse("10Mi"),
			},
			expectErr: false,
		},
		{
			name:   "metadata prefetch memory requests are provided",
			prefix: sidecarPrefixMap[MetadataPrefetchSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation:           "true",
				cpuLimitAnnotation:                      "500m",
				memoryLimitAnnotation:                   "1Gi",
				ephemeralStorageLimitAnnotation:         "50Gi",
				cpuRequestAnnotation:                    "0",
				memoryRequestAnnotation:                 "0",
				ephemeralStorageRequestAnnotation:       "0",
				metadataPrefetchMemoryRequestAnnotation: "20Mi",
			},
			wantConfig: &Config{
				ContainerImage:          FakePrefetchConfig().ContainerImage,
				ImagePullPolicy:         FakePrefetchConfig().ImagePullPolicy,
				CPULimit:                resource.MustParse("50m"),
				CPURequest:              resource.MustParse("10m"),
				MemoryLimit:             resource.MustParse("20Mi"),
				MemoryRequest:           resource.MustParse("20Mi"),
				EphemeralStorageLimit:   resource.MustParse("0"),
				EphemeralStorageRequest: resource.MustParse("10Mi"),
			},
			expectErr: false,
		},
		{
			name:   "invalid resource Quantity should throw error",
			prefix: sidecarPrefixMap[GcsFuseSidecarName],
			annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation: "true",
				cpuLimitAnnotation:            "invalid",
			},
			wantConfig: nil,
			expectErr:  true,
		},
	}

	for _, tc := range testCases {
		si := SidecarInjector{
			Client:                 nil,
			Config:                 FakeConfig(),
			MetadataPrefetchConfig: FakePrefetchConfig(),
			Decoder:                admission.NewDecoder(runtime.NewScheme()),
		}
		pod := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: tc.annotations,
			},
		}
		gotConfig, gotErr := si.prepareConfig(tc.prefix, pod)
		if tc.expectErr != (gotErr != nil) {
			t.Errorf(`for "%s", expect error: %v, but got error: %v`, tc.name, tc.expectErr, gotErr)
		}

		if diff := cmp.Diff(gotConfig, tc.wantConfig); diff != "" {
			t.Errorf(`for "%s", config differ (-got, +want)\n%s`, tc.name, diff)
		}
	}
}

func TestValidateMutatingWebhookResponse(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		inputPod     *corev1.Pod
		operation    admissionv1.Operation
		wantResponse admission.Response
		nodes        []corev1.Node
	}{
		{
			name:         "Empty request test.",
			inputPod:     nil,
			wantResponse: admission.Errored(http.StatusBadRequest, errors.New("there is no content to decode")),
		},
		{
			name:      "Invalid resource request test.",
			operation: admissionv1.Create,
			inputPod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers:                    []corev1.Container{},
					Volumes:                       []corev1.Volume{},
					TerminationGracePeriodSeconds: ptr.To[int64](60),
				},
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						GcsFuseVolumeEnableAnnotation: "true",
						cpuLimitAnnotation:            "invalid",
					},
				},
			},
			wantResponse: admission.Errored(http.StatusBadRequest, errors.New("failed to parse sidecar container resource allocation from pod annotations: quantities must match the regular expression '^([+-]?[0-9.]+)([eEinumkKMGTP]*[-+]?[0-9]*)$'")),
		},
		{
			name:      "Different operation test.",
			operation: admissionv1.Update,
			inputPod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{GetSidecarContainerSpec(FakeConfig(), nil /*credentialConfig*/)},
					Volumes:    GetSidecarContainerVolumeSpec(),
				},
			},
			wantResponse: admission.Allowed(fmt.Sprintf("No injection required for operation %v.", admissionv1.Update)),
		},
		{
			name:      "Annotation key not found test.",
			operation: admissionv1.Create,
			inputPod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{GetSidecarContainerSpec(FakeConfig(), nil /*credentialConfig*/)},
					Volumes:    GetSidecarContainerVolumeSpec(),
				},
			},
			wantResponse: admission.Allowed(fmt.Sprintf("The annotation key %q is not found, no injection required.", GcsFuseVolumeEnableAnnotation)),
		},
		{
			name:      "Sidecar already injected test first index.",
			operation: admissionv1.Create,
			inputPod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{GetSidecarContainerSpec(FakeConfig(), nil /*credentialConfig*/)},
					Volumes:    GetSidecarContainerVolumeSpec(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						GcsFuseVolumeEnableAnnotation: "true",
					},
				},
			},
			wantResponse: admission.Allowed("The sidecar container was injected, no injection required."),
		},
		{
			name:      "Sidecar already injected test other index.",
			operation: admissionv1.Create,
			inputPod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{getWorkloadSpec("workload"), GetSidecarContainerSpec(FakeConfig(), nil /*credentialConfig*/)},
					Volumes:    GetSidecarContainerVolumeSpec(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						GcsFuseVolumeEnableAnnotation: "true",
					},
				},
			},
			wantResponse: admission.Allowed("The sidecar container was injected, no injection required."),
		},
		{
			name:      "Sidecar already injected in initContainer list test.",
			operation: admissionv1.Create,
			inputPod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{getWorkloadSpec("init-workload"), GetSidecarContainerSpec(FakeConfig(), nil /*credentialConfig*/)},
					Containers:     []corev1.Container{getWorkloadSpec("workload")},
					Volumes:        GetSidecarContainerVolumeSpec(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						GcsFuseVolumeEnableAnnotation: "true",
					},
				},
			},
			wantResponse: admission.Allowed("The sidecar container was injected, no injection required."),
		},
		{
			name:         "native container injection successful test with multiple sidecar entries present",
			operation:    admissionv1.Create,
			inputPod:     getDuplicateDeclarationPodSpec(),
			wantResponse: generatePatch(t, getDuplicateDeclarationPodSpec(), getDuplicateDeclarationPodSpecResponse(false)),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "regular container injection successful test with custom image",
			operation:    admissionv1.Create,
			inputPod:     getDuplicateDeclarationPodSpec(),
			wantResponse: generatePatch(t, getDuplicateDeclarationPodSpec(), getDuplicateDeclarationPodSpecResponse(false)),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "container injection successful test with multiple sidecar entries present",
			operation:    admissionv1.Create,
			inputPod:     getDuplicateDeclarationPodSpec(),
			wantResponse: generatePatch(t, getDuplicateDeclarationPodSpec(), getDuplicateDeclarationPodSpecResponse(false)),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "regular container injection successful test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPod(),
			wantResponse: wantResponse(t, false, false, false),
			nodes:        skewVersionNodes(),
		},
		{
			name:         "native container set via annotation injection successful test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithNativeAnnotation(false, false, "true"),
			wantResponse: wantResponse(t, false, false, true),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "native container set via annotation injection successful test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithNativeAnnotation(true, true, "true"),
			wantResponse: wantResponse(t, true, true, true),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "native container set via annotation injection successful with custom image test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithNativeAnnotation(true, false, "true"),
			wantResponse: wantResponse(t, true, false, true),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "regular container set via annotation injection successful test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithNativeAnnotation(false, false, "false"),
			wantResponse: wantResponse(t, false, false, false),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "native container set via invalid annotation injection successful test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithNativeAnnotation(false, false, "maybe"),
			wantResponse: wantResponse(t, false, false, true),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "native container set via annotation injection unsupported test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithNativeAnnotation(false, false, "true"),
			wantResponse: wantResponse(t, false, false, false),
			nodes:        skewVersionNodes(),
		},
		{
			name:         "Injection with custom sidecar container image successful test with regular nodes.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithCustomImage(false),
			wantResponse: wantResponse(t, true, false, false),
			nodes:        regularSidecarSupportNodes(),
		},
		{
			name:         "Injection with custom native sidecar container image successful as regular container.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithSettings(true, true),
			wantResponse: wantResponse(t, true, true, false),
			nodes:        regularSidecarSupportNodes(),
		},
		{
			name:         "native container injection successful test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPod(),
			wantResponse: wantResponse(t, false, false, true),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "native container injection successful test, with prefetch.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithPrefetchIncluded(),
			wantResponse: wantResponseWithPrefetch(t, false, false, true),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "Injection with custom sidecar container image successful test with native nodes.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithCustomImage(false),
			wantResponse: wantResponse(t, true, false, true),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "Injection with custom native sidecar container image successful test as native sidecar.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithCustomImage(true),
			wantResponse: wantResponse(t, true, true, true),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "regular container injection with istio present success test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithIstio(false, false, false),
			wantResponse: wantResponseWithIstio(t, false, false, false),
			nodes:        skewVersionNodes(),
		},
		{
			name:         "Injection with custom sidecar container image successful test with istio.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithIstio(true, false, true),
			wantResponse: wantResponseWithIstio(t, true, false, true),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "workload identity injection successful test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithWorkloadIdentity("test-credentials"),
			wantResponse: wantWorkloadIdentityResponse(t, "test-credentials"),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "workload identity injection no annotation test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPod(),
			wantResponse: wantResponse(t, false, false, true),
			nodes:        nativeSupportNodes(),
		},
		{
			name:         "workload identity injection empty annotation test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithWorkloadIdentity(""),
			wantResponse: wantResponse(t, false, false, true),
			nodes:        nativeSupportNodes(),
		},
		{
			name:      "workload identity with additional volume mounts injection successful test.",
			operation: admissionv1.Create,
			inputPod: func() *corev1.Pod {
				pod := validInputPodWithWorkloadIdentity("test-credentials")
				pod.ObjectMeta.Annotations[AdditionalVolumeMountsAnnotation] = "binary-volume:/scripts,meta-certs-vol:/etc/meta/certs"
				pod.Spec.Volumes = append(pod.Spec.Volumes,
					corev1.Volume{Name: "binary-volume", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					corev1.Volume{Name: "meta-certs-vol", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				)
				return pod
			}(),
			wantResponse: wantAdditionalVolumeMountsResponse(t, "test-credentials", "binary-volume:/scripts,meta-certs-vol:/etc/meta/certs"),
			nodes:        nativeSupportNodes(),
		},
		{
			name:      "workload identity with additional volume mounts complex formatting successful test.",
			operation: admissionv1.Create,
			inputPod: func() *corev1.Pod {
				pod := validInputPodWithWorkloadIdentity("test-credentials")
				pod.ObjectMeta.Annotations[AdditionalVolumeMountsAnnotation] = " , binary-volume : /scripts:extra , , meta-certs-vol : /etc/meta/certs , "
				pod.Spec.Volumes = append(pod.Spec.Volumes,
					corev1.Volume{Name: "binary-volume", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					corev1.Volume{Name: "meta-certs-vol", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				)
				return pod
			}(),
			wantResponse: wantAdditionalVolumeMountsResponse(t, "test-credentials", "binary-volume:/scripts:extra,meta-certs-vol:/etc/meta/certs"),
			nodes:        nativeSupportNodes(),
		},
		{
			name:      "workload identity with additional volume mounts missing volume failure test.",
			operation: admissionv1.Create,
			inputPod: func() *corev1.Pod {
				pod := validInputPodWithWorkloadIdentity("test-credentials")
				pod.ObjectMeta.Annotations[AdditionalVolumeMountsAnnotation] = "missing-vol:/scripts"
				return pod
			}(),
			wantResponse: admission.Errored(http.StatusBadRequest, fmt.Errorf("volume %q specified in %s not found in pod spec", "missing-vol", AdditionalVolumeMountsAnnotation)),
			nodes:        nativeSupportNodes(),
		},
		{
			name:      "workload identity with additional volume mounts relative path failure test.",
			operation: admissionv1.Create,
			inputPod: func() *corev1.Pod {
				pod := validInputPodWithWorkloadIdentity("test-credentials")
				pod.ObjectMeta.Annotations[AdditionalVolumeMountsAnnotation] = "binary-volume:relative/path"
				pod.Spec.Volumes = append(pod.Spec.Volumes,
					corev1.Volume{Name: "binary-volume", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				)
				return pod
			}(),
			wantResponse: admission.Errored(http.StatusBadRequest, fmt.Errorf("mount path %q specified in %s is not an absolute path", "relative/path", AdditionalVolumeMountsAnnotation)),
			nodes:        nativeSupportNodes(),
		},
		{
			name:      "workload identity with additional volume mounts no colons failure test.",
			operation: admissionv1.Create,
			inputPod: func() *corev1.Pod {
				pod := validInputPodWithWorkloadIdentity("test-credentials")
				pod.ObjectMeta.Annotations[AdditionalVolumeMountsAnnotation] = "binary-volume-no-colons"
				pod.Spec.Volumes = append(pod.Spec.Volumes,
					corev1.Volume{Name: "binary-volume", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				)
				return pod
			}(),
			wantResponse: admission.Errored(http.StatusBadRequest, fmt.Errorf("invalid format for %s: %q, expected \"volume-name:mount-path\"", AdditionalVolumeMountsAnnotation, "binary-volume-no-colons")),
			nodes:        nativeSupportNodes(),
		},
		{
			name:      "workload identity with additional volume mounts empty volume name failure test.",
			operation: admissionv1.Create,
			inputPod: func() *corev1.Pod {
				pod := validInputPodWithWorkloadIdentity("test-credentials")
				pod.ObjectMeta.Annotations[AdditionalVolumeMountsAnnotation] = ":/scripts"
				return pod
			}(),
			wantResponse: admission.Errored(http.StatusBadRequest, fmt.Errorf("invalid empty volume name or mount path in %s: %q", AdditionalVolumeMountsAnnotation, ":/scripts")),
			nodes:        nativeSupportNodes(),
		},
		{
			name:      "workload identity with additional volume mounts empty mount path failure test.",
			operation: admissionv1.Create,
			inputPod: func() *corev1.Pod {
				pod := validInputPodWithWorkloadIdentity("test-credentials")
				pod.ObjectMeta.Annotations[AdditionalVolumeMountsAnnotation] = "binary-volume:"
				pod.Spec.Volumes = append(pod.Spec.Volumes,
					corev1.Volume{Name: "binary-volume", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				)
				return pod
			}(),
			wantResponse: admission.Errored(http.StatusBadRequest, fmt.Errorf("invalid empty volume name or mount path in %s: %q", AdditionalVolumeMountsAnnotation, "binary-volume:")),
			nodes:        nativeSupportNodes(),
		},

		{
			name:         "executable workload identity injection successful test.",
			operation:    admissionv1.Create,
			inputPod:     validInputPodWithWorkloadIdentity("executable-credentials"),
			wantResponse: wantExecutableWorkloadIdentityResponse(t, "executable-credentials"),
			nodes:        nativeSupportNodes(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fakeClient := fake.NewSimpleClientset()

			// Create the nodes.
			for _, node := range tc.nodes {
				n := node
				_, err := fakeClient.CoreV1().Nodes().Create(context.Background(), &n, metav1.CreateOptions{})
				if err != nil {
					t.Error("failed to setup/create nodes")
				}
			}

			// Create workload identity ConfigMap if the test uses it
			if tc.inputPod != nil && tc.inputPod.Annotations != nil {
				if configMapName, ok := tc.inputPod.Annotations[GCPWorkloadIdentityCredentialConfigMapAnnotation]; ok && configMapName != "" {
					configJson := `{
								"audience": "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/test-pool/providers/test-provider",
								"credential_source": {
									"file": "/var/run/service-account/token"
								}
							}`
					if configMapName == "executable-credentials" {
						configJson = `{
								"audience": "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/test-pool/providers/test-provider",
								"credential_source": {
									"executable": {
										"command": "/scripts/fetch-token"
									}
								}
							}`
					}
					configMap := &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{
							Name:      configMapName,
							Namespace: testNamespace,
						},
						Data: map[string]string{
							"credential-configuration.json": configJson,
						},
					}
					_, err := fakeClient.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), configMap, metav1.CreateOptions{})
					if err != nil {
						t.Error("failed to create workload identity configmap")
					}
				}
			}

			informerFactory := informers.NewSharedInformerFactoryWithOptions(fakeClient, time.Second*1, informers.WithNamespace(metav1.NamespaceAll))
			lister := informerFactory.Core().V1().Nodes().Lister()

			si := SidecarInjector{
				Client:                 nil,
				Config:                 FakeConfig(),
				MetadataPrefetchConfig: FakePrefetchConfig(),
				Decoder:                admission.NewDecoder(runtime.NewScheme()),
				NodeLister:             lister,
				K8SClient:              fakeClient,
			}

			stopCh := make(<-chan struct{})
			informerFactory.Start(stopCh)
			informerFactory.WaitForCacheSync(stopCh)

			request := &admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Operation: tc.operation,
				},
			}
			if tc.inputPod != nil {
				request.Object = runtime.RawExtension{
					Raw: serialize(t, tc.inputPod),
				}
			}

			gotResponse := si.Handle(context.Background(), *request)

			if err := compareResponses(tc.wantResponse, gotResponse); err != nil {
				t.Errorf("for test: %s\nGot injection result: %v, but want: %v. details: %v", tc.name, gotResponse, tc.wantResponse, err)
			}
		})
	}
}

func TestValidateMutatingWebhookResponseForPV(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		inputPv      *corev1.PersistentVolume
		operation    admissionv1.Operation
		wantResponse admission.Response
		nodes        []corev1.Node
	}{
		{
			name:         "Empty request test.",
			inputPv:      nil,
			wantResponse: admission.Errored(http.StatusBadRequest, errors.New("there is no content to decode")),
		},
		{
			name:      "Noop",
			operation: admissionv1.Create,
			inputPv: &corev1.PersistentVolume{
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeSource: v1.PersistentVolumeSource{
						CSI: &v1.CSIPersistentVolumeSource{
							Driver: util.GCSFuseCsiDriverName,
						},
					},
				},
			},
			wantResponse: admission.Allowed("No mutation Required on PersistentVolume: "),
		},
		{
			name:      "Noop with profiles enabled",
			operation: admissionv1.Create,
			inputPv: &corev1.PersistentVolume{
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeSource: v1.PersistentVolumeSource{
						CSI: &v1.CSIPersistentVolumeSource{
							Driver: util.GCSFuseCsiDriverName,
						},
					},
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:        "example-pv",
					Annotations: map[string]string{},
				},
			},
			wantResponse: admission.Allowed("No mutation Required on PersistentVolume: example-pv"),
		},
		{
			name:      "Block bc of override",
			operation: admissionv1.Create,
			inputPv: &corev1.PersistentVolume{
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeSource: v1.PersistentVolumeSource{
						CSI: &v1.CSIPersistentVolumeSource{
							Driver: util.GCSFuseCsiDriverName,
						},
					},
				},
				ObjectMeta: metav1.ObjectMeta{
					Name: "example-pv",
					Annotations: map[string]string{
						putil.AnnotationStatus: putil.ScanOverride,
					},
				},
			},
			wantResponse: admission.Errored(http.StatusBadRequest, status.Errorf(codes.InvalidArgument, "status %q requires annotation %q", putil.ScanOverride, putil.AnnotationNumObjects)),
		},
		{
			name:      "Block bc of annotation no override",
			operation: admissionv1.Create,
			inputPv: &corev1.PersistentVolume{
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeSource: v1.PersistentVolumeSource{
						CSI: &v1.CSIPersistentVolumeSource{
							Driver: util.GCSFuseCsiDriverName,
						},
					},
				},
				ObjectMeta: metav1.ObjectMeta{
					Name: "example-pv",
					Annotations: map[string]string{
						putil.AnnotationNumObjects: "some val",
					},
				},
			},
			wantResponse: admission.Errored(http.StatusBadRequest, status.Errorf(codes.InvalidArgument, "scanner annotations for PV %q found in non-override mode: [%+v]", "example-pv", putil.AnnotationNumObjects)),
		},
		{
			name:      "Block bc of annotation with invalid value",
			operation: admissionv1.Create,
			inputPv: &corev1.PersistentVolume{
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeSource: v1.PersistentVolumeSource{
						CSI: &v1.CSIPersistentVolumeSource{
							Driver: util.GCSFuseCsiDriverName,
						},
					},
				},
				ObjectMeta: metav1.ObjectMeta{
					Name: "example-pv",
					Annotations: map[string]string{
						putil.AnnotationStatus:     putil.ScanOverride,
						putil.AnnotationNumObjects: "-10",
						putil.AnnotationTotalSize:  "10",
					},
				},
			},
			wantResponse: admission.Errored(http.StatusBadRequest, status.Errorf(codes.InvalidArgument, "invalid value for annotation %q: value must be non-negative, got: \"-10\"", putil.AnnotationNumObjects)),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fakeClient := fake.NewSimpleClientset()

			// Create the nodes.
			for _, node := range tc.nodes {
				n := node
				_, err := fakeClient.CoreV1().Nodes().Create(context.Background(), &n, metav1.CreateOptions{})
				if err != nil {
					t.Error("failed to setup/create nodes")
				}
			}

			informerFactory := informers.NewSharedInformerFactoryWithOptions(fakeClient, time.Second*1, informers.WithNamespace(metav1.NamespaceAll))
			lister := informerFactory.Core().V1().Nodes().Lister()

			si := SidecarInjector{
				Client: nil,
				Config: &Config{
					EnableGcsfuseProfiles: true,
				},
				Decoder:    admission.NewDecoder(runtime.NewScheme()),
				NodeLister: lister,
			}

			stopCh := make(<-chan struct{})
			informerFactory.Start(stopCh)
			informerFactory.WaitForCacheSync(stopCh)

			request := &admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Kind: metav1.GroupVersionKind{
						Group:   "",
						Version: "v1",
						Kind:    "PersistentVolume",
					},
					Operation: tc.operation,
				},
			}
			if tc.inputPv != nil {
				request.Object = runtime.RawExtension{
					Raw: serialize(t, tc.inputPv),
				}
			}

			gotResponse := si.Handle(context.Background(), *request)

			if err := compareResponses(tc.wantResponse, gotResponse); err != nil {
				t.Errorf("for test: %s\nGot injection result: %v, but want: %v. details: %v", tc.name, gotResponse, tc.wantResponse, err)
			}
		})
	}
}

func serialize(t *testing.T, obj any) []byte {
	t.Helper()
	b, err := json.Marshal(obj)
	if err != nil {
		t.Errorf("Error serializing object %o.", obj)

		return nil
	}

	return b
}

func compareResponses(wantResponse, gotResponse admission.Response) error {
	if diff := cmp.Diff(gotResponse.String(), wantResponse.String()); diff != "" {
		return fmt.Errorf("request args differ (-got, +want)\n%s", diff)
	}
	if len(wantResponse.Patches) != len(gotResponse.Patches) {
		return fmt.Errorf("expecting %d patches, got %d patches", len(wantResponse.Patches), len(gotResponse.Patches))
	}
	wantPaths := []string{}
	gotPaths := []string{}
	for i := range len(wantResponse.Patches) {
		wantPaths = append(wantPaths, wantResponse.Patches[i].Path)
		gotPaths = append(gotPaths, gotResponse.Patches[i].Path)
	}

	if len(wantPaths) > 0 && len(gotPaths) > 0 {
		less := func(a, b string) bool { return a > b }
		if diff := cmp.Diff(gotPaths, wantPaths, cmpopts.SortSlices(less)); diff != "" {
			return fmt.Errorf("unexpected pod args (-got, +want)\n%s", diff)
		}
	}

	return nil
}

func getDuplicateDeclarationPodSpec() *corev1.Pod {
	return &corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{
					Name:  GcsFuseSidecarName,
					Image: "private-repo/fake-sidecar-image:v999.999.999",
				},
			},
			Containers: []corev1.Container{
				{
					Name: "FakeContainer1",
				},
				{
					Name: "FakeContainer2",
				},
				{
					Name:  GcsFuseSidecarName,
					Image: "private-repo/fake-sidecar-image:v999.999.999",
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: "FakeVolume1",
				},
				{
					Name: "FakeVolume2",
				},
			},
			TerminationGracePeriodSeconds: ptr.To[int64](60),
		},
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation: "true",
			},
		},
	}
}

func getDuplicateDeclarationPodSpecResponse(nativeCustomImage bool) *corev1.Pod {
	result := modifySpec(*validInputPodWithCustomImage(nativeCustomImage), true, nativeCustomImage, true)

	return result
}

func validInputPodWithNativeAnnotation(customImage, customNativeImage bool, enableNativeSidecarAnnotation string) *corev1.Pod {
	pod := validInputPodWithSettings(customImage, customNativeImage)
	pod.ObjectMeta.Annotations[GcsFuseNativeSidecarEnableAnnotation] = enableNativeSidecarAnnotation

	return pod
}

func validInputPodWithSettings(customImage, native bool) *corev1.Pod {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "FakeContainer1",
				},
				{
					Name: "FakeContainer2",
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: "FakeVolume1",
				},
				{
					Name: "FakeVolume2",
				},
			},
			TerminationGracePeriodSeconds: ptr.To[int64](60),
		},
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation: "true",
			},
		},
	}

	userProvidedSidecar := corev1.Container{
		Name:  GcsFuseSidecarName,
		Image: "private-repo/fake-sidecar-image:v999.999.999",
	}

	if customImage {
		if native {
			pod.Spec.InitContainers = append(pod.Spec.InitContainers, userProvidedSidecar)
		} else {
			pod.Spec.Containers = append(pod.Spec.Containers, userProvidedSidecar)
		}
	}

	return pod
}

func validInputPodWithCustomImage(native bool) *corev1.Pod {
	return validInputPodWithSettings(true, native)
}

func validInputPod() *corev1.Pod {
	return validInputPodWithSettings(false, false)
}

func validInputPodWithPrefetchIncluded() *corev1.Pod {
	pod := validInputPodWithSettings(false, false)
	pod.ObjectMeta.Annotations[GcsFuseNativeSidecarEnableAnnotation] = "true"
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{
		Name:            MetadataPrefetchSidecarName,
		Image:           "my-private-image",
		SecurityContext: GetSecurityContext(FakePrefetchConfig()),
	})

	return pod
}

func getWorkloadSpec(name string) corev1.Container {
	return corev1.Container{
		Name:  name,
		Image: "busybox",
	}
}

func validInputPodWithIstio(customImage, nativeCustomImage, nativeIstio bool) *corev1.Pod {
	pod := validInputPodWithSettings(customImage, nativeCustomImage)

	if nativeIstio {
		pod.Spec.InitContainers = append([]corev1.Container{istioContainer}, pod.Spec.InitContainers...)
	} else {
		pod.Spec.Containers = append([]corev1.Container{istioContainer}, pod.Spec.Containers...)
	}

	return pod
}

func wantResponse(t *testing.T, customImage bool, nativeCustomImage bool, native bool) admission.Response {
	t.Helper()
	pod := validInputPodWithSettings(customImage, nativeCustomImage)
	newPod := *modifySpec(*validInputPodWithSettings(customImage, nativeCustomImage), customImage, nativeCustomImage, native)

	return generatePatch(t, pod, &newPod)
}

func wantResponseWithPrefetch(t *testing.T, customImage bool, nativeCustomImage bool, native bool) admission.Response {
	t.Helper()
	pod := validInputPodWithPrefetchIncluded()
	newPod := *modifySpec(*validInputPodWithPrefetchIncluded(), customImage, nativeCustomImage, native)

	return generatePatch(t, pod, &newPod)
}

func modifySpec(newPod corev1.Pod, customImage bool, nativeCustomImage, native bool) *corev1.Pod {
	config := FakeConfig()
	if customImage {
		if nativeCustomImage {
			config.ContainerImage = newPod.Spec.InitContainers[len(newPod.Spec.InitContainers)-1].Image
			newPod.Spec.InitContainers = newPod.Spec.InitContainers[:len(newPod.Spec.InitContainers)-1]
		} else {
			config.ContainerImage = newPod.Spec.Containers[len(newPod.Spec.Containers)-1].Image
			newPod.Spec.Containers = newPod.Spec.Containers[:len(newPod.Spec.Containers)-1]
		}
	}

	if native {
		spec := GetNativeSidecarContainerSpec(config, nil)
		if customImage {
			spec.StartupProbe = nil
		}
		newPod.Spec.InitContainers = append([]corev1.Container{spec}, newPod.Spec.InitContainers...)
	} else {
		newPod.Spec.Containers = append([]corev1.Container{GetSidecarContainerSpec(config, nil /*credentialConfig*/)}, newPod.Spec.Containers...)
	}
	newPod.Spec.Volumes = append(GetSidecarContainerVolumeSpec(newPod.Spec.Volumes...), newPod.Spec.Volumes...)

	return &newPod
}

func generatePatch(t *testing.T, originalPod *corev1.Pod, newPod *corev1.Pod) admission.Response {
	t.Helper()

	return admission.PatchResponseFromRaw(serialize(t, originalPod), serialize(t, newPod))
}

func wantResponseWithIstio(t *testing.T, customImage bool, nativeCustomImage, native bool) admission.Response {
	t.Helper()

	originalPod := validInputPodWithSettings(customImage, nativeCustomImage)
	if native {
		originalPod.Spec.InitContainers = append([]corev1.Container{istioContainer}, originalPod.Spec.InitContainers...)
	} else {
		originalPod.Spec.Containers = append([]corev1.Container{istioContainer}, originalPod.Spec.Containers...)
	}

	newPod := validInputPodWithSettings(customImage, nativeCustomImage)
	config := FakeConfig()
	if customImage {
		config.ContainerImage = newPod.Spec.Containers[len(newPod.Spec.Containers)-1].Image
		newPod.Spec.Containers = newPod.Spec.Containers[:len(newPod.Spec.Containers)-1]
	}

	if native {
		spec := GetNativeSidecarContainerSpec(config, nil /*credentialConfig*/)
		if customImage {
			spec.StartupProbe = nil
		}
		newPod.Spec.InitContainers = append([]corev1.Container{istioContainer, spec}, newPod.Spec.InitContainers...)
	} else {
		newPod.Spec.Containers = append([]corev1.Container{istioContainer, GetSidecarContainerSpec(config, nil /*credentialConfig*/)}, newPod.Spec.Containers...)
	}
	newPod.Spec.Volumes = append(GetSidecarContainerVolumeSpec(newPod.Spec.Volumes...), newPod.Spec.Volumes...)

	return admission.PatchResponseFromRaw(serialize(t, originalPod), serialize(t, newPod))
}

func nativeSupportNodes() []corev1.Node {
	return []corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					KubeletVersion: "1.29.1-gke.1670000",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node2",
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					KubeletVersion: "1.29.1-gke.1670000",
				},
			},
		},
	}
}

func regularSidecarSupportNodes() []corev1.Node {
	return []corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					KubeletVersion: "1.28.3-gke.1111000",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node2",
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					KubeletVersion: "1.28.3-gke.1111000",
				},
			},
		},
	}
}

// uninitializedNode returns a node registered before kubelet reported its first status,
// so Status.NodeInfo is empty.
func uninitializedNode() corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-uninitialized",
		},
	}
}

func skewVersionNodes() []corev1.Node {
	return []corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					KubeletVersion: "1.29.1-gke.1670000",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node2",
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					KubeletVersion: "1.28.3-gke.1111000",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node3",
			},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					KubeletVersion: "1.29.1-gke.1670000",
				},
			},
		},
	}
}

// Only testing modification logic on a pod with a sidecar already injected because when this method is called if the sidecar is not present it would have already failed
func TestModifyPodSpecForGCSFuseProfiles(t *testing.T) {
	// Define common structures to be added
	expectedGate := corev1.PodSchedulingGate{Name: BucketScanPendingSchedulingGate}
	expectedDefaultCacheVolume := corev1.Volume{
		Name:         SidecarContainerCacheVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}
	expectedEphemeralVolume := EphemeralFileCacheVolume
	expectedRAMVolume := RamFileCacheVolume
	expectedDefaultCacheMount := corev1.VolumeMount{
		Name:      SidecarContainerCacheVolumeName,
		MountPath: SidecarContainerCacheVolumeMountPath,
	}
	expectedEphemeralMount := EphemeralFileCacheVolumeMount
	expectedRAMMount := RamFileCacheVolumeMount

	testCases := []struct {
		name               string
		inputPod           *corev1.Pod
		wantPod            *corev1.Pod
		cacheCreatedByUser bool
		isSharedMount      bool
		enableProfilesV2   bool
		expectErr          bool
	}{
		{
			name: "pod with sidecar in containers list, already has existing scheduling gate",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Containers: []corev1.Container{
						{Name: "app-container"},
						{Name: GcsFuseSidecarName},
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Volumes:         []corev1.Volume{expectedEphemeralVolume, expectedRAMVolume},
					Containers: []corev1.Container{
						{Name: "app-container"},
						{
							Name: GcsFuseSidecarName,
							VolumeMounts: []corev1.VolumeMount{
								expectedEphemeralMount,
								expectedRAMMount,
							},
						},
					},
				},
			},
		},
		{
			name: "pod with sidecar in containers list",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "app-container"},
						{Name: GcsFuseSidecarName},
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Volumes:         []corev1.Volume{expectedEphemeralVolume, expectedRAMVolume},
					Containers: []corev1.Container{
						{Name: "app-container"},
						{
							Name: GcsFuseSidecarName,
							VolumeMounts: []corev1.VolumeMount{
								expectedEphemeralMount,
								expectedRAMMount,
							},
						},
					},
				},
			},
		},
		{
			name: "pod with sidecar in init containers list",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: GcsFuseSidecarName},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Volumes:         []corev1.Volume{expectedEphemeralVolume, expectedRAMVolume},
					InitContainers: []corev1.Container{
						{
							Name: GcsFuseSidecarName,
							VolumeMounts: []corev1.VolumeMount{
								expectedEphemeralMount,
								expectedRAMMount,
							},
						},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
		},
		{
			name: "pod with sidecar in init containers list but has existing volume mounts",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: GcsFuseSidecarName, VolumeMounts: []corev1.VolumeMount{
							expectedEphemeralMount, expectedRAMMount,
						}},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Volumes:         []corev1.Volume{expectedEphemeralVolume, expectedRAMVolume},
					InitContainers: []corev1.Container{
						{
							Name: GcsFuseSidecarName,
							VolumeMounts: []corev1.VolumeMount{
								expectedEphemeralMount,
								expectedRAMMount,
							},
						},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
		},
		{
			name: "pod with sidecar in init containers list but has existing volume mounts - missing one mount",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: GcsFuseSidecarName, VolumeMounts: []corev1.VolumeMount{
							expectedEphemeralMount,
						}},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Volumes:         []corev1.Volume{expectedEphemeralVolume, expectedRAMVolume},
					InitContainers: []corev1.Container{
						{
							Name: GcsFuseSidecarName,
							VolumeMounts: []corev1.VolumeMount{
								expectedEphemeralMount,
								expectedRAMMount,
							},
						},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
		},
		{
			name: "pod with sidecar in init containers list but has existing volume - missing one",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
				},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{expectedEphemeralVolume},
					InitContainers: []corev1.Container{
						{Name: GcsFuseSidecarName},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Volumes:         []corev1.Volume{expectedEphemeralVolume, expectedRAMVolume},
					InitContainers: []corev1.Container{
						{
							Name: GcsFuseSidecarName,
							VolumeMounts: []corev1.VolumeMount{
								expectedEphemeralMount,
								expectedRAMMount,
							},
						},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
		},
		{
			name: "pod with no sidecar",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
				},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{expectedEphemeralVolume},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Volumes:         []corev1.Volume{expectedEphemeralVolume, expectedRAMVolume},
					InitContainers: []corev1.Container{
						{
							Name: GcsFuseSidecarName,
							VolumeMounts: []corev1.VolumeMount{
								expectedEphemeralMount,
								expectedRAMMount,
							},
						},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			expectErr: true,
		},
		{
			name: "pod with user provided cache volume, should add user created cache volume label set to true",
			// Passed by the webhook handler.
			cacheCreatedByUser: true,
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Containers: []corev1.Container{
						{Name: "app-container"},
						{
							Name: GcsFuseSidecarName,
							VolumeMounts: []corev1.VolumeMount{
								expectedDefaultCacheMount,
							},
						},
					},
					// User provided cache volume.
					Volumes: []corev1.Volume{expectedDefaultCacheVolume},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-pod-1",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel: "true",
						// Should trigger this annotation.
						GcsfuseCacheCreatedByUserLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Volumes:         []corev1.Volume{expectedDefaultCacheVolume, expectedEphemeralVolume, expectedRAMVolume},
					Containers: []corev1.Container{
						{Name: "app-container"},
						{
							Name: GcsFuseSidecarName,
							VolumeMounts: []corev1.VolumeMount{
								expectedDefaultCacheMount,
								expectedEphemeralMount,
								expectedRAMMount,
							},
						},
					},
				},
			},
		},
		{
			name: "pod with shared node mount, should inject profile label and scheduling gate but not sidecar cache",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "shared-mount-pod",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "shared-mount-pod",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			isSharedMount: true,
		},
		{
			name: "pod with shared node mount and user provided cache volume, should inject profile label, scheduling gate, and cache created by user label",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "shared-mount-pod-user-provided-cache",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "shared-mount-pod-user-provided-cache",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel:    "true",
						GcsfuseCacheCreatedByUserLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{expectedGate},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			cacheCreatedByUser: true,
			isSharedMount:      true,
		},
		{
			name: "profiles v2 pod with sidecar skips scheduling gate",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "v2-pod",
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: GcsFuseSidecarName},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "v2-pod",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{expectedEphemeralVolume, expectedRAMVolume},
					InitContainers: []corev1.Container{
						{
							Name: GcsFuseSidecarName,
							VolumeMounts: []corev1.VolumeMount{
								expectedEphemeralMount,
								expectedRAMMount,
							},
						},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			enableProfilesV2: true,
		},
		{
			name: "profiles v2 pod skips scheduling gate and keeps unrelated gate",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "v2-pod-existing",
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{{Name: "example.com/custom-gate"}},
					InitContainers: []corev1.Container{
						{Name: GcsFuseSidecarName},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "v2-pod-existing",
					Labels: map[string]string{
						GcsfuseProfilesManagedLabel: "true",
					},
				},
				Spec: corev1.PodSpec{
					SchedulingGates: []corev1.PodSchedulingGate{{Name: "example.com/custom-gate"}},
					Volumes:         []corev1.Volume{expectedEphemeralVolume, expectedRAMVolume},
					InitContainers: []corev1.Container{
						{
							Name: GcsFuseSidecarName,
							VolumeMounts: []corev1.VolumeMount{
								expectedEphemeralMount,
								expectedRAMMount,
							},
						},
					},
					Containers: []corev1.Container{
						{Name: "app-container"},
					},
				},
			},
			enableProfilesV2: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Create a deep copy to avoid modifying the original test case data
			podToModify := tc.inputPod.DeepCopy()

			// The function doesn't actually use the client or context,
			// so we can pass in nil or empty values.
			err := ModifyPodSpecForGCSFuseProfiles(podToModify, tc.cacheCreatedByUser, tc.isSharedMount, tc.enableProfilesV2)
			if err != nil || tc.expectErr {
				if !tc.expectErr {
					t.Fatalf("ModifyPodSpecForGcsfuseProfiles() returned an unexpected error: %v", err)
				}
				// If we expected an error and got one, the test passes.
				if err == nil {
					t.Fatalf("ModifyPodSpecForGcsfuseProfiles() expected to return an error but got nil")
				}
				return
			}
			if diff := cmp.Diff(tc.wantPod, podToModify); diff != "" {
				t.Errorf("ModifyPodSpecForGcsfuseProfiles() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func validInputPodWithWorkloadIdentity(configMapName string) *corev1.Pod {
	pod := validInputPod()
	pod.ObjectMeta.Namespace = testNamespace
	if configMapName != "" {
		pod.ObjectMeta.Annotations[GCPWorkloadIdentityCredentialConfigMapAnnotation] = configMapName
	}
	return pod
}

func wantWorkloadIdentityResponse(t *testing.T, configMapName string) admission.Response {
	t.Helper()
	originalPod := validInputPodWithWorkloadIdentity(configMapName)
	newPod := *modifySpecWithWorkloadIdentity(*originalPod, configMapName)
	return generatePatch(t, originalPod, &newPod)
}

func modifySpecWithWorkloadIdentity(newPod corev1.Pod, configMapName string) *corev1.Pod {
	config := FakeConfig()

	// Create sidecar credential configuration
	var sidecarCredentialConfig *SidecarContainerCredentialConfiguration
	if configMapName != "" {
		sidecarCredentialConfig = &SidecarContainerCredentialConfiguration{
			GacEnv: &corev1.EnvVar{
				Name:  "GOOGLE_APPLICATION_CREDENTIALS",
				Value: fmt.Sprintf("%s/%s", SidecarContainerWICredentialConfigMapVolumeMountPath, "credential-configuration.json"),
			},
			CredentialVolumeMounts: []corev1.VolumeMount{
				{Name: SidecarContainerWITokenVolumeName, MountPath: "/var/run/service-account"},
				{Name: SidecarContainerWICredentialConfigMapVolumeName, MountPath: SidecarContainerWICredentialConfigMapVolumeMountPath},
			},
		}

		// Add the workload identity volumes
		newPod.Spec.Volumes = append(newPod.Spec.Volumes,
			corev1.Volume{
				Name: SidecarContainerWITokenVolumeName,
				VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{
						Sources: []corev1.VolumeProjection{
							{
								ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
									Audience:          "https://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/test-pool/providers/test-provider",
									ExpirationSeconds: &tokenExpirationSeconds,
									Path:              "token",
								},
							},
						},
						DefaultMode: &defaultMode,
					},
				},
			},
			corev1.Volume{
				Name: SidecarContainerWICredentialConfigMapVolumeName,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: configMapName,
						},
						DefaultMode: &defaultMode,
					},
				},
			},
		)
	}

	// Add native sidecar container
	newPod.Spec.InitContainers = append([]corev1.Container{GetNativeSidecarContainerSpec(config, sidecarCredentialConfig)}, newPod.Spec.InitContainers...)
	newPod.Spec.Volumes = append(GetSidecarContainerVolumeSpec(newPod.Spec.Volumes...), newPod.Spec.Volumes...)

	return &newPod
}

func wantAdditionalVolumeMountsResponse(t *testing.T, configMapName string, additionalMounts string) admission.Response {
	t.Helper()
	originalPod := validInputPodWithWorkloadIdentity(configMapName)
	originalPod.Annotations[AdditionalVolumeMountsAnnotation] = additionalMounts
	originalPod.Spec.Volumes = append(originalPod.Spec.Volumes,
		corev1.Volume{Name: "binary-volume", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		corev1.Volume{Name: "meta-certs-vol", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	)

	newPod := *modifySpecWithAdditionalVolumeMounts(*originalPod, configMapName, additionalMounts)
	return generatePatch(t, originalPod, &newPod)
}

func modifySpecWithAdditionalVolumeMounts(newPod corev1.Pod, configMapName string, additionalMounts string) *corev1.Pod {
	config := FakeConfig()

	var sidecarCredentialConfig *SidecarContainerCredentialConfiguration
	if configMapName != "" {
		sidecarCredentialConfig = &SidecarContainerCredentialConfiguration{
			GacEnv: &corev1.EnvVar{
				Name:  "GOOGLE_APPLICATION_CREDENTIALS",
				Value: fmt.Sprintf("%s/%s", SidecarContainerWICredentialConfigMapVolumeMountPath, "credential-configuration.json"),
			},
			CredentialVolumeMounts: []corev1.VolumeMount{
				{Name: SidecarContainerWITokenVolumeName, MountPath: "/var/run/service-account"},
				{Name: SidecarContainerWICredentialConfigMapVolumeName, MountPath: SidecarContainerWICredentialConfigMapVolumeMountPath},
			},
		}

		newPod.Spec.Volumes = append(newPod.Spec.Volumes,
			corev1.Volume{
				Name: SidecarContainerWITokenVolumeName,
				VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{
						Sources: []corev1.VolumeProjection{
							{
								ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
									Audience:          "https://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/test-pool/providers/test-provider",
									ExpirationSeconds: &tokenExpirationSeconds,
									Path:              "token",
								},
							},
						},
						DefaultMode: &defaultMode,
					},
				},
			},
			corev1.Volume{
				Name: SidecarContainerWICredentialConfigMapVolumeName,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: configMapName,
						},
						DefaultMode: &defaultMode,
					},
				},
			},
		)

		if additionalMounts != "" {
			mounts := strings.Split(additionalMounts, ",")
			for _, mount := range mounts {
				mount = strings.TrimSpace(mount)
				if mount == "" {
					continue
				}
				volName, mountPath, found := strings.Cut(mount, ":")
				if found {
					volName = strings.TrimSpace(volName)
					mountPath = strings.TrimSpace(mountPath)
					sidecarCredentialConfig.CredentialVolumeMounts = append(sidecarCredentialConfig.CredentialVolumeMounts, corev1.VolumeMount{
						Name:      volName,
						MountPath: mountPath,
						ReadOnly:  true,
					})
				}
			}
		}
	}

	newPod.Spec.InitContainers = append([]corev1.Container{GetNativeSidecarContainerSpec(config, sidecarCredentialConfig)}, newPod.Spec.InitContainers...)
	newPod.Spec.Volumes = append(GetSidecarContainerVolumeSpec(newPod.Spec.Volumes...), newPod.Spec.Volumes...)

	return &newPod
}

func TestOIDCAuthenticationWithHostNetwork(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                string
		inputPod            *corev1.Pod
		expectError         bool
		expectedErrorSubstr string
	}{
		{
			name: "reject pod with hostNetwork=true and OIDC annotation",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: testNamespace,
					Annotations: map[string]string{
						GcsFuseVolumeEnableAnnotation:                    "true",
						GCPWorkloadIdentityCredentialConfigMapAnnotation: "workload-identity-credentials",
					},
				},
				Spec: corev1.PodSpec{
					HostNetwork:                   true,
					Containers:                    []corev1.Container{{Name: "app-container"}},
					Volumes:                       []corev1.Volume{},
					TerminationGracePeriodSeconds: ptr.To[int64](60),
				},
			},
			expectError:         true,
			expectedErrorSubstr: "OIDC authentication",
		},
		{
			name: "allow pod with hostNetwork=true without OIDC annotation",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: testNamespace,
					Annotations: map[string]string{
						GcsFuseVolumeEnableAnnotation: "true",
					},
				},
				Spec: corev1.PodSpec{
					HostNetwork:                   true,
					Containers:                    []corev1.Container{{Name: "app-container"}},
					Volumes:                       []corev1.Volume{},
					TerminationGracePeriodSeconds: ptr.To[int64](60),
				},
			},
			expectError: false,
		},
		{
			name: "allow pod with OIDC annotation without hostNetwork",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: testNamespace,
					Annotations: map[string]string{
						GcsFuseVolumeEnableAnnotation:                    "true",
						GCPWorkloadIdentityCredentialConfigMapAnnotation: "workload-identity-credentials",
					},
				},
				Spec: corev1.PodSpec{
					HostNetwork:                   false,
					Containers:                    []corev1.Container{{Name: "app-container"}},
					Volumes:                       []corev1.Volume{},
					TerminationGracePeriodSeconds: ptr.To[int64](60),
				},
			},
			expectError: false,
		},
		{
			name: "allow pod without hostNetwork and without OIDC annotation",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: testNamespace,
					Annotations: map[string]string{
						GcsFuseVolumeEnableAnnotation: "true",
					},
				},
				Spec: corev1.PodSpec{
					HostNetwork:                   false,
					Containers:                    []corev1.Container{{Name: "app-container"}},
					Volumes:                       []corev1.Volume{},
					TerminationGracePeriodSeconds: ptr.To[int64](60),
				},
			},
			expectError: false,
		},
		{
			name: "allow pod with hostNetwork=true and empty OIDC annotation",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: testNamespace,
					Annotations: map[string]string{
						GcsFuseVolumeEnableAnnotation:                    "true",
						GCPWorkloadIdentityCredentialConfigMapAnnotation: "",
					},
				},
				Spec: corev1.PodSpec{
					HostNetwork:                   true,
					Containers:                    []corev1.Container{{Name: "app-container"}},
					Volumes:                       []corev1.Volume{},
					TerminationGracePeriodSeconds: ptr.To[int64](60),
				},
			},
			expectError: false, // Empty annotation value should be ignored
		},
		{
			name: "allow pod with hostNetwork=true and executable credential configuration",
			inputPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: testNamespace,
					Annotations: map[string]string{
						GcsFuseVolumeEnableAnnotation:                    "true",
						GCPWorkloadIdentityCredentialConfigMapAnnotation: "executable-credentials",
					},
				},
				Spec: corev1.PodSpec{
					HostNetwork:                   true,
					Containers:                    []corev1.Container{{Name: "app-container"}},
					Volumes:                       []corev1.Volume{},
					TerminationGracePeriodSeconds: ptr.To[int64](60),
				},
			},
			expectError: false, // Executable credentials should be ALLOWED on hostNetwork pods
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Create fake clientset with necessary ConfigMap for OIDC tests
			fakeClient := fake.NewSimpleClientset()
			if tc.inputPod.Annotations[GCPWorkloadIdentityCredentialConfigMapAnnotation] != "" {
				configJson := `{
							"audience": "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/test-pool/providers/test-provider",
							"credential_source": {
								"file": "/var/run/service-account/token"
							}
						}`
				if tc.inputPod.Annotations[GCPWorkloadIdentityCredentialConfigMapAnnotation] == "executable-credentials" {
					configJson = `{
							"audience": "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/test-pool/providers/test-provider",
							"credential_source": {
								"executable": {
									"command": "/scripts/fetch-token"
								}
							}
						}`
				}
				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      tc.inputPod.Annotations[GCPWorkloadIdentityCredentialConfigMapAnnotation],
						Namespace: testNamespace,
					},
					Data: map[string]string{
						"credential-configuration.json": configJson,
					},
				}
				_, err := fakeClient.CoreV1().ConfigMaps(testNamespace).Create(context.Background(), configMap, metav1.CreateOptions{})
				if err != nil {
					t.Fatalf("Failed to create test ConfigMap: %v", err)
				}
			}

			// Create informer factory
			informerFactory := informers.NewSharedInformerFactory(fakeClient, time.Hour)
			nodeInformer := informerFactory.Core().V1().Nodes()
			nodeInformer.Informer() // Initialize the informer

			// Create test nodes
			testNode := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node",
				},
				Status: corev1.NodeStatus{
					NodeInfo: corev1.NodeSystemInfo{
						KubeletVersion: "v1.29.0-gke.1234",
					},
				},
			}
			_, err := fakeClient.CoreV1().Nodes().Create(context.Background(), testNode, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Failed to create test node: %v", err)
			}

			// Start informer and wait for cache sync
			stopCh := make(chan struct{})
			defer close(stopCh)
			informerFactory.Start(stopCh)
			informerFactory.WaitForCacheSync(stopCh)

			// Create SidecarInjector
			si := &SidecarInjector{
				Client:                 nil,
				K8SClient:              fakeClient,
				Config:                 FakeConfig(),
				MetadataPrefetchConfig: FakePrefetchConfig(),
				Decoder:                admission.NewDecoder(runtime.NewScheme()),
				NodeLister:             nodeInformer.Lister(),
				PodTemplateLister:      informerFactory.Core().V1().PodTemplates().Lister(),
			}

			// Marshal the pod to create admission request
			podJSON, err := json.Marshal(tc.inputPod)
			if err != nil {
				t.Fatalf("Failed to marshal pod: %v", err)
			}

			// Create admission request
			req := admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Operation: admissionv1.Create,
					Object: runtime.RawExtension{
						Raw: podJSON,
					},
				},
			}

			// Call Handle
			resp := si.Handle(context.Background(), req)

			// Verify response
			if tc.expectError {
				if resp.Allowed {
					t.Errorf("Expected request to be denied, but it was allowed")
				}
				if tc.expectedErrorSubstr != "" && !strings.Contains(resp.Result.Message, tc.expectedErrorSubstr) {
					t.Errorf("Expected error message to contain %q, but got: %q", tc.expectedErrorSubstr, resp.Result.Message)
				}
				if resp.Result.Code != http.StatusBadRequest {
					t.Errorf("Expected status code %d, but got: %d", http.StatusBadRequest, resp.Result.Code)
				}
			} else {
				if !resp.Allowed {
					t.Errorf("Expected request to be allowed, but it was denied with: %v", resp.Result)
				}
			}
		})
	}
}

func TestSharedNodeMountWebhook(t *testing.T) {
	t.Parallel()

	sharedPV := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "shared-pv",
		},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver: util.GCSFuseCsiDriverName,
					VolumeAttributes: map[string]string{
						"sharedMount": "true",
					},
				},
			},
		},
	}

	sharedPVWithLabel := sharedPV.DeepCopy()
	sharedPVWithLabel.Labels = map[string]string{
		SharedMountLabel: "true",
	}
	sharedPVWithLabel.Spec.CSI.VolumeAttributes[util.VolumeContextKeyPVName] = sharedPV.Name

	sharedPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-pvc",
			Namespace: "default",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "shared-pv",
		},
	}

	sharedProfileSC := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: "shared-profile-sc",
			Labels: map[string]string{
				putil.LabelProfile: "true",
			},
		},
		Provisioner: util.GCSFuseCsiDriverName,
		Parameters: map[string]string{
			"sharedMount": "true",
		},
	}

	sharedPVCWithProfile := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-pvc",
			Namespace: "default",
			Annotations: map[string]string{
				MounterPodTemplateAnnotation: "mounter-template",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: ptr.To("shared-profile-sc"),
			VolumeName:       "shared-pv",
		},
	}

	sharedPVCWithAnnotation := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-pvc",
			Namespace: "default",
			Annotations: map[string]string{
				MounterPodTemplateAnnotation: "mounter-template",
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "shared-pv",
		},
	}

	podTemplate := &corev1.PodTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mounter-template",
			Namespace: "default",
		},
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				SecurityContext: &corev1.PodSecurityContext{
					FSGroup: ptr.To[int64](2001),
				},
			},
		},
	}

	mixedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mixed-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{
					Name: "shared-vol",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "shared-pvc",
						},
					},
				},
				{
					Name: "standard-vol",
					VolumeSource: corev1.VolumeSource{
						CSI: &corev1.CSIVolumeSource{
							Driver: util.GCSFuseCsiDriverName,
						},
					},
				},
			},
		},
	}

	sharedOnlyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-only-pod",
			Namespace: "default",
			Annotations: map[string]string{
				GcsFuseVolumeEnableAnnotation: "true",
			},
		},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{
					Name: "shared-vol",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "shared-pvc",
						},
					},
				},
			},
			Containers: []corev1.Container{
				{
					Name: "app-container",
				},
			},
		},
	}

	sharedOnlyPodWithProfileMutated := sharedOnlyPod.DeepCopy()
	sharedOnlyPodWithProfileMutated.Labels = map[string]string{
		GcsfuseProfilesManagedLabel: "true",
	}
	sharedOnlyPodWithProfileMutated.Spec.SchedulingGates = []corev1.PodSchedulingGate{
		{Name: BucketScanPendingSchedulingGate},
	}

	workloadPodMismatchFSGroup := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "workload-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{
				FSGroup: ptr.To[int64](1001), // fsGroup (1001) does not match the volume's PodTemplate fsGroup (2001)
			},
			Volumes: []corev1.Volume{
				{
					Name: "shared-vol",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "shared-pvc",
						},
					},
				},
			},
		},
	}

	workloadPodMatchFSGroup := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "workload-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{
				FSGroup: ptr.To[int64](2001), // fsGroup (2001) matches the volume's PodTemplate fsGroup (2001)
			},
			Volumes: []corev1.Volume{
				{
					Name: "shared-vol",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "shared-pvc",
						},
					},
				},
			},
		},
	}

	workloadPodNoFSGroup := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "workload-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{
					Name: "shared-vol",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "shared-pvc",
						},
					},
				},
			},
		},
	}

	podTemplateNoFSGroup := &corev1.PodTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mounter-template",
			Namespace: "default",
		},
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{},
		},
	}

	podMismatchSA := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "workload-pod-mismatch-sa", Namespace: "default"},
		Spec: corev1.PodSpec{
			ServiceAccountName: "wrong-sa",
			Volumes: []corev1.Volume{
				{Name: "shared-vol", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared-pvc"}}},
			},
		},
	}

	podMatchSA := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "workload-pod-match-sa", Namespace: "default"},
		Spec: corev1.PodSpec{
			ServiceAccountName: "mounter-sa",
			Volumes: []corev1.Volume{
				{Name: "shared-vol", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared-pvc"}}},
			},
		},
	}

	podMissingSA := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "workload-pod-missing-sa", Namespace: "default"},
		Spec: corev1.PodSpec{
			ServiceAccountName: "",
			Volumes: []corev1.Volume{
				{Name: "shared-vol", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared-pvc"}}},
			},
		},
	}

	podDefaultSA := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "workload-pod-default-sa", Namespace: "default"},
		Spec: corev1.PodSpec{
			ServiceAccountName: "default",
			Volumes: []corev1.Volume{
				{Name: "shared-vol", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "shared-pvc"}}},
			},
		},
	}

	templateWithSA := &corev1.PodTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "mounter-template", Namespace: "default"},
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{ServiceAccountName: "mounter-sa"},
		},
	}

	templateDefaultSA := &corev1.PodTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "mounter-template", Namespace: "default"},
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{ServiceAccountName: "default"},
		},
	}

	templateMissingSA := &corev1.PodTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "mounter-template", Namespace: "default"},
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{ServiceAccountName: ""},
		},
	}

	testCases := []struct {
		name                   string
		objects                []runtime.Object
		requestObj             runtime.Object
		requestKind            string
		wantResponse           admission.Response
		enableProfiles         bool
		disableSharedNodeMount bool
	}{
		{
			name:                   "PersistentVolume using shared node mount is rejected when EnableSharedNodeMount is false.",
			objects:                []runtime.Object{sharedPV},
			requestObj:             sharedPV,
			requestKind:            "PersistentVolume",
			disableSharedNodeMount: true,
			wantResponse:           admission.Errored(http.StatusBadRequest, fmt.Errorf("shared node mount is not supported or enabled on this cluster")),
		},
		{
			name:                   "Pod using shared node mount is rejected when EnableSharedNodeMount is false.",
			objects:                []runtime.Object{sharedPV, sharedPVCWithAnnotation, podTemplateNoFSGroup},
			requestObj:             sharedOnlyPod,
			requestKind:            "Pod",
			disableSharedNodeMount: true,
			wantResponse:           admission.Errored(http.StatusBadRequest, fmt.Errorf("volume %q uses shared node mount, which is not supported or enabled on this cluster", "shared-vol")),
		},
		{
			name:         "PersistentVolume using shared node mount is labeled with the shared-mount label.",
			objects:      []runtime.Object{sharedPV},
			requestObj:   sharedPV,
			requestKind:  "PersistentVolume",
			wantResponse: admission.PatchResponseFromRaw(serialize(t, sharedPV), serialize(t, sharedPVWithLabel)),
		},
		{
			name:         "Pod mixing standard and shared node mount GCSFuse volumes is rejected.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, podTemplateNoFSGroup},
			requestObj:   mixedPod,
			requestKind:  "Pod",
			wantResponse: admission.Errored(http.StatusBadRequest, fmt.Errorf("mixing shared node mount and non-shared node mount GCSFuse volumes in the same Pod is not allowed")),
		},
		{
			name:         "Pod using only shared node mount GCSFuse volumes bypasses sidecar injection.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, podTemplateNoFSGroup},
			requestObj:   sharedOnlyPod,
			requestKind:  "Pod",
			wantResponse: admission.Allowed("No sidecar injection required for shared node mount mode."),
		},
		{
			name:         "Pod using shared node mount is rejected if PVC is missing PodTemplate annotation.",
			objects:      []runtime.Object{sharedPV, sharedPVC},
			requestObj:   sharedOnlyPod,
			requestKind:  "Pod",
			wantResponse: admission.Errored(http.StatusBadRequest, fmt.Errorf("volume %q uses shared node mount but its PVC %q is missing a referenced PodTemplate annotation %q", "shared-vol", "shared-pvc", MounterPodTemplateAnnotation)),
		},
		{
			name:         "Pod is rejected if its fsGroup does not match the volume's PodTemplate fsGroup.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, podTemplate},
			requestObj:   workloadPodMismatchFSGroup,
			requestKind:  "Pod",
			wantResponse: admission.Errored(http.StatusBadRequest, fmt.Errorf("Pod fsGroup 1001 does not match the one specified in volume's PodTemplate %q (2001)", "mounter-template")),
		},
		{
			name:         "Pod is allowed if its fsGroup matches the volume's PodTemplate fsGroup.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, podTemplate},
			requestObj:   workloadPodMatchFSGroup,
			requestKind:  "Pod",
			wantResponse: admission.Allowed("No sidecar injection required for shared node mount mode."),
		},
		{
			name:         "Pod is rejected if its fsGroup is not set but the volume's PodTemplate requires one.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, podTemplate},
			requestObj:   workloadPodNoFSGroup,
			requestKind:  "Pod",
			wantResponse: admission.Errored(http.StatusBadRequest, fmt.Errorf("Pod fsGroup is not set, but volume's PodTemplate %q requires fsGroup %d", "mounter-template", 2001)),
		},
		{
			name:         "Pod is rejected if its fsGroup is set but the volume's PodTemplate does not specify one.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, podTemplateNoFSGroup},
			requestObj:   workloadPodMatchFSGroup,
			requestKind:  "Pod",
			wantResponse: admission.Errored(http.StatusBadRequest, fmt.Errorf("Pod has fsGroup set, but volume's PodTemplate %q does not specify one (not allowed for shared node mount)", "mounter-template")),
		},
		{
			name:         "Pod is allowed if neither the Pod nor the volume's PodTemplate specify an fsGroup.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, podTemplateNoFSGroup},
			requestObj:   workloadPodNoFSGroup,
			requestKind:  "Pod",
			wantResponse: admission.Allowed("No sidecar injection required for shared node mount mode."),
		},
		{
			name:         "Pod is rejected if its serviceAccountName does not match the volume's PodTemplate serviceAccountName.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, templateWithSA},
			requestObj:   podMismatchSA,
			requestKind:  "Pod",
			wantResponse: admission.Errored(http.StatusBadRequest, fmt.Errorf("Pod serviceAccountName %q does not match the one specified in volume's PodTemplate %q (%q)", "wrong-sa", "mounter-template", "mounter-sa")),
		},
		{
			name:         "Pod is allowed if its serviceAccountName matches the volume's PodTemplate serviceAccountName.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, templateWithSA},
			requestObj:   podMatchSA,
			requestKind:  "Pod",
			wantResponse: admission.Allowed("No sidecar injection required for shared node mount mode."),
		},
		{
			name:         "Pod is allowed if both the Pod and the volume's PodTemplate leave serviceAccountName blank.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, templateMissingSA},
			requestObj:   podMissingSA,
			requestKind:  "Pod",
			wantResponse: admission.Allowed("No sidecar injection required for shared node mount mode."),
		},
		{
			name:         "Pod is allowed if Pod specifies default and the volume's PodTemplate leaves serviceAccountName blank.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, templateMissingSA},
			requestObj:   podDefaultSA,
			requestKind:  "Pod",
			wantResponse: admission.Allowed("No sidecar injection required for shared node mount mode."),
		},
		{
			name:         "Pod is allowed if Pod leaves serviceAccountName blank and the volume's PodTemplate specifies default.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, templateDefaultSA},
			requestObj:   podMissingSA,
			requestKind:  "Pod",
			wantResponse: admission.Allowed("No sidecar injection required for shared node mount mode."),
		},
		{
			name:         "Pod is allowed if both Pod and the volume's PodTemplate specify default serviceAccountName.",
			objects:      []runtime.Object{sharedPV, sharedPVCWithAnnotation, templateDefaultSA},
			requestObj:   podDefaultSA,
			requestKind:  "Pod",
			wantResponse: admission.Allowed("No sidecar injection required for shared node mount mode."),
		},
		{
			name:           "Pod using shared node mount with Profiles enabled is mutated with profile label and scheduling gate.",
			objects:        []runtime.Object{sharedProfileSC, sharedPVCWithProfile, sharedPV, podTemplateNoFSGroup},
			requestObj:     sharedOnlyPod,
			requestKind:    "Pod",
			wantResponse:   admission.PatchResponseFromRaw(serialize(t, sharedOnlyPod), serialize(t, sharedOnlyPodWithProfileMutated)),
			enableProfiles: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fakeClient := fake.NewSimpleClientset(tc.objects...)
			informerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			si := SidecarInjector{
				Decoder:                admission.NewDecoder(runtime.NewScheme()),
				Config:                 FakeConfig(),
				MetadataPrefetchConfig: FakePrefetchConfig(),
				K8SClient:              fakeClient,
				PvLister:               informerFactory.Core().V1().PersistentVolumes().Lister(),
				PvcLister:              informerFactory.Core().V1().PersistentVolumeClaims().Lister(),
				ScLister:               informerFactory.Storage().V1().StorageClasses().Lister(),
				PodTemplateLister:      informerFactory.Core().V1().PodTemplates().Lister(),
			}
			if tc.enableProfiles {
				si.Config.EnableGcsfuseProfiles = true
			}
			si.Config.EnableSharedNodeMount = !tc.disableSharedNodeMount

			stopCh := make(chan struct{})
			defer close(stopCh)
			informerFactory.Start(stopCh)
			informerFactory.WaitForCacheSync(stopCh)

			req := admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Operation: admissionv1.Create,
					Kind: metav1.GroupVersionKind{
						Group:   "",
						Version: "v1",
						Kind:    tc.requestKind,
					},
					Object: runtime.RawExtension{
						Raw: serialize(t, tc.requestObj),
					},
				},
			}

			gotResponse := si.Handle(context.Background(), req)

			if err := compareResponses(tc.wantResponse, gotResponse); err != nil {
				t.Errorf("for test case %q: %v", tc.name, err)
			}
		})
	}
}

func wantExecutableWorkloadIdentityResponse(t *testing.T, configMapName string) admission.Response {
	t.Helper()
	originalPod := validInputPodWithWorkloadIdentity(configMapName)
	newPod := *modifySpecWithExecutableWorkloadIdentity(*originalPod, configMapName)
	return generatePatch(t, originalPod, &newPod)
}

func modifySpecWithExecutableWorkloadIdentity(newPod corev1.Pod, configMapName string) *corev1.Pod {
	config := FakeConfig()

	var sidecarCredentialConfig *SidecarContainerCredentialConfiguration
	if configMapName != "" {
		sidecarCredentialConfig = &SidecarContainerCredentialConfiguration{
			GacEnv: &corev1.EnvVar{
				Name:  "GOOGLE_APPLICATION_CREDENTIALS",
				Value: fmt.Sprintf("%s/%s", SidecarContainerWICredentialConfigMapVolumeMountPath, "credential-configuration.json"),
			},
			CredentialVolumeMounts: []corev1.VolumeMount{
				{Name: SidecarContainerWICredentialConfigMapVolumeName, MountPath: SidecarContainerWICredentialConfigMapVolumeMountPath},
			},
			EnvVars: []corev1.EnvVar{
				{
					Name:  "GOOGLE_EXTERNAL_ACCOUNT_ALLOW_EXECUTABLES",
					Value: "1",
				},
			},
		}

		newPod.Spec.Volumes = append(newPod.Spec.Volumes,
			corev1.Volume{
				Name: SidecarContainerWICredentialConfigMapVolumeName,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: configMapName,
						},
						DefaultMode: &defaultMode,
					},
				},
			},
		)
	}

	newPod.Spec.InitContainers = append([]corev1.Container{GetNativeSidecarContainerSpec(config, sidecarCredentialConfig)}, newPod.Spec.InitContainers...)
	newPod.Spec.Volumes = append(GetSidecarContainerVolumeSpec(newPod.Spec.Volumes...), newPod.Spec.Volumes...)

	return &newPod
}

func TestHandleEviction(t *testing.T) {
	t.Parallel()

	si := SidecarInjector{
		Decoder: admission.NewDecoder(runtime.NewScheme()),
	}

	testCases := []struct {
		name        string
		podName     string
		namespace   string
		wantAllowed bool
		wantMessage string
	}{
		{
			name:        "Block eviction for mounter pod",
			podName:     util.MounterPodNamePrefix + "-12345",
			namespace:   "default",
			wantAllowed: false,
			wantMessage: "Eviction of Mounter Pod is not allowed",
		},
		{
			name:        "Allow eviction for non-mounter pod",
			podName:     "regular-pod-54321",
			namespace:   "default",
			wantAllowed: true,
			wantMessage: "Eviction allowed for non-Mounter Pod: \"regular-pod-54321\"",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			request := admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Kind: metav1.GroupVersionKind{
						Group:   "policy",
						Version: "v1",
						Kind:    "Eviction",
					},
					Name:      tc.podName,
					Namespace: tc.namespace,
					Operation: admissionv1.Create,
				},
			}

			response := si.Handle(context.Background(), request)

			if response.Allowed != tc.wantAllowed {
				t.Errorf("expected allowed: %v, got: %v", tc.wantAllowed, response.Allowed)
			}
			if tc.wantMessage != "" && !strings.Contains(response.Result.Message, tc.wantMessage) {
				t.Errorf("expected message to contain %q, got %q", tc.wantMessage, response.Result.Message)
			}
		})
	}
}

func TestValidateFSGroup(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		workloadFSGroup string
		targetFSGroup   string
		targetDesc      string
		wantErr         bool
		wantErrMsg      string
	}{
		{
			name:            "both workload and target have no fsGroup - should succeed",
			workloadFSGroup: "",
			targetFSGroup:   "",
			targetDesc:      "volume's PodTemplate \"mounter-template\"",
			wantErr:         false,
		},
		{
			name:            "workload and target have matching fsGroup - should succeed",
			workloadFSGroup: "1000",
			targetFSGroup:   "1000",
			targetDesc:      "volume's PodTemplate \"mounter-template\"",
			wantErr:         false,
		},
		{
			name:            "target has fsGroup, workload has no fsGroup - should return error",
			workloadFSGroup: "",
			targetFSGroup:   "1000",
			targetDesc:      "volume's PodTemplate \"mounter-template\"",
			wantErr:         true,
			wantErrMsg:      "Pod fsGroup is not set, but volume's PodTemplate \"mounter-template\" requires fsGroup 1000",
		},
		{
			name:            "target and workload have different fsGroups - should return error",
			workloadFSGroup: "2000",
			targetFSGroup:   "1000",
			targetDesc:      "volume's PodTemplate \"mounter-template\"",
			wantErr:         true,
			wantErrMsg:      "Pod fsGroup 2000 does not match the one specified in volume's PodTemplate \"mounter-template\" (1000)",
		},
		{
			name:            "workload has fsGroup, target has no fsGroup - should return error",
			workloadFSGroup: "1000",
			targetFSGroup:   "",
			targetDesc:      "volume's PodTemplate \"mounter-template\"",
			wantErr:         true,
			wantErrMsg:      "Pod has fsGroup set, but volume's PodTemplate \"mounter-template\" does not specify one (not allowed for shared node mount)",
		},
		{
			name:            "mounter pod targetDesc formatting",
			workloadFSGroup: "2000",
			targetFSGroup:   "1000",
			targetDesc:      "mounter pod",
			wantErr:         true,
			wantErrMsg:      "Pod fsGroup 2000 does not match the one specified in mounter pod (1000)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateFSGroup(tc.workloadFSGroup, tc.targetFSGroup, tc.targetDesc)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ValidateFSGroup(%q, %q, %q) expected error, got nil", tc.workloadFSGroup, tc.targetFSGroup, tc.targetDesc)
				}
				if tc.wantErrMsg != "" && !strings.Contains(err.Error(), tc.wantErrMsg) {
					t.Errorf("ValidateFSGroup(%q, %q, %q) error = %q, want substring %q", tc.workloadFSGroup, tc.targetFSGroup, tc.targetDesc, err.Error(), tc.wantErrMsg)
				}
			} else if err != nil {
				t.Fatalf("ValidateFSGroup(%q, %q, %q) unexpected error: %v", tc.workloadFSGroup, tc.targetFSGroup, tc.targetDesc, err)
			}
		})
	}
}

func TestValidateServiceAccountName(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		workloadSA string
		targetSA   string
		targetDesc string
		wantErr    bool
		wantErrMsg string
	}{
		{
			name:       "both SA empty - should succeed (default to default)",
			workloadSA: "",
			targetSA:   "",
			targetDesc: "volume's PodTemplate \"mounter-template\"",
			wantErr:    false,
		},
		{
			name:       "workload specifies default, target empty - should succeed",
			workloadSA: "default",
			targetSA:   "",
			targetDesc: "volume's PodTemplate \"mounter-template\"",
			wantErr:    false,
		},
		{
			name:       "workload empty, target specifies default - should succeed",
			workloadSA: "",
			targetSA:   "default",
			targetDesc: "volume's PodTemplate \"mounter-template\"",
			wantErr:    false,
		},
		{
			name:       "both specify matching custom SA - should succeed",
			workloadSA: "custom-sa",
			targetSA:   "custom-sa",
			targetDesc: "volume's PodTemplate \"mounter-template\"",
			wantErr:    false,
		},
		{
			name:       "SA mismatch with PodTemplate targetDesc - should return error",
			workloadSA: "wrong-sa",
			targetSA:   "mounter-sa",
			targetDesc: "volume's PodTemplate \"mounter-template\"",
			wantErr:    true,
			wantErrMsg: "Pod serviceAccountName \"wrong-sa\" does not match the one specified in volume's PodTemplate \"mounter-template\" (\"mounter-sa\")",
		},
		{
			name:       "SA mismatch with mounter pod targetDesc - should return error",
			workloadSA: "sa-1",
			targetSA:   "sa-2",
			targetDesc: "mounter pod",
			wantErr:    true,
			wantErrMsg: "Pod serviceAccountName \"sa-1\" does not match the one specified in mounter pod (\"sa-2\")",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateServiceAccountName(tc.workloadSA, tc.targetSA, tc.targetDesc)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ValidateServiceAccountName(%q, %q, %q) expected error, got nil", tc.workloadSA, tc.targetSA, tc.targetDesc)
				}
				if tc.wantErrMsg != "" && !strings.Contains(err.Error(), tc.wantErrMsg) {
					t.Errorf("ValidateServiceAccountName(%q, %q, %q) error = %q, want substring %q", tc.workloadSA, tc.targetSA, tc.targetDesc, err.Error(), tc.wantErrMsg)
				}
			} else if err != nil {
				t.Fatalf("ValidateServiceAccountName(%q, %q, %q) unexpected error: %v", tc.workloadSA, tc.targetSA, tc.targetDesc, err)
			}
		})
	}
}

func TestProfilesV2PVMutation(t *testing.T) {
	t.Parallel()

	newPV := func(driver, scName string, attrs, labels map[string]string) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pv", Labels: labels},
			Spec: corev1.PersistentVolumeSpec{
				StorageClassName: scName,
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver:           driver,
						VolumeAttributes: attrs,
					},
				},
			},
		}
	}

	testCases := []struct {
		name              string
		operation         admissionv1.Operation // defaults to Create
		enableProfiles    bool
		enableProfilesV2  bool
		enableSharedMount bool
		inputPV           *corev1.PersistentVolume
		wantPV            *corev1.PersistentVolume // nil expects Allowed with no patches
	}{
		{
			name:           "V1 flag off does not inject storageClassName",
			enableProfiles: true,
			inputPV:        newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", nil, nil),
		},
		{
			name:             "V2 flag has no effect when profiles disabled",
			enableProfilesV2: true,
			inputPV:          newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", nil, nil),
		},
		{
			name:             "V2 injects storageClassName when VolumeAttributes is nil",
			enableProfiles:   true,
			enableProfilesV2: true,
			inputPV:          newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", nil, nil),
			wantPV: newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", map[string]string{
				GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training",
			}, nil),
		},
		{
			name:             "V2 preserves existing VolumeAttributes when injecting storageClassName",
			enableProfiles:   true,
			enableProfilesV2: true,
			inputPV:          newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", map[string]string{"fuseMemoryAllocatableFactor": "0.5"}, nil),
			wantPV: newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", map[string]string{
				"fuseMemoryAllocatableFactor":          "0.5",
				GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training",
			}, nil),
		},
		{
			name:             "V2 is a no-op when storageClassName attribute already matches",
			enableProfiles:   true,
			enableProfilesV2: true,
			inputPV:          newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", map[string]string{GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training"}, nil),
		},
		{
			name:             "V2 overwrites mismatched storageClassName attribute",
			enableProfiles:   true,
			enableProfilesV2: true,
			inputPV:          newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", map[string]string{GcsfuseStorageClassNameVolumeAttribute: "wrong-sc"}, nil),
			wantPV: newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", map[string]string{
				GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training",
			}, nil),
		},
		{
			name:             "V2 skips PV with empty StorageClassName",
			enableProfiles:   true,
			enableProfilesV2: true,
			inputPV:          newPV(util.GCSFuseCsiDriverName, "", nil, nil),
		},
		{
			name:             "V2 removes sole stale storageClassName attribute when StorageClassName is empty",
			enableProfiles:   true,
			enableProfilesV2: true,
			inputPV:          newPV(util.GCSFuseCsiDriverName, "", map[string]string{GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training"}, nil),
			wantPV:           newPV(util.GCSFuseCsiDriverName, "", nil, nil),
		},
		{
			name:             "V2 removes stale storageClassName attribute and preserves other attributes when StorageClassName is empty",
			enableProfiles:   true,
			enableProfilesV2: true,
			inputPV: newPV(util.GCSFuseCsiDriverName, "", map[string]string{
				GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training",
				"mountOptions":                         "implicit-dirs",
			}, nil),
			wantPV: newPV(util.GCSFuseCsiDriverName, "", map[string]string{
				"mountOptions": "implicit-dirs",
			}, nil),
		},
		{
			name:              "V2 merges storageClassName injection with shared mount PV patch",
			enableProfiles:    true,
			enableProfilesV2:  true,
			enableSharedMount: true,
			inputPV:           newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", map[string]string{SharedMountVolumeAttribute: util.TrueStr}, nil),
			wantPV: newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", map[string]string{
				SharedMountVolumeAttribute:             util.TrueStr,
				util.VolumeContextKeyPVName:            "test-pv",
				GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training",
			}, map[string]string{SharedMountLabel: util.TrueStr}),
		},
		{
			name:             "V2 skips non-Create PersistentVolume operation",
			operation:        admissionv1.Update,
			enableProfiles:   true,
			enableProfilesV2: true,
			inputPV:          newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", nil, nil),
		},
		{
			name:             "V2 skips non-gcsfuse CSI PV",
			enableProfiles:   true,
			enableProfilesV2: true,
			inputPV:          newPV("pd.csi.storage.gke.io", "gcsfusecsi-training", nil, nil),
		},
		{
			name:             "V2 skips V1 bucket scan override annotation validation",
			enableProfiles:   true,
			enableProfilesV2: true,
			inputPV: func() *corev1.PersistentVolume {
				pv := newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", nil, nil)
				pv.Annotations = map[string]string{putil.AnnotationStatus: putil.ScanOverride}
				return pv
			}(),
			wantPV: func() *corev1.PersistentVolume {
				pv := newPV(util.GCSFuseCsiDriverName, "gcsfusecsi-training", map[string]string{
					GcsfuseStorageClassNameVolumeAttribute: "gcsfusecsi-training",
				}, nil)
				pv.Annotations = map[string]string{putil.AnnotationStatus: putil.ScanOverride}
				return pv
			}(),
		},
	}

	sortPatches := func(resp *admission.Response) {
		sort.Slice(resp.Patches, func(i, j int) bool {
			if resp.Patches[i].Path != resp.Patches[j].Path {
				return resp.Patches[i].Path < resp.Patches[j].Path
			}
			return resp.Patches[i].Operation < resp.Patches[j].Operation
		})
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			si := SidecarInjector{
				Decoder: admission.NewDecoder(runtime.NewScheme()),
				Config: &Config{
					EnableGcsfuseProfiles:   tc.enableProfiles,
					EnableGcsfuseProfilesV2: tc.enableProfilesV2,
					EnableSharedNodeMount:   tc.enableSharedMount,
				},
			}
			op := tc.operation
			if op == "" {
				op = admissionv1.Create
			}
			rawPV := serialize(t, tc.inputPV)
			got := si.Handle(context.Background(), admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Operation: op,
					Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "PersistentVolume"},
					Object:    runtime.RawExtension{Raw: rawPV},
				},
			})
			if !got.Allowed {
				t.Fatalf("Handle() denied request: %+v", got.Result)
			}

			var want admission.Response
			if tc.wantPV != nil {
				want = admission.PatchResponseFromRaw(rawPV, serialize(t, tc.wantPV))
			}
			sortPatches(&want)
			sortPatches(&got)
			if diff := cmp.Diff(want.Patches, got.Patches); diff != "" {
				t.Errorf("Handle() patches mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestProfilesV2PodMutation(t *testing.T) {
	t.Parallel()

	profileSCTrain := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "gcsfusecsi-training", Labels: map[string]string{putil.LabelProfile: util.TrueStr}},
		Provisioner: util.GCSFuseCsiDriverName,
	}
	profileSCServe := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "gcsfusecsi-serving", Labels: map[string]string{putil.LabelProfile: util.TrueStr}},
		Provisioner: util.GCSFuseCsiDriverName,
	}
	plainSC := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "standard"},
		Provisioner: util.GCSFuseCsiDriverName,
	}
	sharedPV := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pv"},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName: "gcsfusecsi-training",
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:           util.GCSFuseCsiDriverName,
					VolumeAttributes: map[string]string{SharedMountVolumeAttribute: util.TrueStr},
				},
			},
		},
	}
	sharedPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "shared-pvc",
			Namespace:   testNamespace,
			Annotations: map[string]string{MounterPodTemplateAnnotation: "mounter-template"},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: ptr.To("gcsfusecsi-training"),
			VolumeName:       "shared-pv",
		},
	}
	podTemplate := &corev1.PodTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "mounter-template", Namespace: testNamespace},
	}
	objects := []runtime.Object{
		&nativeSupportNodes()[0],
		profileSCTrain,
		profileSCServe,
		plainSC,
		sharedPV,
		sharedPVC,
		podTemplate,
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-train", Namespace: testNamespace},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("gcsfusecsi-training")},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-serve", Namespace: testNamespace},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("gcsfusecsi-serving")},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-plain", Namespace: testNamespace},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("standard")},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-no-sc", Namespace: testNamespace},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-missing-checkpointing", Namespace: testNamespace},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("gcsfusecsi-checkpointing")},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-missing-custom", Namespace: testNamespace},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("custom-missing")},
		},
	}

	testCases := []struct {
		name              string
		enableProfiles    bool
		enableProfilesV2  bool
		enableSharedMount bool
		pvcNames          []string
		includeInlineCSI  bool
		wantProfileLabel  bool
		wantGate          bool
		wantErrSubstr     string
	}{
		{
			name:             "V1 adds scheduling gate",
			enableProfiles:   true,
			pvcNames:         []string{"pvc-train", "pvc-serve"},
			wantProfileLabel: true,
			wantGate:         true,
		},
		{
			name:             "V2 adds profile label without scheduling gate when any profile PVC is present",
			enableProfiles:   true,
			enableProfilesV2: true,
			pvcNames:         []string{"pvc-plain", "pvc-no-sc", "pvc-missing", "pvc-train", "pvc-serve"},
			includeInlineCSI: true,
			wantProfileLabel: true,
		},
		{
			name:             "V2 skips profile mutations when no profile PVCs are present",
			enableProfiles:   true,
			enableProfilesV2: true,
			pvcNames:         []string{"pvc-plain"},
		},
		{
			name:             "V2 flag has no effect when profiles disabled",
			enableProfilesV2: true,
			pvcNames:         []string{"pvc-train"},
		},
		{
			name:              "V2 shared mount pod gets profile label without scheduling gate",
			enableProfiles:    true,
			enableProfilesV2:  true,
			enableSharedMount: true,
			pvcNames:          []string{"shared-pvc"},
			wantProfileLabel:  true,
		},
		{
			name:           "rejects missing built-in StorageClass",
			enableProfiles: true,
			pvcNames:       []string{"pvc-missing-checkpointing"},
			wantErrSubstr:  `built-in profile StorageClass "gcsfusecsi-checkpointing" not found`,
		},
		{
			name:           "rejects missing built-in StorageClass after a found profile PVC",
			enableProfiles: true,
			pvcNames:       []string{"pvc-train", "pvc-missing-checkpointing"},
			wantErrSubstr:  `built-in profile StorageClass "gcsfusecsi-checkpointing" not found`,
		},
		{
			name:              "rejects missing built-in StorageClass after a shared mount PVC",
			enableProfiles:    true,
			enableProfilesV2:  true,
			enableSharedMount: true,
			pvcNames:          []string{"shared-pvc", "pvc-missing-checkpointing"},
			wantErrSubstr:     `built-in profile StorageClass "gcsfusecsi-checkpointing" not found`,
		},
		{
			name:           "allows missing non-built-in StorageClass",
			enableProfiles: true,
			pvcNames:       []string{"pvc-missing-custom"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fakeClient := fake.NewSimpleClientset(objects...)
			informerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			si := SidecarInjector{
				Decoder:                admission.NewDecoder(runtime.NewScheme()),
				Config:                 FakeConfig(),
				MetadataPrefetchConfig: FakePrefetchConfig(),
				NodeLister:             informerFactory.Core().V1().Nodes().Lister(),
				PvLister:               informerFactory.Core().V1().PersistentVolumes().Lister(),
				PvcLister:              informerFactory.Core().V1().PersistentVolumeClaims().Lister(),
				ScLister:               informerFactory.Storage().V1().StorageClasses().Lister(),
				PodTemplateLister:      informerFactory.Core().V1().PodTemplates().Lister(),
			}
			si.Config.EnableGcsfuseProfiles = tc.enableProfiles
			si.Config.EnableGcsfuseProfilesV2 = tc.enableProfilesV2
			si.Config.EnableSharedNodeMount = tc.enableSharedMount

			stopCh := make(chan struct{})
			defer close(stopCh)
			informerFactory.Start(stopCh)
			informerFactory.WaitForCacheSync(stopCh)

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-pod",
					Namespace:   testNamespace,
					Annotations: map[string]string{GcsFuseVolumeEnableAnnotation: util.TrueStr},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
			}
			for i, pvcName := range tc.pvcNames {
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
					Name:         fmt.Sprintf("vol-%d", i),
					VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvcName}},
				})
			}
			if tc.includeInlineCSI {
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
					Name: "inline-csi",
					VolumeSource: corev1.VolumeSource{
						CSI: &corev1.CSIVolumeSource{
							Driver:           util.GCSFuseCsiDriverName,
							VolumeAttributes: map[string]string{"bucketName": "inline-bucket"},
						},
					},
				})
			}

			got := si.Handle(context.Background(), admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Operation: admissionv1.Create,
					Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
					Object:    runtime.RawExtension{Raw: serialize(t, pod)},
				},
			})
			if tc.wantErrSubstr != "" {
				if got.Allowed {
					t.Fatalf("Handle() allowed request, want denial containing %q", tc.wantErrSubstr)
				}
				if got.Result == nil {
					t.Fatal("Handle() denied request without a status")
				}
				if got.Result.Code != http.StatusServiceUnavailable {
					t.Errorf("Handle() status code = %d, want %d", got.Result.Code, http.StatusServiceUnavailable)
				}
				if !strings.Contains(got.Result.Message, tc.wantErrSubstr) {
					t.Errorf("Handle() Result = %+v, want substring %q", got.Result, tc.wantErrSubstr)
				}
				return
			}
			if !got.Allowed {
				t.Fatalf("Handle() denied request: %+v", got.Result)
			}

			var gotProfileLabel, gotGate bool
			for _, p := range got.Patches {
				switch p.Path {
				case "/metadata/labels":
					if m, ok := p.Value.(map[string]any); ok && m[GcsfuseProfilesManagedLabel] == util.TrueStr {
						gotProfileLabel = true
					}
				case "/spec/schedulingGates":
					gotGate = true
				}
				if strings.HasPrefix(p.Path, "/metadata/annotations/") {
					t.Errorf("Handle() unexpectedly patched pod annotation: %+v", p)
				}
			}
			if gotProfileLabel != tc.wantProfileLabel || gotGate != tc.wantGate {
				t.Errorf("Handle() profileLabel=%t, gate=%t; want %t, %t (patches: %+v)",
					gotProfileLabel, gotGate, tc.wantProfileLabel, tc.wantGate, got.Patches)
			}
		})
	}
}
