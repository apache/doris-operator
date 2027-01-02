<!--
Licensed to the Apache Software Foundation (ASF) under one
or more contributor license agreements.  See the NOTICE file
distributed with this work for additional information
regarding copyright ownership.  The ASF licenses this file
to you under the Apache License, Version 2.0 (the
"License"); you may not use this file except in compliance
with the License.  You may obtain a copy of the License at

  http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing,
software distributed under the License is distributed on an
"AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
KIND, either express or implied.  See the License for the
specific language governing permissions and limitations
under the License.
-->

# Release tests

These tests run a candidate of the Operator with real Doris clusters, on kind or on EKS. Run them before a release. The
unit tests and the envtest suites of the repository never start them, because every Go file has the build tag
`release_e2e`.

Each test has the number of its scenario in its name, such as `S3-04 grows a volume twice under load`, so one test can
be run by its number.

| Label | What it tests | Where it runs |
| :--- | :--- | :--- |
| `fast-smoke` | Install the Operator, create a cluster, add a BE, delete the cluster | kind, cloud; about 3 minutes |
| `install` | The image, the manifests and the chart of the candidate belong together | kind, cloud |
| `webhook` | The validation webhook rejects wrong clusters, also after its certificate was renewed, and accepts right ones; needs an Operator that Helm manages, or none. It uses the webhook if that is on already, and otherwise turns it on for the test and downloads cert-manager | kind, cloud; alone, unless the webhook is on already |
| `upgrade-manifest` | Upgrade an Operator that was installed from the YAML manifests, with annotations that the previous version left behind, go back, and change to Helm | kind, cloud; alone |
| `upgrade-chart` | Upgrade an Operator and clusters that were installed with the old Helm charts | kind, cloud; alone |
| `dcr` | Integrated storage: a wrong image, a change of the Doris version, larger volumes, adding and removing nodes, FE memory, zones, shared volumes, certificates, settings, and a node in debug mode | kind, cloud |
| `ddc` | Separate storage: shared data in S3, order of a change of the Doris version, a broken change, removing a compute group or a node, settings changed online, port of the meta service, address of FoundationDB | kind, cloud |
| `nonroot` | Doris without root: read-only nodes, the admission rules and the quota of a company, CPU limits of workload groups, changing the owner of a million files, a namespace that no longer allows root, amd64 together with arm64, nodes that nobody prepared | kind, cloud |
| `isolation` | An Operator that takes care of one namespace only, installed from `operator-sign-ns.yaml` | kind, cloud; alone |
| `csi` | Logins that Kubernetes never stores, from AWS Secrets Manager or from Vault: the first password of root, a wrong password, and a change of the account under load; needs an Operator that Helm manages | kind, cloud; alone |
| `public` | Clients on the Internet: queries and Stream Load through a public load balancer | cloud |
| `service` | What the cluster definition takes back: annotations and the load balancer of a Service, annotations of the Pods; internal load balancers only | kind, cloud |
| `elastic` | Autoscaling of a compute group and of CNs, a node that returns with another address, a CN that no node can take, a CN that Karpenter must not move, and metrics for Prometheus; needs metrics-server and downloads Prometheus | kind, cloud; the test with Karpenter only in a cloud |
| `gitops` | A cluster that Argo CD installs from the chart while the Operator scales it; needs metrics-server and downloads Argo CD | kind, cloud |
| `chaos` | A second Operator takes over from one that is deleted or crashes; draining and losing nodes, losing an availability zone and a Spot machine, upgrading the control plane and the node groups of EKS | partly on kind, cloud; alone |

Tests that need something that kind does not have are skipped there, and the report says why.

## Running the tests

You need Go, `kubectl` and `helm`, for the cloud also `aws` and `eksctl`. `KUBECONFIG` has to point to a cluster that is
used for nothing else: the tests install an Operator, and some of them replace it, delete its CRDs or take nodes away.

```bash
cp config/release.env.example config/release.env     # then change it; Git ignores this file
make unit                                            # checks the code of the tests, needs no cluster
make fast-smoke                                      # also installs the candidate, which the other groups need
make run LABEL=dcr                                   # the tests with a label
make run FOCUS=S5-04                                 # one test
make list                                            # all tests with their numbers
```

For EKS, add the settings of `config/cloud.aws.env.example` to `config/release.env`.

- Groups can run at the same time as long as none of them is marked with "alone". Each run has its own namespace for the
  SQL client, named after the run.
- To run parts of one group at the same time, set `SEPARATE_NAMESPACES=true` and a different `RUN` for each part, and
  select the tests with `FOCUS`. The namespaces of the clusters then end with the name of the run. On EKS, `ddc` can run
  in two parts named `a` and `b`, because the namespaces with these endings may use the bucket.
- Watch the memory on kind. `elastic` and `gitops` need about 6 GiB each, `dcr` and `ddc` 8 GiB each, the upgrades and `chaos` up to
  20 GiB, so run those alone.
  When the machine has none left, the kernel kills a BE, and a test reports a restart that is not the Operator's fault.
- The upgrades and `isolation` start with a cluster that has no Operator and no CRDs, and remove both at the end.
- The results are in `reports/<name>.xml` as JUnit. It also holds what the tests measured, such as the longest outage
  and how long each step took.
- When a test fails, `EVIDENCE_DIR` gets the states of the clusters, the events and the logs. `KEEP_FAILED=true` also
  keeps the namespaces. Delete them before the next run.
- The tests create their namespaces as `rt-e2e-<name>` and delete them.

## What a test checks

- During a change, a small program writes and reads in two loops and records every request. A test compares the
  longest outage with a limit, or demands that no request failed, and then checks that every confirmed row is there.
- A snapshot before and after a step shows which Pods, volumes and Services changed. An upgrade of the Operator must not
  change any of them.
- A checksum of a fixed table shows whether the data is the same as before.

## kind

- The BE of a workload group test needs a cgroup path that begins with `/kubepods.slice`. kind puts its Pods below
  `/kubelet.slice`, so set `cgroupRoot: /` in `/var/lib/kubelet/config.yaml` of every worker and restart the kubelet.
- `vm.max_map_count` has to be 2000000 and swap has to be off, and the workers need the label
  `doris-rt/pool=prepared`.
- `S5-08` lowers `vm.max_map_count` for a while. All nodes of kind share the kernel of the machine, so run no other test
  of `nonroot` at the same time.
- Autoscaling needs metrics-server with `--kubelet-insecure-tls`.
- On an arm64 machine, build an image of FoundationDB 7.1 for `OLD_FDB_IMAGE`, because the official one exists only for
  amd64.
- Volumes of kind stay on their node and cannot grow.
- `chaos` needs three workers, because three FEs need three machines, and takes them away one after another. Keep its own
  client, its loads, FoundationDB and the object store on the control plane:
  `kubectl label node <cluster>-control-plane doris-rt/pool=client`, `CLIENT_POOL=client`, and load the images on all nodes.
- `csi` starts Vault and installs the Secrets Store CSI driver if there is none. A driver that is already there needs
  `enableSecretRotation=true`.

## EKS

`infra/aws-eks/` holds scripts for a cluster that is made for these tests: three nodes with 8 vCPUs for the databases,
Karpenter for the nodes that some tests need for a while, the AWS load balancer controller, EBS, EFS and a bucket. They
read `config/release.env` and need `aws`, `eksctl`, `helm`, `kubectl` and `envsubst`.

| Script | What it does |
| :--- | :--- |
| `up.sh` | Creates everything in about 30 minutes. Each of its steps can run again. It costs about 1.70 USD per hour |
| `sleep.sh`, `wake.sh` | Stop and start the nodes. Volumes and load balancers stay, for about 0.26 USD per hour |
| `down.sh` | Deletes everything and runs `audit-leak.sh` |
| `audit-leak.sh` | Lists what still exists. Run it again on the next day |

- `scripts/build-push.sh` builds the candidate and pushes it to the registry that `DORIS_REPOSITORY` names.
- The registry needs the `-ubi9` images of Doris for amd64 and arm64, because `S5-07` starts them on both. The other
  images may have amd64 only.
- `infra/aws-eks/node-pools.yaml` also shows how to prepare nodes for `systemInitMode: NodePrepared`. Two things are easy
  to get wrong: on Amazon Linux 2023, a file such as `/etc/sysctl.d/99-doris.conf` with `sysctl --system` changes nothing,
  and Bottlerocket for Kubernetes 1.35 and later has swap on. The comments there say what works.
- Load balancers of the tests are internal. A cluster without a password must never get a public one. Only the
  group `public` opens one for some minutes: its cluster has passwords for all accounts, and only the address of the NAT
  gateway may connect.
- `csi` keeps its logins in Secrets Manager as `<cluster>/rt-e2e-secrets/<name>` and deletes them at the end.
  `infra/aws-eks/down.sh` deletes what is left of them.
- The databases reach the bucket through EKS Pod Identity. The namespaces that may do so are in `infra/aws-eks/lib.sh`.
  With `SEPARATE_NAMESPACES=true` their names get a suffix, so the compute group of `elastic`, and parts of `ddc` with
  other names than `a` and `b`, fail unless you add the new names there.
- A token of EKS ends with the login that it was made with, after `aws login` within 15 minutes, although it claims to be
  valid longer. The API server then refuses one request. The tests send it again with a new token and say so in the output.
- `aws login` lasts 12 hours from the moment the password was typed in the browser. Check that this is longer than the run.
- The tests repeat a request that did not reach the API server, for about a minute and a half. A longer break of the
  network, or a download that takes all of the bandwidth, can still fail a test that has run for half an hour.
- The files of a deleted cluster stay in the bucket, under the name of its namespace. `infra/aws-eks/down.sh` deletes them
  with the bucket. If you keep the bucket, run `aws s3 rm --recursive s3://<bucket>/<namespace>/`.
- After `GUARD_HOURS` hours (10) the nodes of the databases stop by themselves.
- The image of the candidate has to print the commit in `OPERATOR_COMMIT`, so a test cannot run an older build by
  mistake.

## Adding a test

Put the scenario in the file of its group and begin the name with its number. Use the helpers in `framework/`. Wait for
a state with `Eventually`, never with a fixed sleep. Limit a test with `NodeTimeout`: `SpecTimeout` also counts the
preparation of the group when the test is the first one that runs. After a BE was replaced, call `WaitCalm` before a
step that must not fail a request. Write measured values to the report with `AddReportEntry`. Do not
write accounts, registries or passwords into the code.
