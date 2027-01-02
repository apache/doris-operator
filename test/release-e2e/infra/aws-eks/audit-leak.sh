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

# Looks for resources of the tests that still exist, and fails if there are any. Run it after down.sh, and again on the
# next day: some of them go only after a while. Without a cluster it only reads.
# shellcheck source=lib.sh
. "$(dirname "$0")/lib.sh"

count=0
# look <what> <command...>: runs in the background, since there are many.
look() {
  count=$((count + 1))
  echo "$1" > "$work/$count.what"
  shift
  { if "$@" > "$work/$count" 2> "$work/$count.err"; then echo 0; else echo 1; fi > "$work/$count.rc"; } &
}
n=$CLUSTER_NAME
mine="Name=tag:doris-rt,Values=$TAG_VALUE"
eksctl_tag="Name=tag:alpha.eksctl.io/cluster-name,Values=$n"
alive=Name=instance-state-name,Values=pending,running,stopping,stopped
look "EKS cluster" aws eks list-clusters --query "clusters[?@=='$n']" --output text
look "instances with our tag" aws ec2 describe-instances --filters "$mine" $alive --query 'Reservations[].Instances[].InstanceId' --output text
look "instances of the cluster" aws ec2 describe-instances --filters "Name=tag:kubernetes.io/cluster/$n,Values=owned" $alive --query 'Reservations[].Instances[].InstanceId' --output text
look "volumes with our tag" aws ec2 describe-volumes --filters "$mine" --query 'Volumes[].[VolumeId,State,Size]' --output text
look "volumes of the cluster" aws ec2 describe-volumes --filters "Name=tag:KubernetesCluster,Values=$n" --query 'Volumes[].[VolumeId,State,Size]' --output text
look "snapshots" aws ec2 describe-snapshots --owner-ids self --filters "$mine" --query 'Snapshots[].SnapshotId' --output text
look "VPC" aws ec2 describe-vpcs --filters "$eksctl_tag" --query 'Vpcs[].VpcId' --output text
look "NAT gateways" aws ec2 describe-nat-gateways --filter "$eksctl_tag" Name=state,Values=pending,available,deleting --query 'NatGateways[].NatGatewayId' --output text
look "Elastic IP addresses" aws ec2 describe-addresses --filters "$eksctl_tag" --query 'Addresses[].AllocationId' --output text
look "load balancers" aws resourcegroupstaggingapi get-resources --resource-type-filters elasticloadbalancing:loadbalancer elasticloadbalancing:targetgroup --tag-filters "Key=elbv2.k8s.aws/cluster,Values=$n" --query 'ResourceTagMappingList[].ResourceARN' --output text
look "launch templates" aws ec2 describe-launch-templates --filters "Name=tag:karpenter.k8s.aws/cluster,Values=$n" --query 'LaunchTemplates[].LaunchTemplateId' --output text
look "file systems" aws efs describe-file-systems --query "FileSystems[?Name=='$n'].FileSystemId" --output text
look "secrets" aws secretsmanager list-secrets --filters "Key=name,Values=$n/" --query 'SecretList[].Name' --output text
look "image repositories" aws ecr describe-repositories --query "repositories[?starts_with(repositoryName,'$n/')].repositoryName" --output text
look "bucket" aws s3api list-buckets --query "Buckets[?Name=='$S3_BUCKET'].Name" --output text
look "CloudFormation stacks" aws cloudformation list-stacks --query "StackSummaries[?contains(StackName,'$n') && StackStatus!='DELETE_COMPLETE'].[StackName,StackStatus]" --output text
look "IAM roles" aws iam list-roles --query "Roles[?contains(RoleName,'$n')].RoleName" --output text
look "IAM policies" aws iam list-policies --scope Local --query "Policies[?contains(PolicyName,'$n')].PolicyName" --output text
look "IAM users" aws iam list-users --query "Users[?contains(UserName,'$n')].UserName" --output text
look "instance profiles" aws iam list-instance-profiles --query "InstanceProfiles[?contains(InstanceProfileName,'$n')].InstanceProfileName" --output text
look "queues" aws sqs list-queues --queue-name-prefix "$n" --query QueueUrls --output text
look "log groups" aws logs describe-log-groups --log-group-name-prefix "/aws/eks/$n" --query 'logGroups[].logGroupName' --output text
look "FIS templates" aws fis list-experiment-templates --query "experimentTemplates[?tags.\"doris-rt\"=='$TAG_VALUE'].id" --output text
wait

left=0
for i in $(seq $count); do
  what=$(cat "$work/$i.what")
  if [ "$(cat "$work/$i.rc")" != 0 ]; then       # Not knowing is not the same as none.
    left=1
    echo "!! $what: cannot tell, $(tail -1 "$work/$i.err" | cut -c1-200)"
  elif found=$(grep -vE '^(None)?$' "$work/$i"); then
    left=1
    printf '!! %s:\n%s\n' "$what" "$found"
  else
    echo "ok no $what"
  fi
done
[ $left = 0 ] && say "nothing left" || { say "there are leftovers, see above"; exit 1; }
