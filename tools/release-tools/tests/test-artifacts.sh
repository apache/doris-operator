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
# shellcheck source=testlib.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/testlib.sh"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
repo="$tmp/repo"
tools="$repo/tools/release-tools"
mkdir -p "$tools/lib" "$tmp/fake-bin" "$repo/hack"
cp "$TOOLS_ROOT"/0[56]-*.sh "$TOOLS_ROOT/release.env" "$tools/"
cp "$TOOLS_ROOT/lib/release-common.sh" "$tools/lib/"
cp -R "$TOOLS_ROOT/../../helm-charts" "$repo/"
cp "$TOOLS_ROOT"/../../{LICENSE,NOTICE} "$repo/"
cp "$TOOLS_ROOT/../../hack/package-dorisctl.sh" "$repo/hack/"
git init -q "$repo"
git -C "$repo" config user.name "Release Test"
git -C "$repo" config user.email "release-test@example.com"
printf 'tagged image\n' > "$repo/Dockerfile"
printf 'tagged debug\n' > "$repo/Dockerfile_doris_debug"
# Releases up to 26.0.1 install a moving tag.
copy_installation_files "$repo" operator-latest
git -C "$repo" add config hack helm-charts Dockerfile Dockerfile_doris_debug LICENSE NOTICE
git -C "$repo" commit -qm initial
git -C "$repo" tag -a 9.9.8 -m previous
copy_installation_files "$repo" operator-9.9.9
git -C "$repo" commit -qam pinned
git -C "$repo" tag -a 9.9.9 -m current
export DORIS_RELEASE_REMOTE="$tmp/remote.git"
git init -q --bare "$DORIS_RELEASE_REMOTE"
git -C "$repo" push -q "$DORIS_RELEASE_REMOTE" --tags

# A moving HEAD, a branch named like a tag, and local files must not enter a release.
printf 'broken\n' > "$repo/helm-charts/doris/Chart.yaml"
printf 'wrong image\n' > "$repo/Dockerfile"
git -C "$repo" commit -qam later
git -C "$repo" branch 9.9.9
touch "$repo/private.txt"
export DOCKER_LOG="$tmp/docker.log"
cat > "$tmp/fake-bin/docker" <<'DOCKER'
#!/usr/bin/env bash
set -eu
if [[ "$2" == build ]]; then
  [[ ! -e private.txt && ! -e .git && "$(cat Dockerfile)" == 'tagged image' ]]
fi
if [[ "$2 $3" == 'imagetools inspect' ]]; then
  [[ -z "${REGISTRY_ERROR:-}" ]] || { echo "ERROR: $REGISTRY_ERROR" >&2; exit 1; }
  grep -Fxq "$4" "$PUBLISHED_IMAGES" || { echo "ERROR: docker.io/$4: not found" >&2; exit 1; }
  exit 0
fi
printf '%s\n' "$*" >> "$DOCKER_LOG"
[[ "$2" == build ]] || exit 0
[[ "$*" != *"${FAILING_IMAGE:-none}"* ]] || exit 1
while [[ "$1" != --tag ]]; do shift; done
printf '%s\n' "$2" >> "$PUBLISHED_IMAGES"
DOCKER
export PUBLISHED_IMAGES="$tmp/published-images"
: > "$PUBLISHED_IMAGES"
# Stands in for the compiler: the "binary" holds the arguments of its build.
cat > "$tmp/fake-bin/go" <<'GO'
#!/usr/bin/env bash
set -eu
[[ ! -e private.txt && ! -e .git ]]
arguments="$GOOS-$GOARCH $*"
while [[ "$1" != -o ]]; do shift; done
printf '%s\n' "$arguments" > "$2"
GO
chmod +x "$tmp/fake-bin/docker" "$tmp/fake-bin/go"
export PATH="$tmp/fake-bin:$PATH"
images="$tools/05-publish-images.sh"
binaries="$tools/06-package-binaries.sh"
"$images" 9.9.9 > "$tmp/plan"
assert_file_contains "$tmp/plan" 'apache/doris:operator-9.9.9'
assert_file_contains "$tmp/plan" 'apache/doris:debug-9.9.9'
assert_file_not_contains "$tmp/plan" 'latest'
if "$images" 9.9.9 --push <<< n >/dev/null 2>&1; then fail "ignored cancellation"; fi
assert_not_exists "$DOCKER_LOG"
if "$images" 9.9.9 --push --latest <<< y >/dev/null 2>&1; then fail "accepted a moving tag"; fi
if "$images" 9.9.8 --push <<< y > "$tmp/moving" 2>&1; then fail "published a release that installs a moving tag"; fi
assert_file_contains "$tmp/moving" 'must use apache/doris:operator-9.9.8'
assert_not_exists "$DOCKER_LOG"
# Stop when it is unknown whether an image exists. After a failure, publish only what is missing.
if REGISTRY_ERROR='503 Service Unavailable' "$images" 9.9.9 --push <<< y > "$tmp/unknown" 2>&1; then
  fail "pushed without knowing which images exist"
fi
assert_file_contains "$tmp/unknown" '503 Service Unavailable'
assert_file_not_contains "$DOCKER_LOG" 'buildx build'
if FAILING_IMAGE=apache/doris:debug-9.9.9 "$images" 9.9.9 --push <<< y >/dev/null 2>&1; then fail "ignored a failed image"; fi
"$images" 9.9.9 --push <<< y > "$tmp/retry" 2>&1
assert_file_contains "$tmp/retry" 'apache/doris:operator-9.9.9 is already published'
assert_eq 1 "$(grep -c -- '--tag apache/doris:operator-9.9.9 ' "$DOCKER_LOG")"
assert_eq 2 "$(grep -c -- '--tag apache/doris:debug-9.9.9 ' "$DOCKER_LOG")"
assert_file_contains "$DOCKER_LOG" "--build-arg VERSION=9.9.9 --build-arg COMMIT=$(git -C "$repo" rev-parse 'refs/tags/9.9.9^{commit}')"
assert_file_contains "$DOCKER_LOG" 'linux/amd64,linux/arm64 --file Dockerfile --tag apache/doris:operator-9.9.9 --push'
assert_file_contains "$DOCKER_LOG" 'Dockerfile_doris_debug --tag apache/doris:debug-9.9.9 --push'
assert_file_not_contains "$DOCKER_LOG" 'latest'
assert_file_not_contains "$DOCKER_LOG" 'selectdb'

url=https://github.com/apache/doris-operator/releases/download
"$binaries" 9.9.8 --initial > "$tmp/first"
previous="$repo/bin/release/9.9.8/index.yaml"
cp "$previous" "$tmp/before"
"$binaries" 9.9.9 --merge "$previous" > "$tmp/second"
cmp "$previous" "$tmp/before"
packages="$repo/bin/release/9.9.9"
for name in doris doris-operator doris-disaggregated doris-foundationdb; do
  for v in 9.9.8 9.9.9; do
    assert_file_contains "$packages/index.yaml" "$url/$v/$name-$v.tgz"
  done
  (cd "$packages" && sha512sum --check "$name-9.9.9.tgz.sha512")
  tar -tzf "$packages/$name-9.9.9.tgz" > "$tmp/files"
  assert_file_contains "$tmp/files" "$name/LICENSE"
  assert_file_contains "$tmp/files" "$name/NOTICE"
done
for v in 9.9.8 9.9.9; do
  helm template test "$repo/bin/release/$v/doris-operator-$v.tgz" > "$tmp/render"
  assert_file_contains "$tmp/render" "image: apache/doris:operator-$v"
done
for platform in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64; do
  name="dorisctl-9.9.9-$platform"
  (cd "$packages" && sha512sum --check "$name.tar.gz.sha512")
  tar -xzf "$packages/$name.tar.gz" -C "$tmp"
  assert_file_contains "$tmp/$name/dorisctl" "$platform build"
  assert_file_contains "$tmp/$name/dorisctl" "main.VERSION=9.9.9 -X main.COMMIT=$(git -C "$repo" rev-parse 'refs/tags/9.9.9^{commit}')"
  assert_exists "$tmp/$name/LICENSE"
  assert_exists "$tmp/$name/NOTICE"
done
assert_file_not_contains "$packages/index.yaml" dorisctl
if "$binaries" 9.9.9 --initial > "$tmp/again" 2>&1; then fail "replaced packaged files"; fi
assert_file_contains "$tmp/again" 'already exists'
cp "$packages/index.yaml" "$tmp/current"
rm -r "$packages"
for args in '--initial --merge missing' '--merge missing' '' "--initial --url $url"; do
  # shellcheck disable=SC2086
  if "$binaries" 9.9.9 $args >/dev/null 2>&1; then fail "accepted invalid arguments: $args"; fi
done
if "$binaries" 9.9.9 --merge "$tmp/current" >/dev/null 2>&1; then fail "replaced published chart"; fi
if "$images" 9.9.9-rc1 --push <<< y >/dev/null 2>&1; then fail "accepted candidate"; fi
git -C "$repo" tag -f 9.9.9 HEAD >/dev/null
if "$images" 9.9.9 --push <<< y > "$tmp/mismatch" 2>&1; then fail "published a moved tag"; fi
assert_file_contains "$tmp/mismatch" 'tag mismatch'
if "$binaries" 9.9.9 --initial >/dev/null 2>&1; then fail "packaged a moved tag"; fi
assert_not_exists "$packages"
pass
