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

version=$1
commit=$2
output=$3
if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+([-.][[:alnum:].-]+)?$ || ! "$commit" =~ ^[0-9a-f]+$ ]]; then
  printf 'Set VERSION to a release version and build from a Git checkout\n' >&2
  exit 1
fi
mkdir -p "$output"
output=$(cd "$output" && pwd)
stage=$(mktemp -d)
cleanup() {
  find "$stage" -depth -delete
}
trap cleanup EXIT

# Keep the package contents the same across architectures. Publish each
# archive and its checksum only after the binary and archive are complete.
for platform in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64; do
  name="dorisctl-$version-$platform"
  mkdir "$stage/$name"
  CGO_ENABLED=0 GOOS=${platform%-*} GOARCH=${platform#*-} \
    go build -trimpath -ldflags="-s -w -X main.VERSION=$version -X main.COMMIT=$commit" -o "$stage/$name/dorisctl" ./cmd/dorisctl
  cp LICENSE NOTICE "$stage/$name/"
  tar -C "$stage" -czf "$stage/$name.tar.gz" "$name"
  (
    cd "$stage"
    if command -v sha512sum >/dev/null 2>&1; then
      sha512sum "$name.tar.gz" > "$name.tar.gz.sha512"
    else
      shasum -a 512 "$name.tar.gz" > "$name.tar.gz.sha512"
    fi
  )
  mv "$stage/$name.tar.gz" "$stage/$name.tar.gz.sha512" "$output/"
  printf '%s\n' "$output/$name.tar.gz"
done
