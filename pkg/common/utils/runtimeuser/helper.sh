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

fail() {
 echo "$*" >&2
 exit 1
}

container_scope() {
 local rel=$1 pod_uid=${POD_UID//-/_}
 local parent=${rel%/*} scope=${rel##*/}
 [[ "$scope" =~ ^cri-containerd-[0-9a-f]{64}\.scope$ ]] || return 1
 case "$parent" in
  "/kubepods.slice/kubepods-pod$pod_uid.slice" | \
  "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod$pod_uid.slice" | \
  "/kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod$pod_uid.slice") return 0 ;;
  *) return 1 ;;
 esac
}

container_cpu_cores() {
 local affinity=$1 directory=$2 root=$3
 local first last range quota period quota_cores
 local cores=0
 local -a ranges
 [[ "$affinity" =~ ^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$ ]] || return 1
 IFS=, read -r -a ranges <<< "$affinity"
 for range in "${ranges[@]}"; do
  first=${range%-*}
  last=${range#*-}
  (( 10#$first <= 10#$last )) || return 1
  cores=$((cores + 10#$last - 10#$first + 1))
 done
 # A parent (including a Pod slice) can apply a tighter CPU quota than the
 # container's own cpu.max. Ceil fractional capacity for Doris's integer setting.
 while [[ "$directory" != "$root" ]]; do
  if [[ -f "$directory/cpu.max" ]]; then
   read -r quota period < "$directory/cpu.max" || return 1
   if [[ "$quota" != max ]]; then
    [[ "$quota" =~ ^[1-9][0-9]*$ && "$period" =~ ^[1-9][0-9]*$ ]] || return 1
    quota_cores=$((quota / period + (quota % period != 0)))
    if (( quota_cores < cores )); then cores=$quota_cores; fi
   fi
  fi
  directory=${directory%/*}
 done
 (( cores > 0 )) || return 1
 printf '%s\n' "$cores"
}

read_request() {
 # The directory and the file type are controlled by root. Bound the data
 # read from the file, since the main container controls its contents.
 local request
 IFS= read -r -n 48 request < "$1" || return 1
 [[ "$request" =~ ^[1-9][0-9]{0,9}:[0-9]{1,20}$ ]] || return 1
 printf '%s\n' "$request"
}

process_cgroup() {
 awk -F: '$1 == "0" && $2 == "" {print $3}' "/proc/$1/cgroup"
}

validate_limits() {
 local cg=$1 file uid mode type
 type=$(cat "$cg/cgroup.type") || return 1
 [[ "$type" == domain || "$type" == 'domain threaded' ]] || return 1
 for file in cpu.max memory.max; do
  read -r uid mode < <(stat -Lc '%u %a' "$cg/$file") || return 1
  [[ "$uid" == 0 && "$mode" =~ ^[0-7]+$ ]] || return 1
  (( (8#$mode & 0022) == 0 )) || return 1
 done
}

cleanup() {
 local target
 unlink "$control/ready" 2>/dev/null || true
 for target in query cgroup.subtree_control cgroup.procs cgroup.type; do
  if mountpoint -q "$control/cgroup/$target"; then
   umount "$control/cgroup/$target" || return 1
  fi
 done
}

publish() {
 printf '%s\n' "$2" > "$control/$1.tmp"
 mv -fT "$control/$1.tmp" "$control/$1"
}

readonly control=/doris-helper host=/host-cgroup

run_helper() {
 local request start pid live_start self rel cg mount_id process_mount uid gid
 local last='' cores affinity dead_since=0
 [[ "$POD_UID" =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ &&
    "$TARGET_UID" =~ ^[1-9][0-9]*$ && "$TARGET_GID" =~ ^[0-9]+$ ]] ||
  fail 'HelperConfigInvalid: invalid Pod UID or runtime identity'
 chown 0:0 "$control"
 chmod 0755 "$control"
 unlink "$control/initialized" 2>/dev/null || true
 trap 'cleanup || true; unlink "$control/initialized" 2>/dev/null || true' EXIT
 trap 'exit 0' TERM INT
 cleanup || fail 'HelperMountFailed: cannot remove stale mounts'
 [[ -f "$host/cgroup.controllers" ]] || fail 'HelperPlatformUnsupported: Linux cgroup v2 is required'
 self=$(process_cgroup "$$")
 container_scope "$self" || fail "HelperPlatformUnsupported: expected a containerd systemd scope in this Pod; got '$self'"
 grep -qw cpu "$host/cgroup.controllers" || fail 'HelperPlatformUnsupported: cgroup v2 CPU controller is unavailable'

 # Preserve the request across helper restarts. The main can truncate and
 # write this regular file, but cannot replace it or create new entries.
 mkdir -p "$control/request" "$control/cgroup"
 chown 0:0 "$control/request"
 chmod 0755 "$control/request"
 if [[ ! -e "$control/request/process" ]]; then
  touch "$control/request/process"
 fi
 [[ -f "$control/request/process" && ! -L "$control/request/process" ]] ||
  fail 'HelperConfigInvalid: invalid process request file'
 chown "0:$TARGET_GID" "$control/request/process"
 chmod 0660 "$control/request/process"
 mount_id=$(stat -Lc '%d:%i' "$control/request")
 live_start=$(process_start_time /proc "$$")
 publish initialized "$$:$live_start"

 while true; do
  if ! request=$(read_request "$control/request/process"); then
   request=''
  fi
  pid=${request%%:*}
  start=${request#*:}
  live_start=''
  if [[ -n "$pid" ]]; then
   live_start=$(process_start_time /proc "$pid" 2>/dev/null) || live_start=''
  fi
  if [[ -z "$start" || "$start" != "$live_start" ]]; then
   if [[ -n "$last" ]]; then
    cleanup || fail 'HelperMountFailed: cannot unmount the old process domain'
    last=''
    dead_since=$SECONDS
   fi
   if (( SECONDS - dead_since >= 120 )); then
    fail 'HelperHandshakeTimeout: no live main process registered; check kubelet sidecar support and main startup'
   fi
   sleep 1
   continue
  fi
  if [[ "$request" == "$last" ]]; then
   sleep 1
   continue
  fi
  # A container may disappear while being inspected. A request from a live
  # but different container is diagnosed separately from a vanished process.
  if ! process_mount=$(stat -Lc '%d:%i' "/proc/$pid/root/doris-helper/request" 2>/dev/null); then
   process_mount=''
  fi
  uid=$(awk '/^Uid:/ {print $3}' "/proc/$pid/status" 2>/dev/null) || uid=''
  gid=$(awk '/^Gid:/ {print $3}' "/proc/$pid/status" 2>/dev/null) || gid=''
  rel=$(process_cgroup "$pid" 2>/dev/null) || rel=''
  affinity=$(awk '/^Cpus_allowed_list:/ {print $2}' "/proc/$pid/status" 2>/dev/null) || affinity=''
  live_start=$(process_start_time /proc "$pid" 2>/dev/null) || live_start=''
  if [[ "$live_start" != "$start" ]]; then sleep 1; continue; fi
  [[ "$process_mount" == "$mount_id" && "$uid" == "$TARGET_UID" && "$gid" == "$TARGET_GID" && "$rel" != "$self" ]] ||
   fail 'HelperHandshakeRejected: process identity or control mount does not match the main container'
  container_scope "$rel" || fail "HelperPlatformUnsupported: main process has no supported containerd systemd scope; got '$rel'"
  cg="$host$rel"
  [[ -d "$cg" && "$(realpath "$cg")" == "$cg" ]] || fail 'HelperPlatformUnsupported: container cgroup is missing or is not canonical'
  validate_limits "$cg" || fail 'HelperPlatformUnsupported: the CPU or memory limit files are missing, writable, or outside a memory domain'
  grep -qw cpu "$cg/cgroup.controllers" || fail 'HelperPlatformUnsupported: the container CPU controller is not available'
  cores=$(container_cpu_cores "$affinity" "$cg" "$host") ||
   fail 'HelperPlatformUnsupported: cannot determine the container CPU capacity'
  cleanup || fail 'HelperMountFailed: cannot unmount the previous delegation'
  mkdir -p "$cg/doris" || fail 'HelperPlatformUnsupported: cannot create the threaded CPU subtree'
  if [[ "$(cat "$cg/doris/cgroup.type")" != threaded ]]; then
   echo threaded > "$cg/doris/cgroup.type" || fail 'HelperPlatformUnsupported: cannot enable a threaded CPU subtree'
  fi
  echo +cpu > "$cg/cgroup.subtree_control" || fail 'HelperPlatformUnsupported: cannot enable CPU delegation'
  # Keep the process at the memory-bearing domain. The query bind points at
  # that same domain, so Doris moves only worker threads into its children.
  chown "$TARGET_UID:$TARGET_GID" "$cg" "$cg/cgroup.procs" "$cg/cgroup.threads" "$cg/cgroup.subtree_control" ||
   fail 'HelperPlatformUnsupported: cannot delegate process and thread membership'
  live_start=$(process_start_time /proc "$pid" 2>/dev/null) || live_start=''
  if [[ "$live_start" != "$start" ]]; then sleep 1; continue; fi
  mkdir -p "$control/cgroup/query"
  for file in cgroup.type cgroup.procs cgroup.subtree_control; do
   touch "$control/cgroup/$file"
   mount --bind "$cg/$file" "$control/cgroup/$file" || fail "HelperMountFailed: unable to bind $file"
  done
  mount --bind "$cg" "$control/cgroup/query" || fail 'HelperMountFailed: unable to bind the query memory domain'
  publish ready "$request $cores"
  echo "Delegated $rel as query domain (cores=$cores, cpu.max=$(cat "$cg/cpu.max"), memory.max=$(cat "$cg/memory.max"))"
  last=$request
  sleep 1
 done
}

run_helper
