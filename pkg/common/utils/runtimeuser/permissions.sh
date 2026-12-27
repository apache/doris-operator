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

repair_volume() {
 local dir=$1 device entry_device owner group mode kind links entry
 local -a owners=() dirs=() files=()
 [[ -d "$dir" && ! -L "$dir" ]] || { echo "Invalid migration directory: $dir" >&2; return 1; }
 device=$(stat -c %d -- "$dir")
 echo "Preparing ownership for $dir ($uid:$gid)"
 # GNU find still visits foreign mount points with -xdev. Filter their
 # device numbers and batch operations without following symbolic links.
 find -P "$dir" -xdev ! -type l -printf '%D\0%U\0%G\0%m\0%y\0%n\0%p\0' | {
  while IFS= read -r -d '' entry_device &&
        IFS= read -r -d '' owner &&
        IFS= read -r -d '' group &&
        IFS= read -r -d '' mode &&
        IFS= read -r -d '' kind &&
        IFS= read -r -d '' links &&
        IFS= read -r -d '' entry; do
   [[ "$entry_device" == "$device" ]] || continue
   if [[ "$kind" == f && "$links" -gt 1 &&
         ( "$owner" != "$uid" || "$group" != "$gid" || $((8#$mode & 0600)) -ne 384 ) ]]; then
    echo "Review hard-linked path before changing ownership: $entry" >&2
    exit 1
   fi
   if [[ "$owner" != "$uid" || "$group" != "$gid" ]]; then owners+=("$entry"); fi
   if [[ "$kind" == d && $((8#$mode & 0700)) -ne 448 ]]; then dirs+=("$entry"); fi
   if [[ "$kind" == f && $((8#$mode & 0600)) -ne 384 ]]; then files+=("$entry"); fi

   if (( ${#owners[@]} >= 64 )); then chown --no-dereference "$uid:$gid" -- "${owners[@]}"; owners=(); fi
   if (( ${#dirs[@]} >= 64 )); then chmod u+rwx -- "${dirs[@]}"; dirs=(); fi
   if (( ${#files[@]} >= 64 )); then chmod u+rw -- "${files[@]}"; files=(); fi
  done
  if (( ${#owners[@]} )); then chown --no-dereference "$uid:$gid" -- "${owners[@]}"; fi
  if (( ${#dirs[@]} )); then chmod u+rwx -- "${dirs[@]}"; fi
  if (( ${#files[@]} )); then chmod u+rw -- "${files[@]}"; fi
 }
}

mode=$1; shift
case "$mode" in
 repair-planned)
  uid=$1; gid=$2; expected=$3; plan=$4; shift 4
  ordinal=${DORIS_MIGRATION_POD##*-}
  [[ "$ordinal" =~ ^[0-9]+$ ]] || { echo "Missing StatefulSet Pod ordinal" >&2; exit 1; }
  planned=" "
  exec 3<"$plan"
  read -r attempt <&3
  [[ "$attempt" == "$expected" ]] || { echo "PVC repair plan changed before initialization" >&2; exit 1; }
  while read -r planned_ordinal volume claim_uid <&3; do
   [[ "$planned_ordinal" == "$ordinal" ]] || continue
   [[ -n "$claim_uid" ]] || { echo "PVC repair plan has no claim UID for $volume" >&2; exit 1; }
   found=false
   for ((i = 1; i <= $#; i += 2)); do
    [[ "${!i}" == "$volume" ]] || continue
    next=$((i + 1))
    repair_volume "${!next}"
    planned+="$volume "
    found=true
    break
   done
   [[ "$found" == true ]] || { echo "Planned PVC volume is missing: $volume" >&2; exit 1; }
  done
  # The plan does not list a new volume. Its directory belongs to root on some
  # storage. If this change fails, the permission check says so.
  for ((i = 1; i <= $#; i += 2)); do
   next=$((i + 1))
   if [[ "$planned" != *" ${!i} "* && -z "$(find -P "${!next}" -mindepth 1 -maxdepth 1 ! -name lost+found -print -quit)" ]]; then
    echo "Preparing the empty volume ${!next} ($uid:$gid)"
    chown "$uid:$gid" -- "${!next}" || true
   fi
  done
  ;;
 verify|verify-deep)
  probe=
  cleanup() {
   if [[ -n "$probe" ]]; then
    if [[ -e "$probe/a" ]]; then unlink "$probe/a"; fi
    if [[ -e "$probe/b" ]]; then unlink "$probe/b"; fi
    rmdir "$probe"
   fi
  }
  trap cleanup EXIT
  # Files that the previous process wrote after a storage administrator
  # prepared the volume keep their old owner. The check fails until they are
  # prepared too, and runs again with each restart of this init container.
  retry="Grant this user access to every file and directory on the volume; the check then passes on its next restart."
  for dir in "$@"; do
   if [[ ! -d "$dir" || -L "$dir" || ! -r "$dir" || ! -w "$dir" || ! -x "$dir" ]]; then
    echo "$(id) cannot use the volume directory $dir ($(stat -c 'owner %u:%g, mode %a' -- "$dir" 2>/dev/null || echo missing)). $retry" >&2
    exit 1
   fi
   if [[ "$mode" == verify-deep ]]; then
    # Doris does not use lost+found, which a new file system gives to root.
    bad=$(find -P "$dir" -xdev -path "$dir/lost+found" -prune -o \
     \( -type d \( ! -readable -o ! -writable -o ! -executable \) -o -type f ! -readable \) \
     -printf '%p (owner %U:%G, mode %m, modified %TY-%Tm-%Td %TH:%TM)' -quit)
    if [[ -n "$bad" ]]; then
     echo "$(id) cannot use $bad on $dir. Files written after the volume was prepared, for example by the previous Pod, are a common cause. $retry" >&2
     exit 1
    fi
   else
    # The volume directory can be open to every user, but the directories that
    # FE (bdb and image) or BE (data and meta) made in it can belong to another.
    for pair in "bdb image" "data meta"; do
     read -r one two <<< "$pair"
     [[ -d "$dir/$one" && -d "$dir/$two" ]] || continue
     for entry in "$dir/$one" "$dir/$two"; do
      if [[ ! -r "$entry" || ! -w "$entry" || ! -x "$entry" ]]; then
       echo "$(id) cannot use $entry ($(stat -c 'owner %u:%g, mode %a' -- "$entry")). $retry" >&2
       exit 1
      fi
     done
    done
   fi
   probe=$(mktemp -d "$dir/.doris-permission-check.XXXXXXXX")
   touch "$probe/a"
   mv "$probe/a" "$probe/b"
   cleanup
   probe=
  done
  ;;
 *)
  echo "Unsupported PVC permission action: $mode" >&2
  exit 1
  ;;
esac
