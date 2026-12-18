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

# This script will install kustomize, which is a tool that simplifies patching
# Kubernetes manifests for different environments.
# https://github.com/kubernetes-sigs/kustomize

set -o nounset
set -o errexit
set -o pipefail

target="$0"
while [ -L "${target}" ]; do
  target_dir="$(dirname -- "${target}")"
  link_dir="$(CDPATH="" cd -P -- "${target_dir}" && pwd -P)"
  target="$(readlink -- "${target}")"
  if [[ "${target}" != /* ]]; then
    target="${link_dir}/${target}"
  fi
done
target_dir="$(dirname -- "${target}")"
script_dir="$(CDPATH="" cd -P -- "${target_dir}" && pwd -P)"
readonly INSTALL_DIR="${script_dir}/../bin"

if [ ! -f "${INSTALL_DIR}" ]; then
  mkdir -p -- "${INSTALL_DIR}"
fi
rm -f -- "${INSTALL_DIR}/kustomize"

echo "installing kustomize"

tmpDir="$(mktemp -d)"
if [[ ! "$tmpDir" || ! -d "$tmpDir" ]]; then
  echo "Could not create temp dir."
  exit 1
fi

function cleanup {
  rm -rf -- "$tmpDir"
}

trap cleanup EXIT

pushd -- "$tmpDir" >& /dev/null

version="v5.4.3"
arch="amd64"
opsys=""
expected_sha256=""
# Update checksums from the release checksums.txt when bumping version.
if [[ "${OSTYPE:-}" == linux* ]]; then
  opsys="linux"
  expected_sha256="3669470b454d865c8184d6bce78df05e977c9aea31c30df3c669317d43bcc7a7"
elif [[ "${OSTYPE:-}" == darwin* ]]; then
  opsys="darwin"
  expected_sha256="6a708ef727594bbb5f2b8f9f8049375a6028d57fa8897c1f9e78effde4e403a2"
else
  echo "Unsupported OS: ${OSTYPE:-}" >&2
  exit 1
fi

archive="kustomize_${version}_${opsys}_${arch}.tar.gz"
url="https://github.com/kubernetes-sigs/kustomize/releases/download/kustomize%2F${version}/${archive}"
curl --proto '=https' --tlsv1.2 -fsSL -o "${archive}" -- "${url}"

if command -v sha256sum >/dev/null 2>&1; then
  printf '%s  %s\n' "${expected_sha256}" "${archive}" | sha256sum -c -
elif command -v shasum >/dev/null 2>&1; then
  printf '%s  %s\n' "${expected_sha256}" "${archive}" | shasum -a 256 -c -
else
  echo "Neither sha256sum nor shasum is available to verify ${archive}." >&2
  exit 1
fi

tar -xzf "${archive}"

cp -- ./kustomize "${INSTALL_DIR}/kustomize"

popd >& /dev/null

"${INSTALL_DIR}/kustomize" version
