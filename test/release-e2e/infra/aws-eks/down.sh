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

# Deletes everything that up.sh and the tests have created, and then looks for leftovers. It takes about 20 minutes.
# The order matters: the controllers in the cluster first have to delete their load balancers, volumes and nodes.
# shellcheck source=lib.sh
. "$(dirname "$0")/lib.sh"

say "## objects of the tests"
if kubectl get crd applications.argoproj.io > /dev/null 2>&1; then kubectl -n argocd delete applications.argoproj.io --all --timeout=2m; fi
kubectl delete validatingadmissionpolicybinding,validatingadmissionpolicy -l doris-rt=release-e2e --ignore-not-found
for kind in dorisclusters.doris.selectdb.com dorisdisaggregatedclusters.disaggregated.cluster.doris.com foundationdbclusters.apps.foundationdb.org; do
  if kubectl get crd "$kind" > /dev/null 2>&1; then kubectl delete "$kind" -A --all --timeout=10m; fi
done
for ns in $(kubectl get namespaces -o name | grep -E '^namespace/(rt-|fdb-system$|doris$|argocd$|monitoring$)'); do kubectl delete "$ns" --timeout=10m; done
no_load_balancers() { local out; out=$(kubectl get services -A -o jsonpath='{.items[?(@.spec.type=="LoadBalancer")].metadata.name}') && [ -z "$out" ]; }
no_volumes() { local out; out=$(kubectl get persistentvolumes -o name) && [ -z "$out" ]; }
until_ok 300 "load balancers are gone" no_load_balancers
until_ok 300 "volumes are gone" no_volumes

say "## nodes of Karpenter"
kubectl delete nodepools.karpenter.sh --all --timeout=10m
kubectl delete ec2nodeclasses.karpenter.k8s.aws --all --timeout=5m

say "## file system and endpoint"
read -r vpc _ <<< "$(network)"
id=$(file_system)
if [ -n "$id" ]; then
  for target in $(aws efs describe-mount-targets --file-system-id "$id" --query 'MountTargets[].MountTargetId' --output text); do aws efs delete-mount-target --mount-target-id "$target"; done
  no_targets() { [ "$(aws efs describe-file-systems --file-system-id "$id" --query 'FileSystems[0].NumberOfMountTargets' --output text)" = 0 ]; }
  until_ok 300 "mount targets are gone" no_targets
  aws efs delete-file-system --file-system-id "$id"
fi
for endpoint in $(aws ec2 describe-vpc-endpoints --filters "Name=vpc-id,Values=$vpc" --query 'VpcEndpoints[].VpcEndpointId' --output text); do aws ec2 delete-vpc-endpoints --vpc-endpoint-ids "$endpoint"; done

say "## cluster"
eksctl delete cluster --name "$CLUSTER_NAME" --wait --disable-nodegroup-eviction

say "## roles, policies, repositories, secrets and the bucket"
aws cloudformation delete-stack --stack-name "$STACK"
aws cloudformation wait stack-delete-complete --stack-name "$STACK"
aws iam delete-policy --policy-arn "arn:aws:iam::$ACCOUNT_ID:policy/$CLUSTER_NAME-lbc" || true
for r in $(aws ecr describe-repositories --query "repositories[?starts_with(repositoryName,'$CLUSTER_NAME/')].repositoryName" --output text); do aws ecr delete-repository --repository-name "$r" --force > /dev/null; done
for s in $(aws secretsmanager list-secrets --filters "Key=name,Values=$CLUSTER_NAME/" --query 'SecretList[].ARN' --output text); do aws secretsmanager delete-secret --secret-id "$s" --force-delete-without-recovery > /dev/null; done
for t in $(aws fis list-experiment-templates --query "experimentTemplates[?tags.\"doris-rt\"=='$TAG_VALUE'].id" --output text); do aws fis delete-experiment-template --id "$t" > /dev/null; done
if aws iam get-role --role-name "$CLUSTER_NAME-fis" > /dev/null 2>&1; then
  aws iam detach-role-policy --role-name "$CLUSTER_NAME-fis" --policy-arn arn:aws:iam::aws:policy/service-role/AWSFaultInjectionSimulatorEC2Access
  aws iam delete-role --role-name "$CLUSTER_NAME-fis"
fi
aws s3 rb "s3://$S3_BUCKET" --force > /dev/null

exec "$here/audit-leak.sh"
