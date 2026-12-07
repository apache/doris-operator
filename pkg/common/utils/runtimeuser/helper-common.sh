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

# /proc/<pid>/stat starts with PID and a parenthesized comm, which may
# contain spaces or parentheses. starttime is field 20 after that prefix.
process_start_time() {
 local stat
 stat=$(cat "${1:-/proc}/$2/stat") || return 1
 [[ "$stat" == *") "* ]] || return 1
 awk '{if (NF >= 20 && $20 ~ /^[0-9]+$/) print $20; else exit 1}' <<< "${stat##*) }"
}

# The final assignment, including an empty one, is the effective value.
be_setting() {
 awk -v key="$2" '
  $0 ~ "^[[:space:]]*" key "[[:space:]]*=" {
   value = $0
   sub(/^[^=]*=[[:space:]]*/, "", value)
   sub(/[[:space:]]+$/, "", value)
  }
  END {print value}
 ' "$1"
}
