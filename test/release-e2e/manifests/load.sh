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

# Sends requests until the Pod is deleted and prints one line for each:
#   start in ms <TAB> duration in ms <TAB> operation <TAB> exit code <TAB> output
# A write carries a number that grows, so that the writes that Doris confirmed
# can be compared with the table. OPERATIONS is a list separated by semicolons:
#   read <table>; write <table>; long <seconds>
: "${HOST:?}" "${OPERATIONS:?}"

request() { # operation, statement, limit in seconds
  local start end output code
  start=$(date +%s%3N)
  output=$(timeout "${3:-30}" mysql --connect-timeout=5 -h"$HOST" -P9030 -u"${MYSQL_USER:-root}" -N -B -e "$SESSION $2" 2>&1)
  code=$?
  end=$(date +%s%3N)
  printf '%s\t%s\t%s\t%s\t%s\n' "$start" "$((end - start))" "$1" "$code" "$(printf '%s' "$output" | tr '\t\n' '  ' | cut -c1-240)"
}

reads() {
  while :; do
    request read "SET enable_sql_cache=false; SELECT COUNT(*), SUM(k), GROUP_BIT_XOR(xxhash_64(v)) FROM $1;"
    sleep 0.5
  done
}

writes() {
  local number=$(($(date +%s) * 1000))
  while :; do
    number=$((number + 1))
    request write "INSERT INTO $1 VALUES ($number, now()); SELECT $number;"
    sleep 0.5
  done
}

long_queries() {
  while :; do
    request long "SELECT SLEEP($1);" 200
    sleep 0.2
  done
}

IFS=';' read -ra operations <<< "$OPERATIONS"
for entry in "${operations[@]}"; do
  read -r kind argument <<< "$entry"
  case $kind in
    read) reads "$argument" & ;;
    write) writes "$argument" & ;;
    long) long_queries "$argument" & ;;
    *) echo "unknown operation: $entry" >&2; exit 1 ;;
  esac
done
wait
