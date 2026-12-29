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
store="/runtime-store/.doris-runtime-config/$POD_NAME"
mkdir -p "$store"
if [[ -d /runtime-source ]]; then
    cp -RL /runtime-source/. /runtime-prepared/
fi
if [[ ! -f "/runtime-prepared/$RUNTIME_BASE" ]]; then
    cp "$RUNTIME_HOME/conf/$RUNTIME_BASE" "/runtime-prepared/$RUNTIME_BASE"
fi
custom="${RUNTIME_COMPONENT}_custom.conf"
# ConfigMaps may contain initial overrides. Seed once, then remove the source
# entry so the image's entrypoint cannot symlink the mutable file to a ConfigMap.
if [[ ! -e "$store/$custom" ]]; then
    echo "The volume has no settings that were changed online. Doris starts with $RUNTIME_BASE." >&2
    if [[ -f "/runtime-prepared/$custom" ]]; then
        cp "/runtime-prepared/$custom" "$store/$custom"
    else
        : > "$store/$custom"
    fi
fi
rm -f "/runtime-prepared/$custom"
# BE saves these itself: the address of the meta service that it got from FE, and its
# broken disks. Without this step, they end with the container, and BE looks again.
learned='^[[:space:]]*(meta_service_endpoint|broken_storage_path)[[:space:]]*='
if [[ "$RUNTIME_COMPONENT" == be ]] && grep -Eq "$learned" "$store/$custom"; then
    { grep -Ev "$learned" "$store/$custom" || [[ $? == 1 ]]; } > "$store/$custom.new" && mv -f "$store/$custom.new" "$store/$custom" ||
        echo "Cannot write to the volume, for example because it is full. BE keeps its former meta_service_endpoint and broken_storage_path." >&2
fi
# Remove prior assignments to avoid parser-specific duplicate-key behavior.
awk '$0 !~ "^[[:space:]]*custom_config_dir[[:space:]]*=" {print}' "/runtime-prepared/$RUNTIME_BASE" > /runtime-prepared/base.tmp
printf '\ncustom_config_dir = %s\n' /var/lib/doris/runtime-config >> /runtime-prepared/base.tmp
mv /runtime-prepared/base.tmp "/runtime-prepared/$RUNTIME_BASE"
