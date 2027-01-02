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

# Stops all nodes, for example over night. Volumes, load balancers and the control plane stay, about 0.26 USD per hour.
# wake.sh starts the nodes again.
# shellcheck source=lib.sh
. "$(dirname "$0")/lib.sh"

say "## Pods that only run tests, and disruption budgets"
# A node that stops waits up to 15 minutes for a budget that does not allow it.
kubectl delete pod -A -l app=load --wait=false
for ns in $(kubectl get namespaces -o name | sed -n 's#^namespace/\(rt-.*\)#\1#p'); do kubectl -n "$ns" delete poddisruptionbudgets --all; done

say "## nodes of Karpenter: no new ones, and the present ones go"
for pool in $(kubectl get nodepools.karpenter.sh -o name); do kubectl patch "$pool" --type merge -p '{"spec":{"limits":{"cpu":"0"}}}'; done
kubectl delete nodeclaims.karpenter.sh --all --timeout=10m

# An error also prints nothing, so look at the result of the command too.
no_attachments() { local out; out=$(kubectl get volumeattachments -o name) && [ -z "$out" ]; }
cordoned() { local out; out=$(kubectl get nodes -l doris-rt/pool=system --field-selector 'spec.unschedulable!=true' -o name) && [ -z "$out" ]; }

# Karpenter, the load balancer controller and the EBS driver run in the group system, so it goes last.
for group in doris system; do
  say "## node group $group"
  eksctl scale nodegroup --cluster "$CLUSTER_NAME" --name $group --nodes 0 --nodes-min 0
  if [ $group = system ]; then
    # CoreDNS, Karpenter and others have two Pods and a budget that lets only one of them go.
    # The first one finds no other node, so EKS would wait 15 minutes for the second one.
    until_ok 300 "volumes are detached" no_attachments
    until_ok 180 "nodes take no new Pods" cordoned
    kubectl -n kube-system get pods -o json |
      jq -r '.items[] | select(.spec.nodeName != null and (.metadata.ownerReferences[0].kind // "") != "DaemonSet") | .metadata.name' |
      xargs -r kubectl -n kube-system delete pod --wait=false --ignore-not-found
  fi
  until_ok 1200 "no nodes in $group" nodes_gone $group
done

say "## machines that still cost money, should be none"
aws ec2 describe-instances --filters "Name=tag:aws:eks:cluster-name,Values=$CLUSTER_NAME" Name=instance-state-name,Values=pending,running,stopping --query 'Reservations[].Instances[].[InstanceId,InstanceType,State.Name]' --output text
