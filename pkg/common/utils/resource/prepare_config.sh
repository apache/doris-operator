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

source=/var/lib/doris/config-source
# The files of the last start are still here if the container starts again in its Pod.
find . -mindepth 1 -delete
# Through a link, Doris also sees a later change of the file, as in a mounted ConfigMap.
for file in "$source"/* "$source"/.[!.]*; do
    if [[ -e "$file" ]]; then
        ln -s "$file" .
    fi
done
rm -f "$component.conf"
if [[ -f "$source/$component.conf" ]]; then
    cat "$source/$component.conf" > "$component.conf"
    # The last line may have no end.
    echo >> "$component.conf"
else
    cat "/opt/apache-doris/$component/conf/$component.conf" > "$component.conf"
    if [[ "$component" == fe ]]; then
        # Some images add this line only to their own file. Without it, FE registers itself
        # by its IP, and cannot join again when its Pod is replaced.
        printf '\nenable_fqdn_mode = true\n' >> fe.conf
    fi
fi
