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
mkdir -p "$tools/lib" "$tmp/fake-bin"
cp "$TOOLS_ROOT"/0[56]-*.sh "$TOOLS_ROOT/release.env" "$tools/"
cp "$TOOLS_ROOT/lib/release-common.sh" "$tools/lib/"
cp -R "$TOOLS_ROOT/../../helm-charts" "$repo/"
cp "$TOOLS_ROOT"/../../{LICENSE,NOTICE} "$repo/"
git init -q "$repo"
git -C "$repo" config user.name "Release Test"
git -C "$repo" config user.email "release-test@example.com"
printf 'tagged image\n' > "$repo/Dockerfile"
printf 'tagged debug\n' > "$repo/Dockerfile_doris_debug"
# Releases up to 26.0.1 install a moving tag.
copy_installation_files "$repo" operator-latest
git -C "$repo" add config helm-charts Dockerfile Dockerfile_doris_debug LICENSE NOTICE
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
printf '%s\n' "$*" >> "$DOCKER_LOG"
DOCKER
chmod +x "$tmp/fake-bin/docker"
export PATH="$tmp/fake-bin:$PATH"
images="$tools/05-publish-images.sh"
charts="$tools/06-package-charts.sh"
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
"$images" 9.9.9 --push <<< y >/dev/null
assert_file_contains "$DOCKER_LOG" "--build-arg VERSION=9.9.9 --build-arg COMMIT=$(git -C "$repo" rev-parse 'refs/tags/9.9.9^{commit}')"
assert_file_contains "$DOCKER_LOG" 'linux/amd64,linux/arm64 --file Dockerfile --tag apache/doris:operator-9.9.9 --push'
assert_file_contains "$DOCKER_LOG" 'Dockerfile_doris_debug --tag apache/doris:debug-9.9.9 --push'
assert_file_not_contains "$DOCKER_LOG" 'latest'
assert_file_not_contains "$DOCKER_LOG" 'selectdb'

url=https://downloads.example.test/releases
"$charts" 9.9.8 --url "$url/9.9.8" --initial --output-dir "$tmp/previous" > "$tmp/first"
previous="$tmp/previous/index.yaml"
cp "$previous" "$tmp/before"
"$charts" 9.9.9 --url "$url/9.9.9/" --merge "$previous" --output-dir "$tmp/packages" > "$tmp/second"
cmp "$previous" "$tmp/before"
for name in doris doris-operator doris-disaggregated doris-foundationdb; do
  for v in 9.9.8 9.9.9; do
    assert_file_contains "$tmp/packages/index.yaml" "$url/$v/$name-$v.tgz"
  done
  (cd "$tmp/packages" && sha512sum --check "$name-9.9.9.tgz.sha512")
  tar -tzf "$tmp/packages/$name-9.9.9.tgz" > "$tmp/files"
  assert_file_contains "$tmp/files" "$name/LICENSE"
  assert_file_contains "$tmp/files" "$name/NOTICE"
done
for v in previous/doris-operator-9.9.8 packages/doris-operator-9.9.9; do
  helm template test "$tmp/$v.tgz" > "$tmp/render"
  assert_file_contains "$tmp/render" "image: apache/doris:operator-${v##*-}"
done
for args in '--initial --merge missing' '--merge missing' ''; do
  # shellcheck disable=SC2086
  if "$charts" 9.9.9 --url "$url" $args >/dev/null 2>&1; then fail "accepted invalid arguments: $args"; fi
done
if "$charts" 9.9.9 --url "$url" --merge "$tmp/packages/index.yaml" >/dev/null 2>&1; then fail "replaced published chart"; fi
if "$charts" 9.9.9 --url "$url" --initial --output-dir "$tmp/packages" >/dev/null 2>&1; then fail "replaced output"; fi
if "$images" 9.9.9-rc1 --push <<< y >/dev/null 2>&1; then fail "accepted candidate"; fi
git -C "$repo" tag -f 9.9.9 HEAD >/dev/null
if "$images" 9.9.9 --push <<< y > "$tmp/mismatch" 2>&1; then fail "published a moved tag"; fi
assert_file_contains "$tmp/mismatch" 'tag mismatch'
if "$charts" 9.9.9 --url "$url" --initial >/dev/null 2>&1; then fail "packaged a moved tag"; fi
assert_not_exists "$repo/bin/release/9.9.9/helm"
pass
