#!/usr/bin/env bash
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

# Starts the nodes again after sleep.sh or after the guard of up.sh.
# shellcheck source=lib.sh
. "$(dirname "$0")/lib.sh"

say "## node group system"
eksctl scale nodegroup --cluster "$CLUSTER_NAME" --name system --nodes 2 --nodes-min 0
until_ok 600 "nodes in system" nodes_ready system 2
for d in karpenter aws-load-balancer-controller coredns; do kubectl -n kube-system rollout status "deployment/$d" --timeout=300s; done

say "## node group doris"
eksctl scale nodegroup --cluster "$CLUSTER_NAME" --name doris --nodes 3 --nodes-min 0
# The guard changes the scaling group and not the node group, so the command above may see nothing to do.
aws autoscaling set-desired-capacity --auto-scaling-group-name "$(scaling_group doris)" --desired-capacity 3
until_ok 600 "nodes in doris" nodes_ready doris 3

say "## node pools"
# shellcheck disable=SC2034
read -r _ CLUSTER_SG <<< "$(network)"
render node-pools.yaml > "$work/node-pools.yaml"
kubectl apply --server-side --force-conflicts -f "$work/node-pools.yaml"
