#!/usr/bin/env bash
# Licensed to the Apache Software Foundation (ASF) under one
# or more contributor license agreements.  See the NOTICE file
# distributed with this work for additional information
# regarding copyright ownership.  The ASF licenses this file
# to you under the Apache License, Version 2.0 (the
# "License"); you may not use this file except in compliance
# with the License.  You may obtain a copy of the License at
#
#   http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing,
# software distributed under the License is distributed on an
# "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
# KIND, either express or implied.  See the License for the
# specific language governing permissions and limitations
# under the License.

set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "${HERE}/lib/release-common.sh"

usage() {
  cat <<USAGE
Usage: $0 TAG (--initial | --merge INDEX_FILE) [--sign]
Package the four charts and dorisctl with SHA-512 checksums and create index.yaml.
--initial starts a new repository. For updates, supply the current website index.
--sign adds detached OpenPGP signatures. No files are uploaded.
USAGE
}
if [[ "${1:-}" == --help ]]; then usage; exit 0; fi
[[ -n "${1:-}" ]] || { usage >&2; exit 1; }
DORIS_RELEASE_TAG="$1"
shift
source "${HERE}/release.env"
validate_release_config
merge=""
initial=0
sign=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --initial) initial=1 ;;
    --sign) sign=1 ;;
    --merge)
      [[ -n "${2:-}" && "$2" != --* ]] || die "missing value for $1"
      merge="$2"
      shift ;;
    *) die "unknown argument: $1" ;;
  esac
  shift
done

charts=(doris doris-operator doris-disaggregated doris-foundationdb)
index_args=(--url "$GITHUB_DOWNLOAD_URL")
if [[ "$initial" == 1 ]]; then
  [[ -z "$merge" ]] || die "choose either --initial or --merge"
else
  [[ -f "$merge" && -s "$merge" ]] || die "provide the current --merge INDEX_FILE or explicitly use --initial"
  # Helm otherwise silently replaces entries with the same chart and version.
  for name in "${charts[@]}"; do
    if grep -Fq "$name-$VERSION.tgz" "$merge"; then
      die "$name-$VERSION.tgz is already indexed, refusing to replace a published package"
    fi
  done
  index_args+=(--merge "$merge")
fi
[[ ! -e "$BINARY_DIR" ]] || die "$BINARY_DIR already exists, remove it to package again"
require_tools git tar helm go sha512sum || die "missing tools"
verify_tag_consistency
if [[ "$sign" == 1 ]]; then
  require_tools gpg || die "install GnuPG"
  require_configured_signing_key
  export GPG_TTY="$(tty 2>/dev/null || true)"
  signer="$(resolve_signing_key)"
fi

# Stage on the same filesystem so a failed release never leaves a partial index.
mkdir -p "$(dirname "$BINARY_DIR")"
stage="$(mktemp -d "$(dirname "$BINARY_DIR")/.doris-release.XXXXXX")"
trap 'rm -rf "$stage"' EXIT
src="$stage/src"
packages="$stage/packages"
mkdir "$packages"
export_release_tree "$src"
for chart in "${charts[@]}"; do
  dir="$src/helm-charts/$chart"
  [[ -f "$dir/Chart.yaml" ]] || die "missing $chart in tag $TAG"
  # Resolve the placeholders before Helm reads Chart.yaml. Preserve each
  # dependency and database appVersion, even for the FoundationDB wrapper.
  sed -e "s/{operatorVersion}/$VERSION/g" -e "s/^version:.*/version: $VERSION/" \
    "$dir/Chart.yaml" > "$stage/Chart.yaml"
  mv "$stage/Chart.yaml" "$dir/Chart.yaml"
  cp "$src/LICENSE" "$src/NOTICE" "$dir/"
  if [[ "$chart" == doris-operator ]]; then
    sed "s/^    tag: operator-.*$/    tag: operator-$VERSION/" "$dir/values.yaml" > "$stage/values.yaml"
    mv "$stage/values.yaml" "$dir/values.yaml"
  fi
  helm lint "$dir"
  helm package "$dir" --destination "$packages"
  archive="$packages/$chart-$VERSION.tgz"
  helm template release-check "$archive" > "$stage/rendered.yaml"
  if [[ "$chart" == doris-operator ]]; then
    awk -v image="$DOCKER_IMAGE" '$1 == "image:" && $2 == image {found=1} END {exit !found}' "$stage/rendered.yaml" ||
      die "packaged operator must use $DOCKER_IMAGE"
  fi
done
(cd "$src" && bash hack/package-dorisctl.sh "$VERSION" "$TAG_COMMIT" "$packages")
for archive in "$packages"/*.tgz "$packages"/*.tar.gz; do
  checksum_and_verify "$archive"
  if [[ "$sign" == 1 ]]; then sign_and_verify "$archive" "$signer"; fi
done
helm repo index "$packages" "${index_args[@]}"
for archive in "$packages"/*.tgz; do
  grep -Fq "$GITHUB_DOWNLOAD_URL/${archive##*/}" "$packages/index.yaml" ||
    die "missing download URL for ${archive##*/}"
done
mv "$packages" "$BINARY_DIR"
ok "packaged files: $BINARY_DIR"
