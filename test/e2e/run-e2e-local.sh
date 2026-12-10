#!/bin/bash

# Copyright 2019 The Kubernetes Authors.
# Copyright 2022 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -o xtrace
set -o nounset
set -o errexit

export JOB_NAME="${JOB_NAME:-local-e2e-test}"

readonly PKGDIR=$(realpath "$( dirname -- "$0"; )/../..")
readonly gke_cluster_region=${GKE_CLUSTER_REGION:-us-central1}
gke_cluster_version_detected=$(kubectl version 2>/dev/null | grep 'Server Version:' | grep -Eo '[0-9]+\.[0-9]+\.[0-9]+(-gke\.[0-9]+)?$' || echo "")
readonly gke_cluster_version=${E2E_TEST_GKE_CLUSTER_VERSION:-${gke_cluster_version_detected}}
readonly gke_release_channel=${GKE_RELEASE_CHANNEL:-rapid}
readonly node_image_type=${IMAGE_TYPE:-cos_containerd}
readonly use_gke_autopilot=${E2E_TEST_USE_GKE_AUTOPILOT:-false}
readonly cloudsdk_api_endpoint_overrides_container=${CLOUDSDK_API_ENDPOINT_OVERRIDES_CONTAINER:-https://container.googleapis.com/}

use_gke_managed_driver="${E2E_TEST_USE_GKE_MANAGED_DRIVER:-true}"
readonly skip_csi_driver_install="${E2E_TEST_SKIP_CSI_DRIVER_INSTALL:-false}"
readonly build_gcs_fuse_csi_driver="${E2E_TEST_BUILD_DRIVER:-false}"
readonly build_gcsfuse_from_source="${BUILD_GCSFUSE_FROM_SOURCE:-false}"
readonly manage_cluster_lifecycle="${E2E_TEST_MANAGE_CLUSTER_LIFECYCLE:-false}"
readonly use_boskos="${E2E_TEST_USE_BOSKOS:-false}"
readonly project_id="${E2E_TEST_PROJECT_ID:-}"
readonly gke_gcloud_args="${E2E_TEST_GKE_GCLOUD_ARGS:-${GKE_GCLOUD_ARGS:-}}" # This is needed to pass SA credentials or extra flags with gcloud command (e.g. during boskos debugging).
readonly num_nodes="${E2E_TEST_NUM_NODES:-${NUMBER_NODES:-9}}"
readonly boskos_resource_type="${E2E_TEST_BOSKOS_RESOURCE_TYPE:-${GCE_PD_BOSKOS_RESOURCE_TYPE:-gke-internal-project}}"

ginkgo_focus="${E2E_TEST_FOCUS:-}"
# TODO(amacaskill): Remove oidc from default skip when the test can be run without additional configuration.
readonly ginkgo_skip="${E2E_TEST_SKIP:-should.succeed.in.performance.test|oidc}"
readonly ginkgo_procs="${E2E_TEST_GINKGO_PROCS:-40}"
readonly ginkgo_timeout="${E2E_TEST_GINKGO_TIMEOUT:-4h}"
readonly ginkgo_flake_attempts="${E2E_TEST_GINKGO_FLAKE_ATTEMPTS:-2}"
readonly gcsfuse_client_protocol=${GCSFUSE_CLIENT_PROTOCOL:-http1}
readonly enable_zb=${ENABLE_ZB:-false}
readonly enable_sidecar_bucket_access_check=${ENABLE_SIDECAR_BUCKET_ACCESS_CHECK:-true}
readonly enable_gcsfuse_profiles=${ENABLE_GCSFUSE_PROFILES:-true}
readonly enable_gcsfuse_kernel_params=${ENABLE_GCSFUSE_KERNEL_PARAMS:-true}
readonly enable_shared_mount=${ENABLE_SHARED_MOUNT:-false}
readonly use_capacity_advisor=${USE_CAPACITY_ADVISOR:-false}
# TODO(yaozile): Remove overlay default once shared-mount overlay is promoted to stable.
if [ "${enable_shared_mount}" = true ]; then
  if [ -z "${E2E_TEST_FOCUS:-}" ]; then
    ginkgo_focus="shared-mount"
  fi
  if [ -z "${OVERLAY:-}" ] || [ "${OVERLAY}" = "stable" ] || [ "${OVERLAY}" = "dev" ]; then
    overlay="shared-mount"
  else
    overlay="${OVERLAY}"
  fi
else
  # Default to dev overlay so that --assume-good-sidecar-version is used.
  overlay="${OVERLAY:-dev}"
fi
readonly overlay
readonly ginkgo_focus
readonly gcsfuse_pr_number=${GCSFUSE_PR_NUMBER:-}

if [ "${skip_csi_driver_install}" = true ]; then
  use_gke_managed_driver=false
  if [ x"${REGISTRY:-}" = x ]; then
    REGISTRY=ignored
  fi
fi

# Initialize ginkgo.
export PATH=${PATH}:$(go env GOPATH)/bin
## Keep this up to date with ../go.mod.
go install github.com/onsi/ginkgo/v2/ginkgo@v2.27.0

cd "${PKGDIR}"

# Build e2e-test CLI
pushd ./test
go build -mod=readonly -o ${PKGDIR}/bin/e2e-test-ci ./e2e
popd
chmod +x "${PKGDIR}/bin/e2e-test-ci"

# Prepare the test cmd
base_cmd="${PKGDIR}/bin/e2e-test-ci \
            --pkg-dir=${PKGDIR} \
            --run-in-prow=false \
            --manage-cluster-lifecycle=${manage_cluster_lifecycle} \
            --use-boskos=${use_boskos} \
            --project-id=${project_id} \
            --number-nodes=${num_nodes} \
            --boskos-resource-type=${boskos_resource_type} \
            --gke-cluster-region=${gke_cluster_region} \
            --use-gke-autopilot=${use_gke_autopilot} \
            --api-endpoint-override=${cloudsdk_api_endpoint_overrides_container} \
            --gke-gcloud-args=\"${gke_gcloud_args}\" \
            --image-registry=${REGISTRY} \
            --build-gcs-fuse-csi-driver=${build_gcs_fuse_csi_driver} \
            --build-gcs-fuse-from-source=${build_gcsfuse_from_source} \
            --deploy-overlay-name=${overlay} \
            --use-gke-managed-driver=${use_gke_managed_driver} \
            --skip-csi-driver-install=${skip_csi_driver_install} \
            --gke-cluster-version=${gke_cluster_version} \
            --gke-release-channel=${gke_release_channel} \
            --node-image-type=${node_image_type} \
            --ginkgo-focus=\"${ginkgo_focus}\" \
            --ginkgo-skip=\"${ginkgo_skip}\" \
            --ginkgo-procs=${ginkgo_procs} \
            --ginkgo-timeout=${ginkgo_timeout} \
            --gcsfuse-client-protocol=${gcsfuse_client_protocol} \
            --ginkgo-flake-attempts=${ginkgo_flake_attempts} \
            --gcsfuse-enable-zb=${enable_zb} \
            --enable-sidecar-bucket-access-check=${enable_sidecar_bucket_access_check} \
            --enable-gcsfuse-profiles=${enable_gcsfuse_profiles} \
            --enable-gcsfuse-kernel-params=${enable_gcsfuse_kernel_params} \
            --enable-shared-mount=${enable_shared_mount} \
            --use-capacity-advisor=${use_capacity_advisor} \
            ${gcsfuse_pr_number:+--gcsfuse-pr-number=${gcsfuse_pr_number}}"
eval "$base_cmd"
