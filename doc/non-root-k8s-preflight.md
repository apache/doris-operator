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

- `systemInitMode: Operator` uses a privileged `default-init` with UID and GID 0. It raises low `vm.max_map_count` values and disables active swap that it can reach. BE still checks node settings and its own file-descriptor limit.
- `systemInitMode: NodePrepared` uses nodes configured by the administrator and keeps BE's startup checks enabled. For all eligible nodes, set `vm.max_map_count` to at least 2000000, disable swap and give the BE container a numeric soft file-descriptor limit of at least 60000 for the 4.1.5 startup script.
- Omitting `systemInitMode` selects `NodePrepared` when the security context sets a nonzero UID or requires `runAsNonRoot: true`. The legacy default init applies to root and unspecified identities. Set the mode explicitly to choose a policy when the image supplies the UID.
- Omitting `systemInitMode` and setting `skipDefaultSystemInit: true` retains the historical behavior. The Operator removes `default-init` and injects `SKIP_CHECK_ULIMIT=true`. The legacy flag conflicts with either explicit mode.

Configure `securityContext` and `containerSecurityContext` on the Doris main containers. Set the Pod's `fsGroup` to match the Doris group on storage that supports it. Set `enableWorkloadGroup: false` for a non-privileged BE main container using the current cgroup implementation.

The integrated chart reads the security contexts from `feSpec` and `beSpec` and the initialization flags from `beSpec` and `cnSpec`. The disaggregated chart uses `msSpec`, `feSpec` and `computeSpec`. The flags in `computeSpec` apply to every rendered compute group. In a direct `DorisDisaggregatedCluster` manifest, configure the flags per `spec.computeGroups[]` entry.

## Interpret the output

The default check asks the API server to dry-run the cluster object and representative Pod templates. It does not persist resources. The API permissions and policy exceptions are evaluated for the requesting identity. The Operator release and the real workloads should be checked if controller-created Pods use different policies.

With `--probe`, temporary Pods read node settings and verify the image UID/GID. Fresh dynamic filesystem PVCs from StorageClasses with reclaim policy `Delete` are tested by writing, mounting the same disposable claim on another temporary Pod, and appending. The request size is at most 1 GiB. This can be subject to a provisioner's minimum volume size. The command cleans up its own Pods and PVCs. For a disaggregated cluster, it tests FoundationDB coordinator TCP reachability and can test an object-storage endpoint supplied via `--storage-endpoint`. These network probes use temporary Pod labels. Verify application credentials, NetworkPolicies and Storage Vault read/write permissions separately.

`PASS` records a verified check, `BLOCKED` reports a confirmed issue with the selected configuration, and `PENDING` identifies a check that needs live evidence or administrator input. `-o json` emits structured findings. A blocked check returns a nonzero exit code. Use `--require-verified` in automation to also stop on pending checks.

## Existing clusters

Inventory the PVCs and their mount paths before upgrading. Verify existing files with the new process UID/GID, including FE logs and metadata, and arrange a storage-side permission migration when `fsGroup` cannot provide access. Preflight uses disposable claims and reports the manual check for existing data. Keep the same PVCs across the rollout and verify old data and new writes.

When switching an existing BE to `systemInitMode: NodePrepared` or the historical skip flag, confirm the StatefulSet template has removed `default-init` before checking the replacement Pod. Upgrade the Operator first if it still uses the old StatefulSet merge behavior.


## Standalone CLI archives

Run `make release-cli VERSION=<version>` from the candidate Git checkout.
It builds Linux and macOS archives for amd64 and arm64 and writes SHA-512
checksums under `bin/release-cli`. Each archive includes `dorisctl`,
`LICENSE`, and `NOTICE`. Verify the checksum, then run `dorisctl --version`
to compare the CLI version and Git commit with the candidate you are testing.
