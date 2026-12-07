#!/bin/bash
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

source=$1
output=/helper-config
if [[ -d "$source" ]]; then
 for file in "$source"/*; do
  [[ -f "$file" ]] || continue
  cp -L -- "$file" "$output/"
 done
fi
if [[ ! -f "$output/be.conf" ]]; then
 cp /opt/apache-doris/be/conf/be.conf "$output/be.conf"
fi
conf="$output/be.conf"
configured_path=$(be_setting "$conf" doris_cgroup_cpu_path)
if [[ -n "$configured_path" && "$configured_path" != /doris-helper/cgroup ]]; then
 echo 'HelperConfigInvalid: doris_cgroup_cpu_path must be empty or /doris-helper/cgroup' >&2
 exit 1
fi
# Save the prepared input so a main-container restart never mistakes the
# preceding start's generated num_cores for an explicit user setting.
sed '/^[[:space:]]*doris_cgroup_cpu_path[[:space:]]*=/d' "$conf" > "$output/.doris-helper-be.conf"
printf '\ndoris_cgroup_cpu_path = /doris-helper/cgroup\n' >> "$output/.doris-helper-be.conf"
