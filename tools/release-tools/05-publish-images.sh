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
Usage: $0 TAG [--push]
Preview the two multi-platform builds by default. --push requires confirmation.
An image that is already published stays as it is.
USAGE
}
if [[ "${1:-}" == --help ]]; then usage; exit 0; fi
[[ -n "${1:-}" ]] || { usage >&2; exit 1; }
DORIS_RELEASE_TAG="$1"
shift
source "${HERE}/release.env"
push=0
for arg in "$@"; do
  case "$arg" in
    --push) push=1 ;;
    *) die "unknown argument: $arg" ;;
  esac
done

validate_release_config
require_tools git tar || die "missing tools"
verify_tag_consistency
verify_pinned_manifests
stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT
export_release_tree "$stage"
for file in Dockerfile Dockerfile_doris_debug; do
  [[ -f "$stage/$file" ]] || die "missing $file in tag $TAG"
done

# Only a clear "not found" allows a push.
image_published() {
  local output
  if output="$(docker buildx imagetools inspect "$1" 2>&1)"; then return 0; fi
  [[ "$output" == *"not found"* ]] || die "cannot check whether $1 exists: $output"
  return 1
}

build_image() {
  local file="$1" image="$2"
  if [[ "$push" == 1 ]] && image_published "$image"; then
    ok "$image is already published, left unchanged"
    return 0
  fi
  local args=(buildx build --build-arg "VERSION=$VERSION" --build-arg "COMMIT=$TAG_COMMIT"
    --label "org.opencontainers.image.version=$VERSION" --label "org.opencontainers.image.revision=$TAG_COMMIT"
    --platform "linux/amd64,linux/arm64" --file "$file" --tag "$image" --push .)
  if [[ "$push" == 0 ]]; then
    printf 'docker'
    printf ' %q' "${args[@]}"
    printf '\n'
  else
    (cd "$stage" && docker "${args[@]}")
  fi
}

printf 'Release %s at %s\n  %s\n  %s\n' "$TAG" "$TAG_COMMIT" "$DOCKER_IMAGE" "$DEBUG_IMAGE"
if [[ "$push" == 1 ]]; then
  require_tools docker || die "install Docker and Buildx"
  confirm "Has the PMC approved this release and has the source been published? Push these images?" ||
    die "stopped before pushing images"
  docker buildx inspect --bootstrap
else
  ok "preview only, no Docker commands will run"
fi
build_image Dockerfile "$DOCKER_IMAGE"
build_image Dockerfile_doris_debug "$DEBUG_IMAGE"
