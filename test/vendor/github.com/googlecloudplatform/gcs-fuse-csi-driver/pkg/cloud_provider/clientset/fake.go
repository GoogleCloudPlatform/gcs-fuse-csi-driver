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

package clientset

import (
	"context"
	"strconv"
	"sync"

	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/util"
	"github.com/googlecloudplatform/gcs-fuse-csi-driver/pkg/webhook"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
)

type FakeNodeConfig struct {
	IsWorkloadIdentityEnabled bool
	MachineType               string
	KubeletVersion            string
	PodCIDRs                  []string
	Status                    corev1.NodeStatus
	Annotations               map[string]string
}

type FakePodConfig struct {
	Name               string
	Namespace          string
	Annotations        map[string]string
	HostNetworkEnabled bool
	SidecarLimits      corev1.ResourceList
	DeletionTimestamp  *metav1.Time
	UID                types.UID
	PodStatus          *corev1.PodStatus
	NodeName           string
	IsMounterPod       bool
	SecurityContext    *corev1.PodSecurityContext
	ServiceAccountName string
}

type FakePVConfig struct {
	Annotations  map[string]string
	SCName       string
	DriverName   string
	Name         string
	VolumeHandle string
	ClaimRef     *corev1.ObjectReference
}

type FakePVCConfig struct {
	Name        string
	VolumeName  string
	Namespace   string
	Annotations map[string]string
}

type FakeSCConfig struct {
	Name         string
	Labels       map[string]string
	Parameters   map[string]string
	MountOptions []string
}

type FakePodTemplateConfig struct {
	Name      string
	Namespace string
	Template  corev1.PodTemplateSpec
}

type FakeConfigMapConfig struct {
	Name      string
	Namespace string
	Data      map[string]string
}

type FakeClientset struct {
	mu                sync.RWMutex
	Client            kubernetes.Interface
	fakePod           *corev1.Pod
	fakeNode          *corev1.Node
	fakePVs           map[string]*corev1.PersistentVolume
	fakePVCs          map[string]*corev1.PersistentVolumeClaim
	fakeSCs           map[string]*storagev1.StorageClass
	fakePodTemplates  map[string]*corev1.PodTemplate
	fakeConfigMaps    map[string]*corev1.ConfigMap
	fakePods          []*corev1.Pod
	ListPodErr        error
	GetPodErr         error
	GetPodTemplateErr error
	GetPVErr          error
	GetSCErr          error
}

func NewFakeClientset() *FakeClientset {
	fakeK8sClient := fake.NewSimpleClientset()
	fakeClientSet := &FakeClientset{
		Client:           fakeK8sClient,
		fakePVs:          make(map[string]*corev1.PersistentVolume),
		fakePVCs:         make(map[string]*corev1.PersistentVolumeClaim),
		fakeSCs:          make(map[string]*storagev1.StorageClass),
		fakePodTemplates: make(map[string]*corev1.PodTemplate),
		fakeConfigMaps:   make(map[string]*corev1.ConfigMap),
		fakePods:         []*corev1.Pod{},
	}
	// Default setting for most unit tests is pod doesn't use host network & workload identity is enabled on the node
	fakeClientSet.CreatePod(FakePodConfig{HostNetworkEnabled: false})
	fakeClientSet.CreateNode(FakeNodeConfig{IsWorkloadIdentityEnabled: true})
	fakeClientSet.CreatePV(FakePVConfig{})
	fakeClientSet.CreatePVC(FakePVCConfig{})
	fakeClientSet.CreateSC(FakeSCConfig{})
	fakeClientSet.CreatePodTemplate(FakePodTemplateConfig{})
	fakeClientSet.CreateConfigMap(FakeConfigMapConfig{})

	return fakeClientSet
}

func (c *FakeClientset) K8sClient() kubernetes.Interface {
	return c.Client
}

func (c *FakeClientset) ConfigurePodLister(_ context.Context, _ string, _ *cache.ResourceEventHandlerFuncs) {
}

func (c *FakeClientset) ConfigureNodeLister(_ context.Context, _ string) {}

func (c *FakeClientset) ConfigurePVLister(_ context.Context, _ *cache.ResourceEventHandlerFuncs) {}

func (c *FakeClientset) ConfigurePVCLister(_ context.Context) {}

func (c *FakeClientset) ConfigureSCLister(_ context.Context) {}

func (c *FakeClientset) ConfigurePodTemplateLister(_ context.Context) {}

func (c *FakeClientset) CreatePod(podConfig FakePodConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()

	config := webhook.FakeConfig()

	if podConfig.SidecarLimits != nil {
		config.MemoryLimit = podConfig.SidecarLimits[corev1.ResourceMemory]
		config.EphemeralStorageLimit = podConfig.SidecarLimits[corev1.ResourceEphemeralStorage]
	}

	c.fakePod = &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        podConfig.Name,
			Namespace:   podConfig.Namespace,
			Annotations: podConfig.Annotations,
			UID:         podConfig.UID,
		},
		Spec: corev1.PodSpec{
			Containers: func() []corev1.Container {
				profileMounts := []corev1.VolumeMount{
					webhook.EphemeralFileCacheVolumeMount,
					webhook.RamFileCacheVolumeMount,
				}
				if podConfig.IsMounterPod {
					return []corev1.Container{
						{
							Name:  util.MounterPodNamePrefix,
							Image: webhook.FakeConfig().ContainerImage,
							Resources: corev1.ResourceRequirements{
								Limits: podConfig.SidecarLimits,
							},
							VolumeMounts: profileMounts,
						},
					}
				}
				sidecar := webhook.GetSidecarContainerSpec(config, nil /*credentialConfig*/)
				sidecar.VolumeMounts = append(sidecar.VolumeMounts, profileMounts...)
				return []corev1.Container{sidecar}
			}(),
			Volumes: webhook.GetSidecarContainerVolumeSpec(),
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: func() string {
						if podConfig.IsMounterPod {
							return util.MounterPodNamePrefix
						}
						return webhook.GcsFuseSidecarName
					}(),
					State: corev1.ContainerState{
						Running: &corev1.ContainerStateRunning{},
					},
				},
			},
		},
	}

	if podConfig.HostNetworkEnabled {
		c.fakePod.Spec.HostNetwork = true
	}

	if podConfig.DeletionTimestamp != nil {
		c.fakePod.DeletionTimestamp = podConfig.DeletionTimestamp
	}

	if podConfig.PodStatus != nil {
		containerStatuses := c.fakePod.Status.ContainerStatuses
		c.fakePod.Status = *podConfig.PodStatus
		if len(c.fakePod.Status.ContainerStatuses) == 0 {
			c.fakePod.Status.ContainerStatuses = containerStatuses
		}
	}

	if podConfig.NodeName != "" {
		c.fakePod.Spec.NodeName = podConfig.NodeName
	}

	if podConfig.SecurityContext != nil {
		c.fakePod.Spec.SecurityContext = podConfig.SecurityContext
	}

	if podConfig.ServiceAccountName != "" {
		c.fakePod.Spec.ServiceAccountName = podConfig.ServiceAccountName
	}

	c.fakePods = append(c.fakePods, c.fakePod)
}

func (c *FakeClientset) CreateNode(nodeConfig FakeNodeConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.fakeNode = &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "",
			Labels:      map[string]string{},
			Annotations: nodeConfig.Annotations,
		},
	}

	c.fakeNode.Labels[GkeMetaDataServerKey] = strconv.FormatBool(nodeConfig.IsWorkloadIdentityEnabled)
	c.fakeNode.Labels[MachineTypeKey] = nodeConfig.MachineType
	if c.fakeNode.Labels[MachineTypeKey] == "" {
		c.fakeNode.Labels[MachineTypeKey] = "e2-medium"
	}
	c.fakeNode.Spec.PodCIDRs = nodeConfig.PodCIDRs
	c.fakeNode.Status = nodeConfig.Status
	if nodeConfig.KubeletVersion != "" {
		c.fakeNode.Status.NodeInfo.KubeletVersion = nodeConfig.KubeletVersion
	}
}

func (c *FakeClientset) CreatePV(pvConfig FakePVConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()

	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:        pvConfig.Name,
			Labels:      map[string]string{},
			Annotations: pvConfig.Annotations,
		},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName: pvConfig.SCName,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:       pvConfig.DriverName,
					VolumeHandle: pvConfig.VolumeHandle,
				},
			},
			ClaimRef: pvConfig.ClaimRef,
		},
	}

	c.fakePVs[pv.Name] = pv
}

func (c *FakeClientset) CreatePVC(pvcConfig FakePVCConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        pvcConfig.Name,
			Labels:      map[string]string{},
			Annotations: pvcConfig.Annotations,
		},
	}

	pvc.Spec = corev1.PersistentVolumeClaimSpec{
		VolumeName: pvcConfig.VolumeName,
	}
	c.fakePVCs[pvc.Name] = pvc
}

func (c *FakeClientset) CreateSC(scConfig FakeSCConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()

	sc := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:   scConfig.Name,
			Labels: map[string]string{},
		},
	}

	sc.MountOptions = scConfig.MountOptions
	sc.Parameters = scConfig.Parameters
	sc.Labels = scConfig.Labels
	c.fakeSCs[sc.Name] = sc
}

func (c *FakeClientset) CreatePodTemplate(podTemplateConfig FakePodTemplateConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()

	podTemplate := &corev1.PodTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podTemplateConfig.Name,
			Namespace: podTemplateConfig.Namespace,
		},
		Template: podTemplateConfig.Template,
	}

	c.fakePodTemplates[podTemplate.Name] = podTemplate
}

func (c *FakeClientset) AddPodVolumes(volumes []corev1.Volume) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.fakePod != nil {
		c.fakePod.Spec.Volumes = append(c.fakePod.Spec.Volumes, volumes...)
	}
}

func (c *FakeClientset) GetPod(namespace, name string) (*corev1.Pod, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.GetPodErr != nil {
		return nil, c.GetPodErr
	}
	c.fakePod.ObjectMeta.Name = name
	c.fakePod.ObjectMeta.Namespace = namespace

	return c.fakePod, nil
}

func (c *FakeClientset) GetPodWithFallback(namespace, name string) (*corev1.Pod, error) {
	return c.GetPod(namespace, name)
}

func (c *FakeClientset) GetMounterPod(namespace, name string) (*corev1.Pod, error) {
	return c.GetPod(namespace, name)
}

func (c *FakeClientset) GetNode(name string) (*corev1.Node, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.fakeNode.ObjectMeta.Name = name

	return c.fakeNode, nil
}

func (c *FakeClientset) GetPV(name string) (*corev1.PersistentVolume, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.GetPVErr != nil {
		return nil, c.GetPVErr
	}
	if pv, ok := c.fakePVs[name]; ok {
		return pv, nil
	}

	return c.fakePVs[""], nil
}

func (c *FakeClientset) GetMounterPodsByName(podName string) ([]*corev1.Pod, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.ListPodErr != nil {
		return nil, c.ListPodErr
	}
	var pods []*corev1.Pod
	for _, pod := range c.fakePods {
		if pod != nil && pod.Name == podName {
			pods = append(pods, pod)
		}
	}
	return pods, nil
}

func (c *FakeClientset) GetPVC(namespace, name string) (*corev1.PersistentVolumeClaim, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if pvc, ok := c.fakePVCs[name]; ok {
		return pvc, nil
	}

	return c.fakePVCs[""], nil
}

func (c *FakeClientset) GetSC(name string) (*storagev1.StorageClass, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.GetSCErr != nil {
		return nil, c.GetSCErr
	}
	if sc, ok := c.fakeSCs[name]; ok {
		return sc, nil
	}

	return c.fakeSCs[""], nil
}

func (c *FakeClientset) GetPodTemplate(namespace, name string) (*corev1.PodTemplate, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.GetPodTemplateErr != nil {
		return nil, c.GetPodTemplateErr
	}
	if podTemplate, ok := c.fakePodTemplates[name]; ok {
		return podTemplate, nil
	}

	return c.fakePodTemplates[""], nil
}

func (c *FakeClientset) ConfigureConfigMapLister(_ context.Context, _ string) {}

func (c *FakeClientset) GetConfigMap(namespace, name string) (*corev1.ConfigMap, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if cm, ok := c.fakeConfigMaps[name]; ok {
		return cm, nil
	}
	return c.fakeConfigMaps[""], nil
}

func (c *FakeClientset) CreateConfigMap(cmConfig FakeConfigMapConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmConfig.Name,
			Namespace: cmConfig.Namespace,
		},
		Data: cmConfig.Data,
	}

	c.fakeConfigMaps[cmConfig.Name] = cm
}

func (c *FakeClientset) CreateServiceAccountToken(_ context.Context, _, _ string, _ *authenticationv1.TokenRequest) (*authenticationv1.TokenRequest, error) {
	return &authenticationv1.TokenRequest{}, nil
}

func (c *FakeClientset) GetGCPServiceAccountName(_ context.Context, _, _ string) (string, error) {
	return "", nil
}
