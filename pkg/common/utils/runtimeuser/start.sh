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

conf=/var/lib/doris/config-prepared/be.conf
configured_path=$(be_setting "$conf" doris_cgroup_cpu_path)
if [[ -n "$configured_path" && "$configured_path" != /doris-helper/cgroup ]]; then
 echo 'HelperConfigInvalid: doris_cgroup_cpu_path must be empty or /doris-helper/cgroup' >&2
 exit 1
fi
start=$(process_start_time /proc "$$")
request="$$:$start"
printf '%s\n' "$request" > /doris-helper/request/process
ready=false
for ((i=0;i<120;i++)); do
 if read -r token cores 2>/dev/null < /doris-helper/ready &&
    [[ "$token" == "$request" && "$cores" =~ ^[1-9][0-9]*$ ]] &&
    mountpoint -q /doris-helper/cgroup/query; then
  ready=true
  break
 fi
 sleep 1
done
$ready || { echo 'HelperHandshakeTimeout: CPU delegation and its propagated bind mount were not ready within 120s; check the helper logs' >&2; exit 1; }

configured=$(be_setting "$conf" num_cores)
if [[ "$configured" =~ ^\$\{([a-zA-Z_][a-zA-Z_0-9]*)\}$ ]]; then
 variable=${BASH_REMATCH[1]}
 configured=${!variable-}
 [[ -n "$configured" ]] || { echo 'HelperConfigInvalid: num_cores refers to an unset variable' >&2; exit 1; }
fi
if [[ "$configured" =~ ^\+?0*[1-9][0-9]*$ ]]; then
 cores=$configured
elif [[ -n "$configured" && ! "$configured" =~ ^[-+]?0+$ && ! "$configured" =~ ^-[0-9]+$ ]]; then
 echo 'HelperConfigInvalid: the effective num_cores must be an integer' >&2
 exit 1
fi
sed -E '/^[[:space:]]*(doris_cgroup_cpu_path|num_cores)[[:space:]]*=/d' "$conf" > "$conf.new"
printf '\ndoris_cgroup_cpu_path = /doris-helper/cgroup\nnum_cores = %s\n' "$cores" >> "$conf.new"
mv "$conf.new" "$conf"
# The image entrypoints honor BE_CPU_LIMIT by appending a later assignment.
# With delegation enabled the verified quota or user value governs.
unset BE_CPU_LIMIT
exec "$@"
