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
unset field digest

fail() {
    echo "$1" >&2
    exit 1
}

# Read once, including whitespace and shell metacharacters. A successful read
# with an empty delimiter means there was a NUL, not an ordinary end of file.
read_field() {
    local file="/root-credentials/$1"
    [[ -f "$file" && -r "$file" ]] || fail "Missing or unreadable $1 file"
    field=
    if IFS= read -r -d '' field < "$file"; then
        fail "Invalid $1 file"
    fi
    # Accept one optional LF or CRLF terminator without trimming spaces.
    if [[ "$field" == *$'\n' ]]; then
        field=${field%$'\n'}
        field=${field%$'\r'}
    fi
    [[ "$field" == *[![:space:]]* && "$field" != *$'\r'* && "$field" != *$'\n'* ]] || fail "Invalid $1 file"
}

read_field username
[[ "$field" == root ]] || fail 'Expected root in username file'

# Select by filename. A literal password can itself look like a Doris hash.
# Count broken projection symlinks as present so a bad hash never falls back.
present() {
    [[ -e "/root-credentials/$1" || -L "/root-credentials/$1" ]]
}
if present passwordHash; then
    if present password; then
        fail 'Provide only one of passwordHash and password'
    fi
    read_field passwordHash
    [[ "$field" =~ ^[*][0-9a-fA-F]{40}$ ]] || fail 'Invalid passwordHash file'
    digest=$(builtin printf '%s' "${field:1}" | tr 'a-f' 'A-F')
else
    present password || fail 'Missing passwordHash or password file'
    read_field password
    # Only the shell builtin sees the value. Pass raw bytes, including the first
    # SHA-1 digest, through pipes, never via a process argument or environment.
    digest=$(builtin printf '%s' "$field" | openssl dgst -sha1 -binary | openssl dgst -sha1 -binary |
        od -An -v -tx1 | tr -d ' \n' | tr 'a-f' 'A-F')
fi
unset field
[[ "$digest" =~ ^[0-9A-F]{40}$ ]] || fail 'Cannot compute initial root password hash'

image=/opt/apache-doris/fe/conf
output=/root-prepared
conf="$output/fe.conf"
# A retried init container can see an earlier attempt's emptyDir contents.
rm -f "$conf" "$output/fe_custom.conf"
if [[ -d /root-source ]]; then
    cp -RLf /root-source/. "$output/"
fi
if [[ ! -f "$conf" ]]; then
    cp "$image/fe.conf" "$conf"
fi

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
custom=$(check_config "$conf")
case "$custom" in
    ''|"\${DORIS_HOME}/conf"|"$image")
        overrides="$output/fe_custom.conf"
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
# cannot consume it. mktemp keeps the hash private even for a 0644 source.
tmp=$(mktemp "$output/.fe.conf.XXXXXXXX")
printf 'initial_root_password = *%s\n' "$digest" > "$tmp"
cat "$conf" >> "$tmp"
mv -f "$tmp" "$conf"
