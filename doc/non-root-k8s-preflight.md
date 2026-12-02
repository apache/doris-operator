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

# Preflight checks for non-root Doris on Kubernetes

Run the preflight command from the Operator source or release you intend to install. It runs before the Doris cluster exists and uses the local Kubernetes configuration.

```bash
go install ./cmd/dorisctl
dorisctl preflight -f cluster.yaml --operator-namespace doris-operator --interactive
dorisctl preflight -f cluster.yaml --operator-namespace doris-operator --probe
```

For Helm, render the final manifests with the installation values first and pass those manifests to `-f`. Use `--context` and `--namespace` to select the target explicitly. A file must contain exactly one `DorisCluster` or `DorisDisaggregatedCluster`. It can also contain ConfigMaps from the chart. Create the target namespace and install the matching Operator and CRDs before running preflight.

## Choose how to prepare BE nodes

- `skipDefaultSystemInit: false` is the default. The Operator's `default-init` runs as UID and GID 0 in a privileged init container. BE runs as the non-root image user and checks the actual node settings. This mode requires a namespace that permits privileged init containers.
- `skipDefaultSystemInit: true` removes `default-init` and sets `SKIP_CHECK_ULIMIT=true` for BE. Prepare all eligible BE nodes first. Set `vm.max_map_count` to at least 2000000, disable swap and arrange a BE container soft file-descriptor limit of at least 60000.

Configure `securityContext` and `containerSecurityContext` on the Doris main containers. Set the Pod's `fsGroup` to match the Doris group on storage that supports it. Set `enableWorkloadGroup: false` for a non-privileged BE main container using the current cgroup implementation.

The integrated chart reads the security contexts from `feSpec` and `beSpec` and the initialization flags from `beSpec`. The disaggregated chart uses `msSpec`, `feSpec` and `computeSpec`. The flags in `computeSpec` apply to every rendered compute group. In a direct `DorisDisaggregatedCluster` manifest, configure the flags per `spec.computeGroups[]` entry.

## Interpret the output

The default check asks the API server to dry-run the cluster object and representative Pod templates. It does not persist resources. The API permissions and policy exceptions are evaluated for the requesting identity. The Operator release and the real workloads should be checked if controller-created Pods use different policies.

With `--probe`, temporary Pods read node settings and verify the image UID/GID. Fresh dynamic filesystem PVCs from StorageClasses with reclaim policy `Delete` are tested by writing, mounting the same disposable claim on another temporary Pod, and appending. The request size is at most 1 GiB. This can be subject to a provisioner's minimum volume size. The command cleans up its own Pods and PVCs. For a disaggregated cluster, it tests FoundationDB coordinator TCP reachability and can test an object-storage endpoint supplied via `--storage-endpoint`. These network probes use temporary Pod labels. Verify application credentials, NetworkPolicies and Storage Vault read/write permissions separately.

`PASS` records a verified check, `BLOCKED` reports a confirmed issue with the selected configuration, and `PENDING` identifies a check that needs live evidence or administrator input. `-o json` emits structured findings. A blocked check returns a nonzero exit code. Use `--require-verified` in automation to also stop on pending checks.

## Existing clusters

Inventory the PVCs and their mount paths before upgrading. Verify existing files with the new process UID/GID, including FE logs and metadata, and arrange a storage-side permission migration when `fsGroup` cannot provide access. Preflight uses disposable claims and reports the manual check for existing data. Keep the same PVCs across the rollout and verify old data and new writes.

When switching an existing BE to `skipDefaultSystemInit: true`, confirm the StatefulSet template no longer contains `default-init` before checking the replacement Pod. Upgrade the Operator first if it still uses the old StatefulSet merge behavior.
