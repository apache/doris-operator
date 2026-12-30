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

set +x
set -euo pipefail
export LC_ALL=C
umask 077

fail() {
    echo "$1" >&2
    exit 1
}

image=/opt/apache-doris/fe/conf
# Recheck the actual files. The image may supply defaults, or a ConfigMap
# may have changed since reconciliation. FE loads custom overrides last.
check_config() {
    # Java Properties also accepts CR-only line endings.
    tr '\r' '\n' < "$1" | awk '
        /^[[:space:]]*[#!]/ { next }
        /^[[:space:]]*initial_root_password([[:space:]:=]|$)/ { exit 1 }
        # Do not guess how Java Properties will decode escaped or split keys.
        /^[[:space:]]*[^[:space:]:=]*\\/ { exit 1 }
        /^[[:space:]]*custom_config_dir[[:space:]:=]/ {
            sub(/^[[:space:]]*custom_config_dir[[:space:]]*[:=]?[[:space:]]*/, "")
            sub(/[[:space:]]*$/, "")
            dir = $0
        }
        END { print dir }
    ' || fail 'Conflicting or unreadable FE configuration for initial_root_password'
}
custom=$(check_config fe.conf)
case "$custom" in
    ''|"\${DORIS_HOME}/conf"|"$image")
        overrides=fe_custom.conf
        [[ -e "$overrides" ]] || overrides="$image/fe_custom.conf"
        ;;
    /var/lib/doris/runtime-config)
        overrides="$custom/fe_custom.conf"
        [[ -f "$overrides" ]] || fail 'Cannot check persistent FE configuration'
        ;;
    *) fail 'Cannot check external custom_config_dir for initial_root_password' ;;
esac
if [[ -e "$overrides" ]]; then
    check_config "$overrides" >/dev/null
fi

# Prepend a complete property so a trailing continuation in the source
# cannot consume it. The umask keeps the hash private even for a 0644 source.
IFS= read -r digest < /var/lib/doris/initial-root-password/hash
{ printf 'initial_root_password = %s\n' "$digest"; cat fe.conf; } > fe.conf.new
mv -f fe.conf.new fe.conf
