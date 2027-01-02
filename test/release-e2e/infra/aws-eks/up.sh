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

# Creates an EKS cluster for the release tests. It takes about 30 minutes, and costs about 1.70 USD per hour until
# sleep.sh or down.sh. Every step can run again and leaves alone what exists.
#   up.sh              all steps
#   up.sh <step>...    some of them: check base cluster guard components verify images
# The step guard stops the nodes of the databases after GUARD_HOURS hours (10), in case nobody does it.
# shellcheck source=lib.sh
. "$(dirname "$0")/lib.sh"

# Does the account have what the tests need?
check() {
  local tool quota
  for tool in eksctl helm kubectl envsubst; do command -v $tool > /dev/null || { echo "Install $tool." >&2; return 1; }; done
  say "Kubernetes $KUBERNETES_VERSION: $(aws eks describe-cluster-versions --query "clusterVersions[?clusterVersion=='$KUBERNETES_VERSION'].[versionStatus,endOfStandardSupportDate]" --output text)"
  quota=$(aws service-quotas get-service-quota --service-code ec2 --quota-code L-1216C47A --query Quota.Value --output text)
  # An upgrade of the node group adds up to six nodes for a while.
  awk -v quota="$quota" 'BEGIN {exit !(quota >= 96)}' || { echo "On-demand instances: the account has $quota vCPUs, the tests need 96." >&2; return 1; }
  say "on-demand instances: $quota vCPUs"
}

# What exists outside the cluster: roles, policies, repositories and the bucket.
base() {
  local r
  say "roles and queue of Karpenter"
  aws iam get-role --role-name AWSServiceRoleForEC2Spot > /dev/null 2>&1 || aws iam create-service-linked-role --aws-service-name spot.amazonaws.com > /dev/null
  curl -fsSL "https://raw.githubusercontent.com/aws/karpenter-provider-aws/v$KARPENTER_VERSION/website/content/en/preview/getting-started/getting-started-with-karpenter/cloudformation.yaml" -o "$work/karpenter.yaml"
  aws cloudformation deploy --stack-name "$STACK" --template-file "$work/karpenter.yaml" --capabilities CAPABILITY_NAMED_IAM --parameter-overrides "ClusterName=$CLUSTER_NAME" --tags "doris-rt=$TAG_VALUE" --no-fail-on-empty-changeset
  say "policy of the load balancer controller"
  curl -fsSL "https://raw.githubusercontent.com/kubernetes-sigs/aws-load-balancer-controller/v$LBC_VERSION/docs/install/iam_policy.json" -o "$work/lbc.json"
  aws iam get-policy --policy-arn "arn:aws:iam::$ACCOUNT_ID:policy/$CLUSTER_NAME-lbc" > /dev/null 2>&1 || aws iam create-policy --policy-name "$CLUSTER_NAME-lbc" --policy-document "file://$work/lbc.json" --tags "$TAG" > /dev/null
  say "role of the fault injection service, which takes back a Spot machine for the group chaos"
  aws iam get-role --role-name "$CLUSTER_NAME-fis" > /dev/null 2>&1 || aws iam create-role --role-name "$CLUSTER_NAME-fis" --tags "$TAG" --assume-role-policy-document '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"fis.amazonaws.com"},"Action":"sts:AssumeRole"}]}' > /dev/null
  aws iam attach-role-policy --role-name "$CLUSTER_NAME-fis" --policy-arn arn:aws:iam::aws:policy/service-role/AWSFaultInjectionSimulatorEC2Access
  say "image repositories"
  for r in $REPOSITORIES; do
    aws ecr describe-repositories --repository-names "$CLUSTER_NAME/$r" > /dev/null 2>&1 || aws ecr create-repository --repository-name "$CLUSTER_NAME/$r" --tags "$TAG" > /dev/null
  done
  say "bucket: private, and empty again after 14 days if nobody deletes it"
  if ! aws s3api head-bucket --bucket "$S3_BUCKET" > /dev/null 2>&1; then
    if [ "$AWS_REGION" = us-east-1 ]; then aws s3api create-bucket --bucket "$S3_BUCKET" > /dev/null
    else aws s3api create-bucket --bucket "$S3_BUCKET" --create-bucket-configuration "LocationConstraint=$AWS_REGION" > /dev/null; fi
  fi
  aws s3api put-public-access-block --bucket "$S3_BUCKET" --public-access-block-configuration BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true
  aws s3api put-bucket-tagging --bucket "$S3_BUCKET" --tagging "TagSet=[{$TAG}]"
  aws s3api put-bucket-lifecycle-configuration --bucket "$S3_BUCKET" --lifecycle-configuration '{"Rules":[{"ID":"safety-net","Status":"Enabled","Filter":{"Prefix":""},"Expiration":{"Days":14},"AbortIncompleteMultipartUpload":{"DaysAfterInitiation":1}}]}' > /dev/null
}

# Three availability zones that have all the instance types. EKS does not accept the three zones named here.
zones() {
  local no
  no=$(aws ec2 describe-availability-zones --query 'AvailabilityZones[?contains(`["use1-az3","usw1-az2","cac1-az3"]`, ZoneId)].ZoneName' --output text)
  aws ec2 describe-instance-type-offerings --location-type availability-zone --filters Name=instance-type,Values=m6i.large,m6i.xlarge,m6i.2xlarge,m7g.xlarge --query 'InstanceTypeOfferings[].Location' --output text |
    tr '\t' '\n' | sort | uniq -c | awk -v no=" $no " '$1 == 4 && !index(no, $2) && n++ < 3 {print $2}'
}

# EKS with two node groups, a way to S3 that does not go through the NAT gateway, and a shared file system.
cluster() {
  local vpc group id subnet
  if ! aws eks describe-cluster --name "$CLUSTER_NAME" > /dev/null 2>&1; then
    # shellcheck disable=SC2034
    read -r ZONE_1 ZONE_2 ZONE_3 <<< "$(zones | xargs)"
    ALLOWED_CIDR=${ALLOWED_CIDR:-$(curl -fsS --max-time 15 https://checkip.amazonaws.com)/32}
    NODE_RELEASE=${NODE_RELEASE:-$(aws ssm get-parameter --name "/aws/service/eks/optimized-ami/$KUBERNETES_VERSION/amazon-linux-2023/x86_64/standard/recommended/release_version" --query Parameter.Value --output text)}
    render cluster.yaml > "$work/cluster.yaml"
    eksctl create cluster -f "$work/cluster.yaml"
  fi
  [ -s "$KUBECONFIG" ] || aws eks update-kubeconfig --name "$CLUSTER_NAME" --kubeconfig "$KUBECONFIG" > /dev/null
  chmod 600 "$KUBECONFIG"
  read -r vpc group <<< "$(network)"
  say "gateway endpoint for S3"
  if [ -z "$(aws ec2 describe-vpc-endpoints --filters "Name=vpc-id,Values=$vpc" "Name=service-name,Values=com.amazonaws.$AWS_REGION.s3" --query 'VpcEndpoints[].VpcEndpointId' --output text)" ]; then
    # shellcheck disable=SC2046
    aws ec2 create-vpc-endpoint --vpc-id "$vpc" --vpc-endpoint-type Gateway --service-name "com.amazonaws.$AWS_REGION.s3" \
      --route-table-ids $(aws ec2 describe-route-tables --filters "Name=vpc-id,Values=$vpc" --query 'RouteTables[].RouteTableId' --output text) \
      --tag-specifications "ResourceType=vpc-endpoint,Tags=[{$TAG}]" --query VpcEndpoint.VpcEndpointId --output text
  fi
  say "file system"
  id=$(file_system)
  [ -n "$id" ] || id=$(aws efs create-file-system --encrypted --throughput-mode elastic --tags "$TAG" "Key=Name,Value=$CLUSTER_NAME" --query FileSystemId --output text)
  available() { [ "$(aws efs describe-file-systems --file-system-id "$id" --query 'FileSystems[0].LifeCycleState' --output text)" = available ]; }
  until_ok 180 "file system" available
  if [ -z "$(aws efs describe-mount-targets --file-system-id "$id" --query 'MountTargets[].MountTargetId' --output text)" ]; then
    for subnet in $(aws ec2 describe-subnets --filters "Name=vpc-id,Values=$vpc" "Name=tag:kubernetes.io/role/internal-elb,Values=1" --query 'Subnets[].SubnetId' --output text); do
      aws efs create-mount-target --file-system-id "$id" --subnet-id "$subnet" --security-groups "$group" --query MountTargetId --output text
    done
  fi
}

# Karpenter, the load balancer controller, storage classes, node pools, and who may use the bucket and the logins.
components() {
  local vpc ns
  # shellcheck disable=SC2034
  read -r vpc CLUSTER_SG <<< "$(network)"
  # shellcheck disable=SC2034
  EFS_ID=$(file_system)
  say "Karpenter $KARPENTER_VERSION"
  helm registry logout public.ecr.aws > /dev/null 2>&1 || true
  helm upgrade --install karpenter oci://public.ecr.aws/karpenter/karpenter --version "$KARPENTER_VERSION" -n kube-system --wait --timeout 5m \
    --set settings.clusterName="$CLUSTER_NAME" --set settings.interruptionQueue="$CLUSTER_NAME" --set settings.enableZonalShift=false --set-string nodeSelector.doris-rt/pool=system \
    --set controller.resources.requests.cpu=250m --set controller.resources.requests.memory=512Mi --set controller.resources.limits.cpu=1 --set controller.resources.limits.memory=1Gi
  # With a new certificate at every upgrade, nobody could create a Service until the Pods have read it.
  say "load balancer controller $LBC_VERSION"
  helm upgrade --install aws-load-balancer-controller aws-load-balancer-controller --repo https://aws.github.io/eks-charts --version "$LBC_VERSION" -n kube-system --wait --timeout 5m \
    --set clusterName="$CLUSTER_NAME" --set region="$AWS_REGION" --set vpcId="$vpc" --set serviceAccount.name=aws-load-balancer-controller --set-string nodeSelector.doris-rt/pool=system --set keepTLSSecret=true
  say "storage classes and node pools"
  render storage.yaml > "$work/storage.yaml"
  render node-pools.yaml > "$work/node-pools.yaml"
  kubectl apply --server-side -f "$work/storage.yaml" -f "$work/node-pools.yaml"
  until_ok 120 "node pools" kubectl wait nodepool --all --for=condition=Ready --timeout=5s
  say "access to the bucket"
  for ns in $S3_NAMESPACES; do give "$ns" doris-s3 doris-s3; done
  say "logins from Secrets Manager"
  give rt-e2e-secrets doris-secrets doris-secrets
  give doris doris-operator doris-secrets
  aws eks describe-addon --cluster-name "$CLUSTER_NAME" --addon-name aws-secrets-store-csi-driver-provider > /dev/null 2>&1 ||
    aws eks create-addon --cluster-name "$CLUSTER_NAME" --addon-name aws-secrets-store-csi-driver-provider --query addon.status --output text \
      --configuration-values '{"secrets-store-csi-driver":{"enableSecretRotation":true,"rotationPollInterval":"30s"}}'
  aws eks wait addon-active --cluster-name "$CLUSTER_NAME" --addon-name aws-secrets-store-csi-driver-provider
}

# give <namespace> <service account> <role>: lets Pods use a role of AWS, whose name begins with the one of the cluster.
give() {
  [ "$(aws eks list-pod-identity-associations --cluster-name "$CLUSTER_NAME" --namespace "$1" --service-account "$2" --query 'length(associations)' --output text)" != 0 ] ||
    aws eks create-pod-identity-association --cluster-name "$CLUSTER_NAME" --namespace "$1" --service-account "$2" --role-arn "arn:aws:iam::$ACCOUNT_ID:role/$CLUSTER_NAME-$3" --query association.namespace --output text
}

# Checks what the tests rely on. The databases of the tests have no password, so the last check matters most: a load
# balancer must stay internal unless its Service asks for something else.
verify() {
  local ns=rt-e2e-ddc account scheme
  kubectl create namespace "$ns"      # fails if a test uses it
  for account in doris-s3 no-role; do
    kubectl -n "$ns" create serviceaccount $account --dry-run=client -o yaml | kubectl apply -f -
    kubectl -n "$ns" run "bucket-$account" --image=public.ecr.aws/aws-cli/aws-cli:latest --restart=Never --overrides="{\"spec\":{\"serviceAccountName\":\"$account\"}}" \
      --command -- sh -c "date > /tmp/probe && aws s3 cp /tmp/probe s3://$S3_BUCKET/probe/$account && aws s3 rm s3://$S3_BUCKET/probe/$account"
  done
  kubectl -n "$ns" create service loadbalancer scheme --tcp=80:80
  separated() { [ "$(kubectl -n "$ns" get pods bucket-doris-s3 bucket-no-role -o jsonpath='{.items[*].status.phase}')" = "Succeeded Failed" ]; }
  until_ok 180 "only doris-s3 may use the bucket" separated
  kubectl -n "$ns" logs bucket-no-role --tail=2
  address() { kubectl -n "$ns" get service scheme -o jsonpath='{.status.loadBalancer.ingress[0].hostname}'; }
  balanced() { [ -n "$(address)" ]; }
  until_ok 180 "load balancer" balanced
  scheme=$(aws elbv2 describe-load-balancers --query "LoadBalancers[?DNSName=='$(address)'].Scheme" --output text)
  kubectl delete namespace "$ns" --timeout=5m
  say "a load balancer without annotations is $scheme"
  [ "$scheme" = internal ] || { echo "Do not run the tests here: their databases would be public." >&2; return 1; }
}

# Copies the published images inside the cluster, so that no test depends on the limits of Docker Hub.
# The images under test come from scripts/build-push.sh.
images() {
  local state
  kubectl create namespace rt-tools --dry-run=client -o yaml | kubectl apply -f -
  kubectl -n rt-tools create serviceaccount ecr-mirror --dry-run=client -o yaml | kubectl apply -f -
  kubectl -n rt-tools delete job mirror --ignore-not-found
  render images.yaml | kubectl apply -f -
  finished() {
    state=$(kubectl -n rt-tools get job mirror -o jsonpath='{.status.conditions[?(@.status=="True")].type}')
    [[ $state == *Complete* || $state == *Failed* ]]
  }
  until_ok 1200 "images" finished
  state=$(kubectl -n rt-tools get job mirror -o jsonpath='{.status.conditions[?(@.status=="True")].type}')
  [[ $state == *Complete* ]] || { kubectl -n rt-tools get pods -l job-name=mirror; return 1; }
}

# The group system keeps running: without Karpenter nobody would remove the nodes that it has added.
guard() {
  local at
  at=$(python3 -Ic 'import datetime, sys; print((datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(hours=float(sys.argv[1]))).strftime("%Y-%m-%dT%H:%M:%SZ"))' "${GUARD_HOURS:-10}")
  aws autoscaling put-scheduled-update-group-action --auto-scaling-group-name "$(scaling_group doris)" --scheduled-action-name rt-guard --start-time "$at" --desired-capacity 0
  say "the nodes of the databases stop at $at"
}

[ $# -gt 0 ] || set -- check base cluster guard components verify images
for step in "$@"; do
  case $step in check|base|cluster|components|verify|images|guard) say "## $step"; "$step" ;; *) sed -n '19,24p' "$0"; exit 1 ;; esac
done
