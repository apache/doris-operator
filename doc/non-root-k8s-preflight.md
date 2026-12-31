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

[Install `dorisctl`](dorisctl_usage.md#install) from the Operator release you intend to install. Preflight runs before the Doris cluster exists and uses the local Kubernetes configuration.

```bash
dorisctl preflight -f cluster.yaml --operator-namespace doris-operator --interactive
dorisctl preflight -f cluster.yaml --operator-namespace doris-operator --probe
```

For Helm, render the final manifests with the installation values first and pass those manifests to `-f`. Use `--context` and `--namespace` to select the target explicitly. A file must contain exactly one `DorisCluster` or `DorisDisaggregatedCluster`. It can also contain ConfigMaps from the chart. Create the target namespace and install the matching Operator and CRDs before running preflight.

## Choose how to prepare BE nodes

- `systemInitMode: Operator` uses a privileged `default-init` with UID and GID 0. It raises low `vm.max_map_count` values and disables active swap that it can reach. BE still checks node settings and its own file-descriptor limit.
- `systemInitMode: NodePrepared` uses nodes configured by the administrator and keeps BE's startup checks enabled. For all eligible nodes, set `vm.max_map_count` to at least 2000000, disable swap and give the BE container a numeric soft file-descriptor limit of at least 60000 for the 4.1.5 startup script.
- Omitting `systemInitMode` selects `NodePrepared` for a new component when the main container resolves to a non-root identity: a nonzero UID from the security context or the image, or `runAsNonRoot: true`. Root identities use `default-init`. When the image supplies the UID, run Preflight with `--probe` so it can resolve the identity.
- An existing component that has `default-init` keeps it while `systemInitMode` is omitted, also when you move it from a root to a non-root image. Its nodes can depend on this privileged step, and the Operator sees only the current settings of a node, not whether they survive a reboot. When a component moves to a non-root identity and keeps the step, the Operator records a `DefaultInitKept` Warning event. To remove the step, make `vm.max_map_count` and the disabled swap permanent on every node, for example in `/etc/sysctl.d` and `/etc/fstab`, and set `systemInitMode: NodePrepared`. Set it together with the new image to restart the Pods only once. `--probe` also reads only the current values, so a node that `default-init` has prepared passes. Check the files on the node.
- Omitting `systemInitMode` and setting `skipDefaultSystemInit: true` retains the historical behavior. The Operator removes `default-init` and injects `SKIP_CHECK_ULIMIT=true`. The legacy flag conflicts with either explicit mode. Because the BE then starts without checking `vm.max_map_count`, swap or its file-descriptor limit, `--probe` reports a node below these values as ADVICE instead of BLOCKED. The BE can still fail or slow down under load on such a node.
- `default-init` prints the values it finds and the changes it makes. When it cannot raise `vm.max_map_count` or turn swap off from the container, it fails with a message that names the setting to prepare on the node, and the end of its log stays in the Pod status as the termination message.
- A custom `systemInitialization` keeps running its command in a privileged init container named `init`. That container has no identity of its own: it runs as the Pod's user, or as the user of its image when the Pod sets none. With a non-root image the command therefore runs as a non-root user, and commands that need root, such as `sysctl`, fail or are ignored. When the Pod runs as a non-root user, the Operator records a `SystemInitializationNonRoot` Warning event and Preflight reports ADVICE. Neither notices when only the main container is set to root through `containerSecurityContext` and the image's user is not root. Use `systemInitMode` for `vm.max_map_count` and swap, and prepare other node settings in advance.

**Upgrade note for initialization images.** The built-in node setup and custom
`systemInitialization` commands now default to the component image, including
private registries and digests. Integrated clusters inherit the component pull
policy. Disaggregated clusters keep `IfNotPresent`. An explicit `initImage`
applies to both steps with `IfNotPresent`. Extra `initContainers` keep their
own images.

An existing component moves to this default with its next image change, so the
Operator upgrade does not restart its Pods. Until then it runs the image that
the earlier release chose: `selectdb/alpine:latest`, or the BE image on BE and
compute groups since 25.5.3. A command that relies on Alpine tools such as
`apk`, on its paths or on its default user can fail after the move. Name a
compatible, pinned `initImage` for it before you change the component image.
The Operator records an `InitImageChangePending` Warning event for a command
that still runs in the old default, and Preflight reports it. Setting or
removing `initImage` takes effect at once and restarts the Pods.

`initImage: selectdb/alpine:latest` means the default on the BE of an integrated
cluster and on all components of a disaggregated cluster. Earlier releases ran
the BE image in spite of it, or wrote it into the custom resource themselves.
Write `docker.io/selectdb/alpine:latest` to run a command there in that image.

A `systemInitialization` without a command does not start the component server
as an init. An empty block has no effect, and an `initImage` from the repository
of the component image only sets the image of `default-init`. An image from
another repository runs its own entrypoint. Check that the image is available on
every node and provides the required tools and privileges. A failing init blocks
startup until you fix the command or restore a compatible image.

Configure `securityContext` and `containerSecurityContext` on the Doris main containers. Set the Pod's `fsGroup` to match the Doris group on storage that supports it. `enableWorkloadGroup` on BE, CN, or a compute group requests Workload Group CPU control, and the resolved identity selects how the Operator provides it. A root main container runs privileged, as in earlier releases. A non-root main container stays unprivileged, and the Operator adds the privileged `doris-cgroup-helper` sidecar, which needs Kubernetes 1.29 or later. See [Non-root images, privileged CPU helper, and existing volumes](non-root-runtime.md) for the helper requirements and PVC permission migration.

The integrated chart exposes these settings under `feSpec`, `beSpec`, and
`cnSpec`. The disaggregated chart uses `msSpec`, `feSpec`, and
`computeSpec`. Set per-group overrides, such as `enableWorkloadGroup`, under
`computeGroupOverrides.<uniqueId>`. Migration and security-context objects
replace those objects for that group. The optional top-level
`runtimeConfigPersistence` value passes through to the cluster spec.

### Budget for the built-in initializer

A namespace quota can reject an entire Pod if even one initializer lacks a
required request or limit. To set the budget for `default-init`, upgrade the
Operator and both CRDs, then set this optional field on `spec.beSpec`,
`spec.cnSpec`, or the relevant `spec.computeGroups[]` entry.

```yaml
defaultSystemInitResources:
  requests: {cpu: 100m, memory: 64Mi}
  limits: {cpu: 500m, memory: 128Mi}
```

Choose values that fit your cluster policies. In Helm use the same field on
`beSpec`, `cnSpec`, or `computeSpec`. A compute group inherits the budget
unless `computeGroupOverrides.<name>.defaultSystemInitResources` replaces it.
An empty override clears the inherited budget.

The field only affects an existing initialization step. It never enables the
step on prepared nodes. Omitting it keeps the previous behavior. Removing a
configured budget clears it and may cause a rollout. Check each other init
container separately, including `systemInitialization.requests` and
`systemInitialization.limits` for the privileged custom command. Run preflight
to check admission of the rendered Pod against namespace policy.

## Interpret the output

Preflight dry-runs the CR and renders the StatefulSet templates through the
same builder as the Operator. It resolves the component UID/GID, node mode,
startup checks, Workload Group helper, and volume migration policy before
dry-running the representative Pods. The initializers, identity sources,
PVC UIDs, ordinals, and available progress are included in JSON output.
The reads and dry-run admission use the CLI user's Kubernetes permissions.
Confirm the deployed Operator and its service account separately if
namespace policies differ.

The dry-run of the CR uses strict field validation, as `kubectl apply` does
by default, so a field that the installed CRD does not declare is BLOCKED
instead of being dropped. Helm does not upgrade CRDs: upgrade them before
you use the fields of a newer Operator release.

Use `--probe` when the image supplies the UID/GID. The CLI uses disposable
Pods for identity and node settings. With an explicit UID/GID, `--probe` also
checks that the image's work directories that no volume replaces, such as
`conf` and `log`, are writable by that identity; an image built for another
`DORIS_UID`/`DORIS_GID` fails this check. It preserves CPU and memory requests
and limits on probes. For dynamically provisioned filesystem probes, it
uses a disposable PVC on a StorageClass with reclaim policy `Delete` and
checks a write, remount, and append. Storage-specific claim annotations
require separate evidence. Timeout or cancellation triggers cleanup of the
original temporary Pod or PVC. The report identifies cleanup failures.

The probes of different components, nodes, volumes, and dependencies run in
parallel, with at most `--probe-concurrency` probe Pods (4 by default), and
as many disposable claims, at the same time; the report keeps its order.
Each probe Pod keeps the CPU and memory requests of its component. A probe
Pod or claim that a ResourceQuota rejects while other probe Pods or claims
of the run exist waits for them and tries again. `--timeout` bounds each
probe from the time it gets a free slot, including such a wait. A probe Pod
that the scheduler reports as unschedulable for a quarter of that time, for
example because every node is cordoned, ends early with PENDING and the
scheduler's reason; while a node runs another probe Pod of the run, the
probe keeps waiting for it. Raise `--timeout` when a node autoscaler needs
longer to add a node, and lower `--probe-concurrency` when the nodes cannot
fit several probe Pods.

Each run creates a ConfigMap named `doris-preflight-<id>` that owns its
probe Pods and claims, and deletes it at the end, so that a policy that
rejects Pods without an owner admits the probes. Deleting a leftover
`doris-preflight-` ConfigMap also removes what an interrupted run left
behind. When the CLI user may not create ConfigMaps, the probes run without
an owner, and an ADVICE says so. The representative Pod of each admission
dry-run names the same controller as the real Pods: the StatefulSet, or the
cluster before the StatefulSet exists.

A rejected request names its cause when the API server reports it in a known
form: the Pod Security level and the controls that a Pod violates, the
ResourceQuota and the resources that it limits, the permission that the CLI
user lacks, or the admission webhook or ValidatingAdmissionPolicy that
denied it. The details, which can quote Pod fields, amounts, or a webhook's
own text, are left out. Where Pod Security enforces `restricted`, the image
identity probe needs Pod-level `runAsNonRoot: true` or an explicit UID/GID,
and a root image cannot run at all. An identity probe that Pod Security
rejects, or that the kubelet does not start because of `runAsNonRoot`, is
BLOCKED: the Operator's own probe fails the same way. To migrate from a root
image in such a namespace, declare the previous identity in
`volumePermissionMigration.source` with mode `VerifyOnly`.

Disaggregated network probes check FoundationDB coordinators and, with
`--storage-endpoint`, an object store's TCP endpoint. Check application
credentials, NetworkPolicies, and Storage Vault read/write separately.

When `enableWorkloadGroup` adds the helper to a non-root component, Preflight
reports it and lists the node requirements. API admission checks the
helper's native sidecar and Pod security. `--probe` checks Linux cgroup v2
and the CPU controller on every eligible node and blocks nodes that lack
them. Only the helper can verify the containerd systemd scope when it
starts.

`PASS` records verified evidence, `BLOCKED` reports a confirmed issue,
and `PENDING` identifies missing evidence. For an existing cluster, a
`cluster status` advice repeats a `Reconciled=False` or a
`VolumePermissionMigration=True` condition that the Operator reports, and
names a Pod whose user cannot use the files on its PVCs. See
[Status conditions](non-root-runtime.md#status-conditions). `-o json` emits
structured results. An unknown Operator release, unresolved image identity,
or unverified existing PVC contents can leave a check pending. Preflight
reads the Operator release from the image tag, also when the image is
pinned as `name:tag@sha256:...`; a reference with only a digest leaves the
release unknown. Use `--require-verified` to return a nonzero exit status
for pending results as well as blockers.

## Existing clusters

Run Preflight before you upgrade the Operator. Use the
[`dorisctl`](dorisctl_usage.md#install) of the release that you will install, and
check the current resource of each cluster:

```bash
kubectl -n doris get doriscluster <name> -o yaml > cluster.yaml
dorisctl preflight -f cluster.yaml --operator-namespace doris-operator
```

Without `--probe`, this creates nothing in the cluster. A component that the new
Operator would not update is BLOCKED, for example because its
[volumes followed another configuration file](operation/persistent_volume.md#volumes-that-followed-another-configuration-file),
because the cluster resource
[does not describe its volumes](operation/persistent_volume.md#volumes-that-differ-from-the-cluster-resource)
or because it needs a setting that it
[cannot read](operation/persistent_volume.md#lines-that-the-operator-cannot-read).

For an existing cluster, Preflight previews the manifest with the
annotations that the cluster keeps after the apply. The Operator records
its choice for the FE heap in the `doris.apache.org/fe-heap-policy`
annotation. When the manifest omits it, Preflight keeps the live value and
reports it as ADVICE. It does not keep a value that `kubectl apply`,
server-side apply or Helm set earlier, because applying a manifest without
that value removes it. A value in the manifest always wins.

Inventory the PVCs and their mount paths before upgrading. Verify existing files with the new process UID/GID, including FE logs and metadata, and arrange a storage-side permission migration when `fsGroup` cannot provide access. Preflight uses disposable claims and reports the manual check for existing data. Keep the same PVCs across the rollout and verify old data and new writes.

When switching an existing BE to `systemInitMode: NodePrepared` or the historical skip flag, confirm the StatefulSet template has removed `default-init` before checking the replacement Pod. Upgrade the Operator first if it still uses the old StatefulSet merge behavior.

## Standalone CLI archives

Each release has these archives attached. To test a candidate, run
`make release-cli VERSION=<version>` from its Git checkout. It builds Linux and
macOS archives for amd64 and arm64 and writes SHA-512 checksums under
`bin/release-cli`. Each archive includes `dorisctl`, `LICENSE`, and `NOTICE`.
Verify the checksum, then run `dorisctl --version` to compare the CLI version and
Git commit with the candidate you are testing.
