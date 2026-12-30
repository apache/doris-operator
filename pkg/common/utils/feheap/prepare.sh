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

# Sets the heap in the JVM options of fe.conf for one JDK. Everything else in the line stays
# as it is, such as other flags, shell expressions, quotes or a comment.
set_heap() {
    local options="^[[:space:]]*$1[[:space:]]*=" heap="$2"
    if ! grep -Eq "$options" fe.conf; then
        # The user has only other settings. Not every image has options for this JDK.
        grep -E "$options" /opt/apache-doris/fe/conf/fe.conf >> fe.conf || return 0
    elif [[ "$keep_user_options" == true && -f /var/lib/doris/config-source/fe.conf ]]; then
        return
    fi
    sed -E "/$options/{
        s/=[[:space:]]*[\"']?/&@heap@ /
        s/[[:space:]]-(Xm[sx]|XX:(Initial|Max)(RAMPercentage|HeapSize)=)[^[:space:]\"']*//g
        s/@heap@/$heap/
    }" fe.conf > fe.conf.new
    mv fe.conf.new fe.conf
}
