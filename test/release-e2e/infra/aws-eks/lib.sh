# shellcheck shell=bash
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

# Settings and functions that the scripts in this directory share.
# The settings come from config/release.env, see config/cloud.aws.env.example.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=/dev/null
. "${ENV_FILE:-$here/../../config/release.env}"
for name in AWS_REGION CLUSTER_NAME S3_BUCKET KUBECONFIG; do
  [ -n "${!name:-}" ] || { echo "Set $name, see config/cloud.aws.env.example." >&2; exit 1; }
done
export AWS_PAGER='' AWS_DEFAULT_REGION=$AWS_REGION KUBECONFIG
KUBERNETES_VERSION=${KUBERNETES_VERSION:-1.36}
KARPENTER_VERSION=${KARPENTER_VERSION:-1.16.0}
LBC_VERSION=${LBC_VERSION:-3.8.0}
# Everything gets the tag doris-rt with this value, and audit-leak.sh looks for it.
TAG_VALUE=${TAG_VALUE:-$CLUSTER_NAME}
TAG="Key=doris-rt,Value=$TAG_VALUE"
STACK=Karpenter-$CLUSTER_NAME
REPOSITORIES='doris foundationdb'
# Namespaces of tests that keep data in the bucket. Their service account doris-s3 gets the role for it. Those that end
# with -a and -b are for two parts of the group ddc at the same time, see SEPARATE_NAMESPACES in the README.
S3_NAMESPACES='rt-e2e-ddc rt-e2e-ddc-a rt-e2e-ddc-b rt-e2e-elastic rt-e2e-up-ddc rt-e2e-chaos-ddc rt-e2e-mixed-ddc'
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# One call before all others: when the login has to be renewed, AWS refuses many calls at the same time.
ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text)
REGISTRY=$ACCOUNT_ID.dkr.ecr.$AWS_REGION.amazonaws.com

say() { echo "[$(date +%T)] $*"; }

# until_ok <seconds> <what> <command...>: tries every 5 seconds, reports every minute, and fails at the end.
until_ok() {
  local start=$SECONDS limit=$1 what=$2 out next=60
  shift 2
  until out=$("$@" 2>&1); do
    if [ $((SECONDS - start)) -ge "$limit" ]; then
      say "gave up after $((SECONDS - start)) s: $what. $(tail -3 <<< "$out")" >&2
      return 1
    fi
    [ $((SECONDS - start)) -lt $next ] || { say "still waiting: $what"; next=$((next + 60)); }
    sleep 5
  done
  say "$what: $((SECONDS - start)) s"
}

# render <file>: fills in the variables, and fails if one of them has no value.
render() {
  local v list=''
  for v in $(grep -oE '\$\{[A-Z_0-9]+\}' "$here/$1" | tr -d '${}' | sort -u); do
    [ -n "${!v:-}" ] || { echo "$1 needs a value for $v" >&2; return 1; }
    export "${v?}"
    list="$list \$$v"
  done
  envsubst "$list" < "$here/$1"
}

# The VPC and the security group of the cluster, its file system, and what AWS calls a node group.
network() { aws eks describe-cluster --name "$CLUSTER_NAME" --query 'cluster.resourcesVpcConfig.[vpcId,clusterSecurityGroupId]' --output text; }
file_system() { aws efs describe-file-systems --query "FileSystems[?Name=='$CLUSTER_NAME'].FileSystemId" --output text; }
scaling_group() { aws eks describe-nodegroup --cluster-name "$CLUSTER_NAME" --nodegroup-name "$1" --query 'nodegroup.resources.autoScalingGroups[0].name' --output text; }

nodes_gone() { local out; out=$(kubectl get nodes -l "doris-rt/pool=$1" -o name) && [ -z "$out" ]; }
nodes_ready() { [ "$(kubectl get nodes -l "doris-rt/pool=$1" --no-headers | grep -c ' Ready')" -ge "$2" ]; }
