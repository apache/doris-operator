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

# Builds the images and the charts of a commit in the same way as the release, and pushes the images to a private
# registry. Nothing becomes public. The settings come from config/release.env: OPERATOR_VERSION, DORIS_REPOSITORY and
# CHARTS_DIR. Log in to the registry first.
#   build-push.sh [commit]      the default is HEAD
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=/dev/null
. "${ENV_FILE:-$here/../config/release.env}"
: "${OPERATOR_VERSION:?}" "${DORIS_REPOSITORY:?}" "${CHARTS_DIR:?}"
case $DORIS_REPOSITORY in
  apache/* | docker.io/*) echo "DORIS_REPOSITORY is $DORIS_REPOSITORY, but this script is only for a private registry." >&2; exit 1 ;;
esac

top=$(git -C "$here" rev-parse --show-toplevel)
commit=$(git -C "$top" rev-parse "${1:-HEAD}^{commit}")
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
# Only what is committed, as in a release.
git -C "$top" archive "$commit" | tar -x -C "$stage"

for image in operator:Dockerfile debug:Dockerfile_doris_debug; do
  docker buildx build --platform linux/amd64,linux/arm64 --build-arg "VERSION=$OPERATOR_VERSION" --build-arg "COMMIT=$commit" \
    --label "org.opencontainers.image.version=$OPERATOR_VERSION" --label "org.opencontainers.image.revision=$commit" \
    --file "$stage/${image#*:}" --tag "$DORIS_REPOSITORY:${image%%:*}-$OPERATOR_VERSION" --push "$stage"
done

mkdir -p "$CHARTS_DIR"
for chart in doris doris-operator doris-disaggregated doris-foundationdb; do
  dir=$stage/helm-charts/$chart
  sed -i.bak -e "s/{operatorVersion}/$OPERATOR_VERSION/g" -e "s/^version:.*/version: $OPERATOR_VERSION/" "$dir/Chart.yaml"
  [ "$chart" != doris-operator ] || sed -i.bak "s/^    tag: operator-.*$/    tag: operator-$OPERATOR_VERSION/" "$dir/values.yaml"
  rm -f "$dir"/*.bak
  cp "$stage/LICENSE" "$stage/NOTICE" "$dir/"
  helm package "$dir" --destination "$CHARTS_DIR"
done
echo "$commit: images in $DORIS_REPOSITORY, charts in $CHARTS_DIR"
