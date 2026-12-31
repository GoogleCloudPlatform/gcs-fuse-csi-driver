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
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"cloud.google.com/go/compute/metadata"
	putil "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/profiles/util"
	util "github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/kubernetes"
	listersv1 "k8s.io/client-go/listers/core/v1"
	listerstoragev1 "k8s.io/client-go/listers/storage/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	GcsFuseVolumeEnableAnnotation                    = "gke-gcsfuse/volumes"
	GcsFuseNativeSidecarEnableAnnotation             = "gke-gcsfuse/enable-native-sidecar"
	cpuLimitAnnotation                               = "gke-gcsfuse/cpu-limit"
	cpuRequestAnnotation                             = "gke-gcsfuse/cpu-request"
	memoryLimitAnnotation                            = "gke-gcsfuse/memory-limit"
	memoryRequestAnnotation                          = "gke-gcsfuse/memory-request"
	ephemeralStorageLimitAnnotation                  = "gke-gcsfuse/ephemeral-storage-limit"
	ephemeralStorageRequestAnnotation                = "gke-gcsfuse/ephemeral-storage-request"
	metadataPrefetchMemoryLimitAnnotation            = "gke-gcsfuse/metadata-prefetch-memory-limit"
	metadataPrefetchMemoryRequestAnnotation          = "gke-gcsfuse/metadata-prefetch-memory-request"
	GCPWorkloadIdentityCredentialConfigMapAnnotation = "gke-gcsfuse/workload-identity-credential-configmap"
	NumaPinningAnnotation                            = "gke-gcsfuse/enable-numa-pinning"
	// AdditionalVolumeMountsAnnotation is used to specify additional volumes to mount into the GCS Fuse sidecar.
	// The expected format is a comma-separated list of volumeName:mountPath (e.g., "vol1:/path1,vol2:/path2").
	AdditionalVolumeMountsAnnotation = "gke-gcsfuse/additional-volume-mounts"

	GoogleExternalAccountAllowExecutablesEnvVar = "GOOGLE_EXTERNAL_ACCOUNT_ALLOW_EXECUTABLES"
)

var (
	defaultMode            = int32(420)
	tokenExpirationSeconds = int64(3600)
)

type SidecarInjector struct {
	Client client.Client
	// default sidecar container config values, can be overwritten by the pod annotations
	Config                 *Config
	MetadataPrefetchConfig *Config
	Decoder                admission.Decoder
	NodeLister             listersv1.NodeLister
	PvcLister              listersv1.PersistentVolumeClaimLister
	PvLister               listersv1.PersistentVolumeLister
	ScLister               listerstoragev1.StorageClassLister
	PodTemplateLister      listersv1.PodTemplateLister
	ServerVersion          *version.Version
	K8SClient              kubernetes.Interface
}

// Handle injects a gcsfuse sidecar container and a emptyDir to incoming qualified pods.
func (si *SidecarInjector) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Kind.Kind == "Eviction" {
		if strings.HasPrefix(req.Name, util.MounterPodNamePrefix) {
			klog.Infof("Blocking eviction request for Mounter Pod: %q in namespace %q", req.Name, req.Namespace)
			return admission.Denied("Eviction of Mounter Pod is not allowed")
		}
		return admission.Allowed(fmt.Sprintf("Eviction allowed for non-Mounter Pod: %q", req.Name))
	}

	if req.Kind.Kind == "PersistentVolume" {
		pv := &corev1.PersistentVolume{}
		if err := si.Decoder.Decode(req, pv); err != nil {
			klog.Errorf("Could not decode PersistentVolume object: %v", err)
			return admission.Errored(http.StatusBadRequest, err)
		}
		if req.Operation != admissionv1.Create {
			return admission.Allowed(fmt.Sprintf("No mutation required for PersistentVolume operation %v.", req.Operation))
		}
		klog.Infof("Mutating webhook is handling PersistentVolume: %s", pv.Name)

		if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != util.GCSFuseCsiDriverName {
			// Not a gcsfuse CSI driver volume, skip validation/mutation
			return admission.Allowed(fmt.Sprintf("No mutation Required on PersistentVolume: %s", pv.Name))
		}

		// Profiles V2 ignores bucket scan and override annotations, so only validate them under V1.
		if si.Config.EnableGcsfuseProfiles && !si.Config.EnableGcsfuseProfilesV2 {
			if err := si.validatePersistentVolumeForGCSFuseProfiles(pv); err != nil {
				klog.Errorf("PersistentVolume validation failed: %v", err)
				return admission.Errored(http.StatusBadRequest, err)
			}
		}

		mutated := false

		// Patch the label to PV if it uses shared node mount.
		if pv.Spec.CSI.VolumeAttributes != nil && pv.Spec.CSI.VolumeAttributes[SharedMountVolumeAttribute] == util.TrueStr {
			if !si.Config.EnableSharedNodeMount {
				err := fmt.Errorf("shared node mount is not supported or enabled on this cluster")
				klog.Errorf("PersistentVolume %q admission failed: %v", pv.Name, err)
				return admission.Errored(http.StatusBadRequest, err)
			}
			if pv.Labels[SharedMountLabel] != util.TrueStr || pv.Spec.CSI.VolumeAttributes[util.VolumeContextKeyPVName] != pv.Name {
				if pv.Labels == nil {
					pv.Labels = make(map[string]string)
				}
				pv.Labels[SharedMountLabel] = util.TrueStr
				pv.Spec.CSI.VolumeAttributes[util.VolumeContextKeyPVName] = pv.Name
				mutated = true
			}
		}

		// Sync storageClassName into VolumeAttributes under Profiles V2 so CSI Node can bypass GetPV.
		// Skip ScLister filtering so an informer cache miss cannot permanently omit this immutable attribute; the node ignores non-profile StorageClasses.
		if si.Config.EnableGcsfuseProfiles && si.Config.EnableGcsfuseProfilesV2 {
			if pv.Spec.StorageClassName != "" {
				if pv.Spec.CSI.VolumeAttributes[GcsfuseStorageClassNameVolumeAttribute] != pv.Spec.StorageClassName {
					if pv.Spec.CSI.VolumeAttributes == nil {
						pv.Spec.CSI.VolumeAttributes = make(map[string]string)
					}
					pv.Spec.CSI.VolumeAttributes[GcsfuseStorageClassNameVolumeAttribute] = pv.Spec.StorageClassName
					mutated = true
				}
			} else if _, ok := pv.Spec.CSI.VolumeAttributes[GcsfuseStorageClassNameVolumeAttribute]; ok {
				// Remove any stale attribute so a PV without a StorageClass cannot trigger profile config on the node.
				delete(pv.Spec.CSI.VolumeAttributes, GcsfuseStorageClassNameVolumeAttribute)
				mutated = true
			}
		}

		if mutated {
			marshaledPV, err := json.Marshal(pv)
			if err != nil {
				return admission.Errored(http.StatusInternalServerError, fmt.Errorf("failed to marshal pv: %w", err))
			}
			return admission.PatchResponseFromRaw(req.Object.Raw, marshaledPV)
		}

		return admission.Allowed(fmt.Sprintf("No mutation Required on PersistentVolume: %s", pv.Name))
	}

	// Validate injection request
	pod := &corev1.Pod{}

	if err := si.Decoder.Decode(req, pod); err != nil {
		klog.Errorf("Could not decode request: name %q, namespace %q, error: %v", req.Name, req.Namespace, err)

		return admission.Errored(http.StatusBadRequest, err)
	}

	if req.Operation != admissionv1.Create {
		return admission.Allowed(fmt.Sprintf("No injection required for operation %v.", req.Operation))
	}

	// Classify Pod volumes to check if they are GCSFuse volumes and if they use shared node mount.
	var hasSharedNodeMount bool
	var hasStandardMount bool

	for _, volume := range pod.Spec.Volumes {
		isGcsfuse, _, volumeAttributes, pv, err := si.isGcsFuseCSIVolume(volume, pod.Namespace)
		if err != nil {
			if apierrors.IsNotFound(err) {
				klog.Warningf("PVC does not exist, skipping volume %q: %v", volume.Name, err)
				continue
			}
			klog.Errorf("Failed to check if volume %q is GCSFuse volume: %v", volume.Name, err)
			return admission.Errored(http.StatusInternalServerError, err)
		}
		if !isGcsfuse {
			continue
		}

		var isSharedNodeMount bool
		if pv != nil && volumeAttributes != nil && volumeAttributes[SharedMountVolumeAttribute] == util.TrueStr {
			if !si.Config.EnableSharedNodeMount {
				err := fmt.Errorf("volume %q uses shared node mount, which is not supported or enabled on this cluster", volume.Name)
				klog.Errorf("Pod admission failed: %v", err)
				return admission.Errored(http.StatusBadRequest, err)
			}
			isSharedNodeMount = true
		}

		if isSharedNodeMount {
			hasSharedNodeMount = true
			if volume.PersistentVolumeClaim != nil {
				pvc, err := si.GetPVC(pod.Namespace, volume.PersistentVolumeClaim.ClaimName)
				if err != nil {
					return admission.Errored(http.StatusBadRequest, fmt.Errorf("failed to get PVC %q: %w", volume.PersistentVolumeClaim.ClaimName, err))
				}

				podTemplate, err := si.getMounterPodTemplate(pod.Namespace, pvc)
				if err != nil {
					if apierrors.IsNotFound(err) {
						klog.Warningf("Skip volume %q verification because the referenced PodTemplate was not found: %v", volume.Name, err)
						continue
					}
					klog.Errorf("failed to get mounter PodTemplate for PVC %q: %v", pvc.Name, err)
					return admission.Errored(http.StatusInternalServerError, err)
				}
				if podTemplate == nil {
					return admission.Errored(http.StatusBadRequest, fmt.Errorf("volume %q uses shared node mount but its PVC %q is missing a referenced PodTemplate annotation %q", volume.Name, pvc.Name, MounterPodTemplateAnnotation))
				}

				// Validate that Pod fsGroup matches the requirements of the referenced PVC PodTemplate.
				var workloadFSGroup string
				if pod.Spec.SecurityContext != nil && pod.Spec.SecurityContext.FSGroup != nil {
					workloadFSGroup = strconv.FormatInt(*pod.Spec.SecurityContext.FSGroup, 10)
				}
				var templateFSGroup string
				if podTemplate.Template.Spec.SecurityContext != nil && podTemplate.Template.Spec.SecurityContext.FSGroup != nil {
					templateFSGroup = strconv.FormatInt(*podTemplate.Template.Spec.SecurityContext.FSGroup, 10)
				}
				targetDesc := fmt.Sprintf("volume's PodTemplate %q", podTemplate.Name)
				if err := ValidateFSGroup(workloadFSGroup, templateFSGroup, targetDesc); err != nil {
					klog.Errorf("fsGroup validation failed: %v", err)
					return admission.Errored(http.StatusBadRequest, err)
				}

				// Validate that Pod serviceAccountName matches the requirements of the referenced PVC PodTemplate.
				if err := ValidateServiceAccountName(pod.Spec.ServiceAccountName, podTemplate.Template.Spec.ServiceAccountName, targetDesc); err != nil {
					klog.Errorf("serviceAccountName validation failed: %v", err)
					return admission.Errored(http.StatusBadRequest, err)
				}
			}
		} else {
			hasStandardMount = true
		}
	}

	// Prevent mixing shared node mount and standard mount GCSFuse volumes in the same Pod.
	if hasSharedNodeMount && hasStandardMount {
		return admission.Errored(http.StatusBadRequest, fmt.Errorf("mixing shared node mount and non-shared node mount GCSFuse volumes in the same Pod is not allowed"))
	}

	// Handle Pod mutation and validations for shared node mount mode.
	if hasSharedNodeMount {
		// Inject gcsfuse profiles label (and scheduling gate for V1) if any volume uses a profile StorageClass.
		if si.Config.EnableGcsfuseProfiles {
			profilesEnabled, err := si.IsGCSFuseProfilesEnabled(pod)
			if err != nil {
				return admission.Errored(http.StatusServiceUnavailable, err)
			}
			if profilesEnabled {
				if err := ModifyPodSpecForGCSFuseProfiles(pod, false, true, si.Config.EnableGcsfuseProfilesV2); err != nil {
					return admission.Errored(http.StatusBadRequest, err)
				}
				marshaledPod, err := json.Marshal(pod)
				if err != nil {
					return admission.Errored(http.StatusBadRequest, fmt.Errorf("failed to marshal pod: %w", err))
				}
				return admission.PatchResponseFromRaw(req.Object.Raw, marshaledPod)
			}
		}

		return admission.Allowed("No sidecar injection required for shared node mount mode.")
	}

	enableGcsfuseVolumes, ok := pod.Annotations[GcsFuseVolumeEnableAnnotation]
	if !ok {
		return admission.Allowed(fmt.Sprintf("The annotation key %q is not found, no injection required.", GcsFuseVolumeEnableAnnotation))
	}

	shouldInjectSidecar, err := ParseBool(enableGcsfuseVolumes)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, fmt.Errorf("the acceptable values for %q are 'True', 'true', 'false' or 'False'", GcsFuseVolumeEnableAnnotation))
	}

	if shouldInjectSidecar {
		klog.Infof("found annotation '%v: true' for Pod: Name %q, GenerateName %q, Namespace %q, start to inject the sidecar container.", GcsFuseVolumeEnableAnnotation, pod.Name, pod.GenerateName, pod.Namespace)
	} else {
		return admission.Allowed(fmt.Sprintf("found annotation '%v: false' for Pod: Name %q, GenerateName %q, Namespace %q, no injection required.", GcsFuseVolumeEnableAnnotation, pod.Name, pod.GenerateName, pod.Namespace))
	}

	sidecarInjected, _ := ValidatePodHasSidecarContainerInjected(pod)
	if sidecarInjected {
		return admission.Allowed("The sidecar container was injected, no injection required.")
	}
	// Check support for native sidecar.
	injectAsNativeSidecar, err := si.injectAsNativeSidecar(pod)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, fmt.Errorf("failed to verify native sidecar support: %w", err))
	}

	var sidecarCredentialConfig *SidecarContainerCredentialConfiguration
	// Inject GCP workload identity credential config configmap and token.
	if configMapName, ok := pod.Annotations[GCPWorkloadIdentityCredentialConfigMapAnnotation]; ok && configMapName != "" && si.K8SClient != nil {
		filename, credentialConfig, err := appendWorkloadCredentialConfigurationVolumes(si.K8SClient, pod, configMapName)
		if err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}

		// Validate that OIDC authentication (file-based) is not used with hostNetwork pods.
		// Executable-sourced credentials are supported since they do not rely on projected SA token volumes.
		if pod.Spec.HostNetwork && credentialConfig.CredentialSource.Executable == nil {
			return admission.Errored(http.StatusBadRequest,
				fmt.Errorf("OIDC authentication (file-based, annotation %q) is not supported for pods with hostNetwork=true. "+
					"HostNetwork pods use a different authentication mechanism (Google Workload Identity). "+
					"Please either remove hostNetwork or use standard Workload Identity authentication. ",
					GCPWorkloadIdentityCredentialConfigMapAnnotation))
		}
		credentialVolumeMounts := []corev1.VolumeMount{
			{Name: SidecarContainerWICredentialConfigMapVolumeName, MountPath: SidecarContainerWICredentialConfigMapVolumeMountPath},
		}
		var envVars []corev1.EnvVar
		if credentialConfig.CredentialSource.Executable == nil {
			mountPath := filepath.Dir(credentialConfig.CredentialSource.File)
			credentialVolumeMounts = append(credentialVolumeMounts, corev1.VolumeMount{Name: SidecarContainerWITokenVolumeName, MountPath: mountPath})
		} else {
			envVars = append(envVars, corev1.EnvVar{Name: GoogleExternalAccountAllowExecutablesEnvVar, Value: "1"})
		}

		sidecarCredentialConfig = &SidecarContainerCredentialConfiguration{
			GacEnv:                 &corev1.EnvVar{Name: "GOOGLE_APPLICATION_CREDENTIALS", Value: fmt.Sprintf("%s/%s", SidecarContainerWICredentialConfigMapVolumeMountPath, filename)},
			CredentialVolumeMounts: credentialVolumeMounts,
			EnvVars:                envVars,
		}
		klog.Infof("Injected GCP workload identity credential configuration configMap %s in namespace %s", configMapName, pod.Namespace)
	}

	if additionalMounts, ok := pod.Annotations[AdditionalVolumeMountsAnnotation]; ok && additionalMounts != "" {
		if sidecarCredentialConfig == nil {
			sidecarCredentialConfig = &SidecarContainerCredentialConfiguration{}
		}
		mounts := strings.Split(additionalMounts, ",")
		for _, mount := range mounts {
			mount = strings.TrimSpace(mount)
			if mount == "" {
				continue
			}
			volName, mountPath, found := strings.Cut(mount, ":")
			if !found {
				return admission.Errored(http.StatusBadRequest, fmt.Errorf("invalid format for %s: %q, expected \"volume-name:mount-path\"", AdditionalVolumeMountsAnnotation, mount))
			}
			volName = strings.TrimSpace(volName)
			mountPath = strings.TrimSpace(mountPath)

			if volName == "" || mountPath == "" {
				return admission.Errored(http.StatusBadRequest, fmt.Errorf("invalid empty volume name or mount path in %s: %q", AdditionalVolumeMountsAnnotation, mount))
			}

			if !strings.HasPrefix(mountPath, "/") {
				return admission.Errored(http.StatusBadRequest, fmt.Errorf("mount path %q specified in %s is not an absolute path", mountPath, AdditionalVolumeMountsAnnotation))
			}

			if !VolumeExists(pod.Spec.Volumes, volName) {
				return admission.Errored(http.StatusBadRequest, fmt.Errorf("volume %q specified in %s not found in pod spec", volName, AdditionalVolumeMountsAnnotation))
			}

			sidecarCredentialConfig.CredentialVolumeMounts = append(sidecarCredentialConfig.CredentialVolumeMounts, corev1.VolumeMount{
				Name:      volName,
				MountPath: mountPath,
				ReadOnly:  true,
			})
		}
	}

	// Inject Fuse Side Car container.
	injected, _ := validatePodHasSidecarContainerInjected(GcsFuseSidecarName, pod, []corev1.Volume{tmpVolume}, []corev1.VolumeMount{TmpVolumeMount})
	if !injected {
		err = si.injectSidecarContainer(GcsFuseSidecarName, pod, injectAsNativeSidecar, sidecarCredentialConfig)
	}
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	// Inject service account volume
	if pod.Spec.HostNetwork && si.Config.ShouldInjectSAVolume {
		projectID, err := metadata.ProjectIDWithContext(ctx)
		if err != nil {
			return admission.Errored(http.StatusInternalServerError, fmt.Errorf("failed to get project id: %w", err))
		}
		audience := audienceForInjectedSATokenVolume(projectID, pod)
		pod.Spec.Volumes = append(pod.Spec.Volumes, GetSATokenVolume(audience))
	}

	cacheCreatedByUser := VolumeExists(pod.Spec.Volumes, SidecarContainerCacheVolumeName)
	pod.Spec.Volumes = append(GetSidecarContainerVolumeSpec(pod.Spec.Volumes...), pod.Spec.Volumes...)

	// Inject metadata prefetch sidecar.
	injected, _ = validatePodHasSidecarContainerInjected(MetadataPrefetchSidecarName, pod, []corev1.Volume{}, []corev1.VolumeMount{})
	if !injected {
		err = si.injectSidecarContainer(MetadataPrefetchSidecarName, pod, injectAsNativeSidecar, nil /*credentialConfig*/)
	}
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	if si.Config.EnableGcsfuseProfiles {
		klog.Infof("GCSFuse profiles feature flag is enabled")
		// Handle gcsfuse profiles spec modifications if using gcsfuse profile enabled buckets
		profilesEnabled, err := si.IsGCSFuseProfilesEnabled(pod)
		if err != nil {
			return admission.Errored(http.StatusServiceUnavailable, err)
		}
		if profilesEnabled {
			klog.Infof("Pod %s/%s (generateName %q) has a volume using gcsfuse profiles", pod.Namespace, pod.Name, pod.GenerateName)
			if err := ModifyPodSpecForGCSFuseProfiles(pod, cacheCreatedByUser, false, si.Config.EnableGcsfuseProfilesV2); err != nil {
				return admission.Errored(http.StatusBadRequest, err)
			}
		}
	}

	marshaledPod, err := json.Marshal(pod)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, fmt.Errorf("failed to marshal pod: %w", err))
	}

	return admission.PatchResponseFromRaw(req.Object.Raw, marshaledPod)
}

// validatePersistentVolumeForGCSFuseProfiles ensures it meets the requirements for gcsfuse CSI driver usage
// currently validations are only required by storage profiles, so this is a no-op if profiles are not enabled
func (si *SidecarInjector) validatePersistentVolumeForGCSFuseProfiles(pv *corev1.PersistentVolume) error {
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != util.GCSFuseCsiDriverName {
		// Not a gcsfuse CSI driver volume, skip validation
		return nil
	}
	if err := putil.ValidateStorageProfilesOverrideStatus(pv); err != nil {
		return err
	}
	return nil
}

// audienceForInjectedSATokenVolume determines the audience to use for the injected service account token volume.
// It searches through the pod's volumes to see if any of them have an identityProvider set in their VolumeAttributes.
// If one is found and it is a GKE cluster identityProvider, or if no identityProvider is set, it uses the default
// GKE identity provider format of projectID + ".svc.id.goog".
func audienceForInjectedSATokenVolume(projectID string, pod *corev1.Pod) string {
	var foundIdentityProvider string
	// Loop through the pod's volumes to find a better audience.
	for _, v := range pod.Spec.Volumes {
		if v.CSI != nil && v.CSI.Driver == util.GCSFuseCsiDriverName && v.CSI.VolumeAttributes != nil {
			if identityProvider, ok := v.CSI.VolumeAttributes["identityProvider"]; ok && identityProvider != "" {
				// If found, the identityProvider becomes the new audience.
				foundIdentityProvider = identityProvider
				klog.Infof("Found identityProvider=%s set in VolumeAttributes", foundIdentityProvider)
				break
			}
		}
	}

	if util.IsGKEIdentityProvider(foundIdentityProvider) || foundIdentityProvider == "" {
		return projectID + ".svc.id.goog"
	}
	return foundIdentityProvider
}

// ModifyPodSpecForGCSFuseProfiles adds gcsfuse profile metadata, optional scheduling gate, and placeholder file cache volumes to the pod spec.
func ModifyPodSpecForGCSFuseProfiles(pod *corev1.Pod, cacheCreatedByUser, isSharedMount, enableProfilesV2 bool) error {
	// Always apply the gcsfuse profile label when gcsfuse profiles are enabled for pod informer's Kubernetes API efficient filtering
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}

	// This label is used by the scanner to efficiently filter relevant Pods from the Kubernetes API server.
	pod.Labels[GcsfuseProfilesManagedLabel] = util.TrueStr

	// This label is used by the CSI node to determine whether to respect the user-created cache volume or recommend a caching medium.
	if cacheCreatedByUser {
		pod.Labels[GcsfuseCacheCreatedByUserLabel] = util.TrueStr
	}

	if !enableProfilesV2 {
		// Always apply the scheduling gate for profiles V1 so the controller can finish bucket scanning first.
		profilesGate := corev1.PodSchedulingGate{Name: BucketScanPendingSchedulingGate}

		// Check if the gate is already present.
		gateExists := slices.ContainsFunc(pod.Spec.SchedulingGates, func(gate corev1.PodSchedulingGate) bool {
			return gate.Name == profilesGate.Name
		})

		// Only append the gate if it does not already exist
		if !gateExists {
			pod.Spec.SchedulingGates = append(pod.Spec.SchedulingGates, profilesGate)
		} else {
			klog.Warningf("Pod %s/%s already has the %s scheduling gate, skipping injection of gcsfuse profiles scheduling gate.", pod.Namespace, pod.Name, BucketScanPendingSchedulingGate)
		}
	}

	if isSharedMount {
		return nil
	}

	// Inject placeholder file cache volumes
	if !VolumeExists(pod.Spec.Volumes, SidecarContainerFileCacheEphemeralDiskVolumeName) {
		pod.Spec.Volumes = append(pod.Spec.Volumes, EphemeralFileCacheVolume)
	} else {
		klog.Warningf("Pod %s/%s already has a volume named %s, skipping injection of ephemeral file cache volume for gcsfuse sidecar.", pod.Namespace, pod.Name, SidecarContainerFileCacheEphemeralDiskVolumeName)
	}
	if !VolumeExists(pod.Spec.Volumes, SidecarContainerFileCacheRamDiskVolumeName) {
		pod.Spec.Volumes = append(pod.Spec.Volumes, RamFileCacheVolume)
	} else {
		klog.Warningf("Pod %s/%s already has a volume named %s, skipping injection of ram file cache volume for gcsfuse sidecar.", pod.Namespace, pod.Name, SidecarContainerFileCacheRamDiskVolumeName)
	}

	// Apply file cache volume mounts to side car container
	mountsToAdd := []corev1.VolumeMount{EphemeralFileCacheVolumeMount, RamFileCacheVolumeMount}

	addMounts := func(c *corev1.Container) {
		for _, mount := range mountsToAdd {
			if !VolumeMountExists(c.VolumeMounts, mount.Name) {
				c.VolumeMounts = append(c.VolumeMounts, mount)
			} else {
				klog.Warningf("Pod %s/%s gcsfuse sidecar container already has a volume mount named %s, skipping injection of file cache mount in gcsfuse sidecar.", pod.Namespace, pod.Name, mount.Name)
			}
		}
	}

	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].Name == GcsFuseSidecarName {
			// Found the sidecar as an init container, now add mounts safely
			addMounts(&pod.Spec.InitContainers[i])
			return nil
		}
	}
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == GcsFuseSidecarName {
			// Found the sidecar as a container, now add mounts safely
			addMounts(&pod.Spec.Containers[i])
			return nil
		}
	}
	klog.Errorf("Could not find gcsfuse sidecar container in pod %s/%s to add gcsfuse profile file cache mounts.", pod.Namespace, pod.Name)
	return fmt.Errorf("could not find gcsfuse sidecar container in pod %s/%s to add gcsfuse profile file cache mounts", pod.Namespace, pod.Name)
}

// profileStorageClass returns the StorageClass from a volume if the volume is a PVC and if a storage class
// is found that is using the GCSFuse profiles feature, otherwise, an error is returned.
func (si *SidecarInjector) profileStorageClass(namespace string, volume corev1.Volume) (*storagev1.StorageClass, error) {
	pvc := volume.PersistentVolumeClaim
	if pvc == nil {
		return nil, nil
	}
	pvcObj, err := si.GetPVC(namespace, pvc.ClaimName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			klog.Warningf("failed to determine if the volume is using the profiles feature: pvc %q was not found", pvc.ClaimName)
			return nil, nil
		}
		klog.Errorf("failed to get pvc %q: %v", pvc.ClaimName, err)
		return nil, nil
	}
	if pvcObj == nil {
		klog.Warningf("failed to determine if the volume is using the profiles feature: pvc %q is nil", pvc.ClaimName)
		return nil, nil
	}
	scNamePtr := pvcObj.Spec.StorageClassName
	if scNamePtr == nil {
		klog.Infof("storage class name is nil for pvc %q, assuming the profiles feature is not used", pvcObj.Name)
		return nil, nil
	}
	scName := *scNamePtr
	if scName == "" {
		klog.Infof("storage class name is empty for pvc %q, assuming the profiles feature is not used", pvcObj.Name)
		return nil, nil
	}
	sc, err := si.ScLister.Get(scName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			if putil.IsBuiltInProfile(scName) {
				// Built-in profile StorageClasses can briefly disappear while being recreated
				// during upgrades; reject Pod creation so it does not miss profile config.
				return nil, fmt.Errorf("built-in profile StorageClass %q not found: %w", scName, err)
			}
			klog.Warningf("failed to determine if the storage class is using the profiles feature: sc %q was not found", scName)
			return nil, nil
		}
		klog.Errorf("failed to get storage class %q: %v", scName, err)
		return nil, nil
	}
	if !putil.IsProfile(sc) {
		klog.Warningf("sc profile label not found, assuming the volume is not using the profiles feature")
		return nil, nil
	}
	return sc, nil
}

// IsGCSFuseProfilesEnabled checks if any volume is using the gcsfuse profiles feature.
func (si *SidecarInjector) IsGCSFuseProfilesEnabled(pod *corev1.Pod) (bool, error) {
	var enabled bool
	for _, volume := range pod.Spec.Volumes {
		sc, err := si.profileStorageClass(pod.Namespace, volume)
		if err != nil {
			return false, err
		}
		if sc != nil {
			// Keep scanning so a missing built-in SC on a later volume still rejects the Pod; metadata prefetch checks each volume's SC and ignores lookup errors.
			enabled = true
		}
	}
	return enabled, nil
}

// VolumeExists checks if a volume with a specific name already exists in the pod's volumes
func VolumeExists(volumes []corev1.Volume, name string) bool {
	return slices.ContainsFunc(volumes, func(v corev1.Volume) bool {
		return v.Name == name
	})
}

// VolumeMountExists checks if a volume mount with a specific name already exists in a slice of volume mounts
func VolumeMountExists(volumeMounts []corev1.VolumeMount, name string) bool {
	return slices.ContainsFunc(volumeMounts, func(vm corev1.VolumeMount) bool {
		return vm.Name == name
	})
}

func appendWorkloadCredentialConfigurationVolumes(client kubernetes.Interface, pod *corev1.Pod, configMapName string) (string, *CredentialConfig, error) {
	// First we want to add the volume for the projected token.
	// For that we need to read the configMap and get some details from it.
	filename, credConfig, err := parseCredentialConfigurationConfigMap(client, pod, configMapName)
	if err != nil {
		klog.Errorf("failed to parse the workload identity credential configuration configMap %s in namespace %s: %v", configMapName, pod.Namespace, err)
		return "", nil, err
	}
	klog.Infof("Parsed the workload identity credential configuration configMap %s in namespace %s %+v", configMapName, pod.Namespace, credConfig)

	if credConfig.CredentialSource.Executable == nil && !VolumeExists(pod.Spec.Volumes, SidecarContainerWITokenVolumeName) {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: SidecarContainerWITokenVolumeName,
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{
					Sources: []corev1.VolumeProjection{
						{
							ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
								Audience:          fmt.Sprintf("https:%s", credConfig.Audience), // Add the "https:" prefix to the audience.
								ExpirationSeconds: &tokenExpirationSeconds,
								Path:              filepath.Base(credConfig.CredentialSource.File),
							},
						},
					},
					DefaultMode: &defaultMode,
				},
			},
		})
	}

	// Secondly try to add workload identity credential configuration configMap as volume.
	if !checkConfigMapVolumeExists(pod) {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: SidecarContainerWICredentialConfigMapVolumeName,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: configMapName,
					},
					DefaultMode: &defaultMode,
				},
			},
		})
	}
	return filename, credConfig, nil
}

// checkConfigMapVolumeExists checks if the configMap volume already exists in the pod volumes.
// pod: the pod to log information for.
func checkConfigMapVolumeExists(pod *corev1.Pod) bool {
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == SidecarContainerWICredentialConfigMapVolumeName {
			klog.Warningf("%s was already found in the volume list of the pod name %s namespace %s", volume.Name, pod.Name, pod.Namespace)
			return true
		}
	}
	return false
}

type CredentialConfig struct {
	Audience         string `json:"audience"`
	CredentialSource struct {
		File       string `json:"file,omitempty"`
		Executable *struct {
			Command string `json:"command"`
		} `json:"executable,omitempty"`
	} `json:"credential_source"`
}

// parseCredentialConfigurationConfigMap parses the credential configuration configMap and returns the filename and the parsed content.
func parseCredentialConfigurationConfigMap(client kubernetes.Interface, pod *corev1.Pod, configMapName string) (string, *CredentialConfig, error) {
	// Get the ConfigMap
	ctx := context.Background()
	configMap, err := client.CoreV1().ConfigMaps(pod.Namespace).Get(ctx, configMapName, metav1.GetOptions{})
	if err != nil {
		return "", nil, fmt.Errorf("failed to get configMap %s in namespace %s: %v", configMapName, pod.Namespace, err)
	}

	if len(configMap.Data) != 1 {
		return "", nil, fmt.Errorf("ConfigMap %s in namespace %s must contain exactly one data entry, but found %d", configMapName, pod.Namespace, len(configMap.Data))
	}

	// Find the file name for the credential configuration. Typically it is credential-configuration.json
	var filename string
	for key := range configMap.Data {
		filename = key
	}

	if len(filename) == 0 {
		return "", nil, fmt.Errorf("ill-formatted workload identity credential configuration configMap %s in namespace %s", configMapName, pod.Namespace)
	}

	// Parse the JSON content
	var credConfig CredentialConfig
	err = json.Unmarshal([]byte(configMap.Data[filename]), &credConfig)
	if err != nil {
		return filename, nil, fmt.Errorf("error parsing the workload identity credential configuration configMap %s in namespace %s: %v", configMapName, pod.Namespace, err)
	}

	return filename, &credConfig, nil
}

// getMounterPodTemplate retrieves the referenced mounter PodTemplate for a PVC if the annotation is present.
func (si *SidecarInjector) getMounterPodTemplate(namespace string, pvc *corev1.PersistentVolumeClaim) (*corev1.PodTemplate, error) {
	if pvc.Annotations == nil {
		return nil, nil
	}
	templateName, ok := pvc.Annotations[MounterPodTemplateAnnotation]
	if !ok || templateName == "" {
		return nil, nil
	}

	podTemplate, err := si.GetPodTemplate(namespace, templateName)
	if err != nil {
		return nil, err
	}
	return podTemplate, nil
}

// ValidateFSGroup checks if the workload fsGroup matches the target fsGroup.
func ValidateFSGroup(workloadFSGroup, targetFSGroup, targetDesc string) error {
	if targetFSGroup != "" {
		if workloadFSGroup == "" {
			return fmt.Errorf("Pod fsGroup is not set, but %s requires fsGroup %s", targetDesc, targetFSGroup)
		}
		if workloadFSGroup != targetFSGroup {
			return fmt.Errorf("Pod fsGroup %s does not match the one specified in %s (%s)", workloadFSGroup, targetDesc, targetFSGroup)
		}
		return nil
	}

	if workloadFSGroup != "" {
		return fmt.Errorf("Pod has fsGroup set, but %s does not specify one (not allowed for shared node mount)", targetDesc)
	}

	return nil
}

// ValidateServiceAccountName checks if the workload serviceAccountName matches the target's serviceAccountName.
func ValidateServiceAccountName(workloadSA, targetSA, targetDesc string) error {
	if targetSA == "" {
		targetSA = "default"
	}
	if workloadSA == "" {
		workloadSA = "default"
	}

	if targetSA != workloadSA {
		return fmt.Errorf("Pod serviceAccountName %q does not match the one specified in %s (%q)", workloadSA, targetDesc, targetSA)
	}

	return nil
}
