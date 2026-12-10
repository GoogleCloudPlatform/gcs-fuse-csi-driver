<!--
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
-->

# Test

The repo has created Make commands for all the tests. Please clone the repo and run the following commands from the root level of the repo.

## Unit test

```bash
make unit-test
```

## Sanity test

```bash
make sanity-test
```

## End-to-end test
### Prerequisites

1. Enable the following GCP API:
   - [Cloud Resource Manager API](https://cloud.google.com/resource-manager/reference/rest)
   - [Google Cloud Storage JSON API](https://cloud.google.com/storage/docs/json_api)

2. Configure your gcloud:

    ```bash
    gcloud auth login
    gcloud config set <your-project>
    gcloud auth application-default login
    ```

3. Create a GKE cluster:

    If you want to run the test against GKE pre-installed CSI driver, please follow the GKE documentation [Access Cloud Storage buckets with the Cloud Storage FUSE CSI driver](https://cloud.google.com/kubernetes-engine/docs/how-to/persistent-volumes/cloud-storage-fuse-csi-driver) to create a cluster with the Cloud Storage FUSE CSI driver enabled.

    Otherwise, follow [GKE documentation](https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity#enable_on_cluster) to create a **Standard** cluster with workload identity enabled,  **without** enabling the `GcsFuseCsiDriver` add-on.
    
    The test can be run with an existing manually deployed CSI driver (via the [installation instruction](../docs/installation.md), or the e2e test can build and install the CSI driver. See below for the parameter choices to make that happen.

4. Make sure the current kubelet context uses the cluster

    The e2e test code will automatically parse the current kubelet context to get your cluster information. Before you run the test, run the following command to ensure the current kubelet context uses the right cluster:

    ```bash
    kubectl config current-context
    ```

    If the current kubelet context does not use the cluster you want to test against, run the following command to switch to the right cluster:

    ```bash
    # for regional clusters:
    gcloud container clusters get-credentials <your-cluster-name> --region <cluster-region>

    # for zonal clusters:
    gcloud container clusters get-credentials <your-cluster-name> --zone <cluster-zone>
    ```

    If your kubelet config file is not located in ~/.kube/config, please run the following command to set your kubelet config location:

    ```bash
    export KUBECONFIG=<your-kubelet-config-location>
    ```

### Run end-to-end test

You can control the test through the following make parameters, eg `make e2e-test REGISTRY=us-docker.pkg.dev/foo`.

- `REGISTRY`: Change the container registry to your own if you need to build your own CSI images. Make sure you have permission to push images to the container registry. An example value might be `us-docker.pkg.dev/$your-registry-name/$your-registry-folder`. Required if the managed driver is not used.
- `OVERLAY`: default value is `stable`. Change the kustomize overlay name for manual installation.
- `STAGINGVERSION`: default value is the current git commit hash. Pass the container image version if you need to build your own CSI images with a different version.
- `E2E_TEST_USE_GKE_AUTOPILOT`: default value is `false`. Change it to `true` if you will test the CSI driver on an Autopilot cluster.
- `CLOUDSDK_API_ENDPOINT_OVERRIDES_CONTAINER`: default value is `https://container.googleapis.com/`. **Only works for Google GKE developers.** Valid values are `https://staging-container.sandbox.googleapis.com/`, `https://staging2-container.sandbox.googleapis.com/`, and `https://test-container.sandbox.googleapis.com/`.
- `E2E_TEST_USE_GKE_MANAGED_DRIVER`: default value is `true`. Change it to `false` if you want to manually install the CSI driver.
- `E2E_TEST_BUILD_DRIVER`: default value is `false`. Change it to `true` if you want to build the CSI images from source code. This will automatically set to `true` when `GCSFUSE_PR_NUMBER` is set.
- `BUILD_GCSFUSE_FROM_SOURCE`: default value is `false`. Change it to `true` if you want to build the GCS FUSE binary from source code. This will automatically set to `true` when `GCSFUSE_PR_NUMBER` is set.
- `GCSFUSE_PR_NUMBER`: default value is empty. Pass the Pull Request Number of `gcsfuse` (e.g., `4651` from `https://github.com/GoogleCloudPlatform/gcsfuse/pull/4651`) to enable two behaviors simultaneously:
  1. **Test config**: Fetches `test_config.yaml` from the PR's head commit, so integration tests use the test definitions from that PR.
  2. **Build from source**: Automatically sets `BUILD_GCSFUSE_FROM_SOURCE=true` and resolves the PR's fork repo URL and branch name, so the GCSFuse binary (and sidecar image) is built from that PR's code. Works for both main-repo and fork PRs.
- `E2E_TEST_FOCUS`: default value is an empty string. The value will be passed to `ginkgo run --focus` flag.
- `E2E_TEST_SKIP`: default value is `should.succeed.in.performance.test`. The value will be passed to `ginkgo run --skip` flag.
- `E2E_TEST_GINKGO_PROCS`: default value is `5`. The value will be passed to `ginkgo run --procs` flag.
- `E2E_TEST_GINKGO_TIMEOUT`: default value is `2h`. The value will be passed to `ginkgo run --timeout` flag.
- `E2E_TEST_GINKGO_FLAKE_ATTEMPTS`: default value is `2`. The value will be passed to `ginkgo run --flake-attempts` flag.
- `ENABLE_ZB`: default value is `false`. Change it to `true` if you want the bucket used during testing to be a Zonal Bucket created in the selected cluster zone (or the first known ZB-supported zone in the region when only a region is provided, falling back to `us-central1-a` if the region has no known ZB zones).
- `GCSFUSE_CLIENT_PROTOCOL`: default value is 'http1'. Change to 'grpc' to alter the type of protocol gcsfuse uses to communicate with gcs
- `E2E_TEST_MANAGE_CLUSTER_LIFECYCLE`: default value is `false`. Change it to `true` if you want the test runner to create and destroy the GKE cluster for the test.
- `USE_CAPACITY_ADVISOR`: default value is `false` (defaults to `true` in Prow CI). Whether to use GCE Capacity Advisor to select node locations and fallback regions. Only used when `E2E_TEST_MANAGE_CLUSTER_LIFECYCLE=true`; ignored when running on an existing cluster. Requires IAM access to the internal `prow-gob-internal-boskos-01` project while `STANDARD` capacity advice is in preview, so external users should leave this set to `false`.
- `E2E_TEST_GKE_CLUSTER_VERSION`: It denotes the GKE cluster master and node version. If `E2E_TEST_MANAGE_CLUSTER_LIFECYCLE` is `true`, it specifies the version of the cluster to be created (defaults to `latest` if not provided). If `E2E_TEST_MANAGE_CLUSTER_LIFECYCLE` is `false`, it auto-detects the version of the existing cluster (can be overridden by setting this parameter). The version is used by the test framework to check for feature compatibility.
- `E2E_TEST_USE_BOSKOS`: default value is `false`. Change it to `true` if you want to use Boskos to acquire a project. Useful for debugging Boskos infrastructure locally.  More details around boskos debugging are available [here](https://gke-internal.googlesource.com/test-infra/+/refs/heads/master/deployments/gke-managed-storage-team/boskos/README.md) (for internal use only).
- `IMAGE_TYPE`: default value is `cos_containerd`. GKE node OS image type used when creating a Standard cluster (e.g., `ubuntu_containerd`).
- `E2E_TEST_PROJECT_ID`: default value is empty. GCP project ID to run E2E tests. Required when managing cluster lifecycle without Boskos.
- `E2E_TEST_GKE_GCLOUD_ARGS` (or `GKE_GCLOUD_ARGS`): default value is empty. Additional arguments passed to underlying `gcloud` commands executed during cluster lifecycle management (e.g. `--impersonate-service-account=<sa-email>`). This is especially required during local Boskos debugging to impersonate a service account with IAM permissions on the leased project.
```bash
# Run the test on an Autopilot cluster with the GcsFuseCsiDriver add-on enabled.
make e2e-test E2E_TEST_USE_GKE_MANAGED_DRIVER=true E2E_TEST_USE_GKE_AUTOPILOT=true

# Build the CSI driver and install it before the test. The GCS FUSE binary will be built from source code. The images will be using the version "v999.999.999", and will be pushed to your own container registry.
make e2e-test E2E_TEST_USE_GKE_MANAGED_DRIVER=false E2E_TEST_BUILD_DRIVER=true BUILD_GCSFUSE_FROM_SOURCE=true STAGINGVERSION=v999.999.999 REGISTRY=my-registry


# Build and test against a specific GCSFuse PR.
make e2e-test E2E_TEST_USE_GKE_MANAGED_DRIVER=false E2E_TEST_BUILD_DRIVER=true \
  GCSFUSE_PR_NUMBER=4651 STAGINGVERSION=v999.999.999 REGISTRY=my-registry
# Run the test with customized Ginkgo flags.
make e2e-test E2E_TEST_FOCUS=gcsfuseIntegration E2E_TEST_SKIP=failedMount E2E_TEST_GINKGO_PROCS=3 E2E_TEST_GINKGO_TIMEOUT=20m E2E_TEST_GINKGO_FLAKE_ATTEMPTS=1

# You can optionally create and tear down a GKE cluster through E2E_TEST_MANAGE_CLUSTER_LIFECYCLE; whether the GCS Fuse CSI driver is enabled in the cluster is controlled by E2E_TEST_USE_GKE_MANAGED_DRIVER. Refer to Managed Cluster Configuration for more details.

# Fixed Project Automation (Non-Managed Driver): Automatically provision and tear down a GKE cluster in a specific GCP project, and install the driver from source.
make e2e-test \
  E2E_TEST_USE_GKE_MANAGED_DRIVER=false \
  REGISTRY=us-central1-docker.pkg.dev/$PROJECT_ID/gcs-fuse-csi-driver \
  STAGINGVERSION=prow-gob-internal-boskos-1 \
  E2E_TEST_MANAGE_CLUSTER_LIFECYCLE=true \
  E2E_TEST_PROJECT_ID=$PROJECT_ID

# Fixed Project Automation (Managed Driver): Automatically provision and tear down a GKE cluster in a specific GCP project, using the GKE-managed driver.
# You can optionally specify a cluster version using E2E_TEST_GKE_CLUSTER_VERSION (defaults to 'latest').
make e2e-test \
  E2E_TEST_USE_GKE_MANAGED_DRIVER=true \
  E2E_TEST_MANAGE_CLUSTER_LIFECYCLE=true \
  E2E_TEST_PROJECT_ID=$PROJECT_ID \
  E2E_TEST_GKE_CLUSTER_VERSION=1.36

# To debug boskos infrastructure locally, you can use E2E_TEST_USE_BOSKOS=true which would try to lease a project from boskos pool. But this is to be used only for debugging boskos infrastructure. It needs a running boskos server and is currently access restricted to the repo owners. Refer internal test-infra repo for more details on boskos debugging.
export BOSKOS_URL=http://localhost:8080
make e2e-test \
  E2E_TEST_USE_BOSKOS=true \
  E2E_TEST_MANAGE_CLUSTER_LIFECYCLE=true \
  E2E_TEST_GKE_CLUSTER_VERSION=latest \
  GKE_CLUSTER_REGION=us-central1 \
  E2E_TEST_GKE_GCLOUD_ARGS="--impersonate-service-account=<sa-email>"
```

#### Managed Cluster Configuration

You can optionally create and tear down a GKE cluster through `E2E_TEST_MANAGE_CLUSTER_LIFECYCLE` (defaulted to `false`). Whether the GCS Fuse CSI driver is enabled in the cluster is controlled by `E2E_TEST_USE_GKE_MANAGED_DRIVER`.

When `E2E_TEST_MANAGE_CLUSTER_LIFECYCLE` is set to `true`, the test runner provisions a GKE cluster with the same configurations as used by the prow job. These can be updated as needed through the below parameters:
- **Cluster Type**: Standard GKE Cluster (default) or Autopilot (if `E2E_TEST_USE_GKE_AUTOPILOT=true`).
- **Release Channel**: `rapid` (can be overridden by `GKE_RELEASE_CHANNEL` environment variable).
- **Version**: Determined by `E2E_TEST_GKE_CLUSTER_VERSION` (local) or `GKE_CLUSTER_VERSION` (CI).
- **Region & Capacity Selection**: Determined by `GKE_CLUSTER_REGION` (default: `us-central1`).
  - **Dynamic Fallback & Capacity Checks**: When `USE_CAPACITY_ADVISOR=true`, as enabled by default in Prow, the test runner pre-flights compute availability across candidate fallback regions using the Compute Engine Capacity Advisor API. It evaluates obtainability scores, stack-ranks candidate regions from highest to lowest score, and attempts cluster creation in the top-ranked region to mitigate regional stockouts. It queries on-demand (`STANDARD`) capacity against the allowlisted `prow-gob-internal-boskos-01` project, because `STANDARD` is not GA yet, so it requires access to that project. Note that `USE_CAPACITY_ADVISOR` is only used when `E2E_TEST_MANAGE_CLUSTER_LIFECYCLE=true`, and is ignored when running tests against an existing cluster.
  - **Bucket Co-location**: Selecting a fallback region/zone also implicitly updates the `--test-bucket-location` passed to Ginkgo, ensuring test GCS buckets (including Zonal Buckets when `ENABLE_ZB=true`) are co-located in the same region or zone as the cluster to prevent cross-region or cross-zone data transfer.
- **Node Pool Configuration** (Standard cluster only):
  - **Node Count**: 9 nodes (can be overridden by `E2E_TEST_NUM_NODES` or `NUMBER_NODES` env var).
  - **Machine Type**: `n2-standard-8` (can be overridden by `MACHINE_TYPE` env var).
  - **Image Type**: `cos_containerd` (can be overridden by `IMAGE_TYPE` env var, e.g. `ubuntu_containerd`).
- **Workload Identity**: Enabled by default using the GCP project's workload pool (`<project-id>.svc.id.goog`).
- **CSI Driver**: Installs the GKE-managed GCS FUSE CSI Driver addon by default (can be disabled by setting `E2E_TEST_USE_GKE_MANAGED_DRIVER=false`).
- **Custom gcloud Arguments**: Extra arguments passed to underlying `gcloud` commands via `E2E_TEST_GKE_GCLOUD_ARGS` or `GKE_GCLOUD_ARGS` (e.g. `--impersonate-service-account=<sa-email>`).

## Performance test

The performance test is a part of the e2e test suite. You can run the following shortcut to run the performance test on an existing cluster with the CSI driver installed.

Make sure the cluster has at least one `n2-standard-32` node. The test lasts about 2 hours.

```bash
make perf-test
```

You can also customize the performance test via `make e2e-test`:

```bash
# Build the CSI driver and install it before the test.
make e2e-test E2E_TEST_USE_MANAGED_DRIVER=false E2E_TEST_BUILD_DRIVER=true BUILD_GCSFUSE_FROM_SOURCE=false E2E_TEST_GINKGO_TIMEOUT=3h E2E_TEST_SKIP= E2E_TEST_FOCUS=should.succeed.in.performance.test E2E_TEST_GINKGO_FLAKE_ATTEMPTS=1
```
