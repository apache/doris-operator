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
fail() {
    echo "Missing or invalid management credential file: $1" >&2
    exit 1
}

# The Doris entrypoints use command substitution and shell words. Allow
# one final LF and reject whitespace that would change either argument.
check_field() {
    local LC_ALL=C file="/etc/basic_auth/$1" field
    [[ -f "$file" && -r "$file" ]] || fail "$1"
    if IFS= read -r -d '' field < "$file"; then
        fail "$1"  # embedded NUL
    fi
    field=${field%$'\n'}
    [[ -n "$field" && "$field" != *[[:space:]]* ]] || fail "$1"
    if [[ "$1" == username && ( "$field" == [Aa][Dd][Mm][Ii][Nn] || "$field" == *:* ) ]]; then
        fail username
    fi
}

[[ ! -e /etc/basic_auth/passwordHash && ! -L /etc/basic_auth/passwordHash ]] || fail passwordHash
check_field username
check_field password
exec "$@"
