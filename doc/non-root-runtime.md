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

# Non-root images, privileged CPU helper, and existing volumes

This guide covers runtime identities, PVC permission migration, and Workload
Group CPU control for non-root Doris images. For BE node initialization
(`systemInitMode`) and `dorisctl preflight`, see
[Preflight checks for non-root Doris on Kubernetes](non-root-k8s-preflight.md).

The image supplies the process identity. Explicit existing
`runAsUser`/`runAsGroup` settings take precedence over the image. Remove an
explicit UID 0 override when switching to the image's non-root identity.
`DorisCluster` and `DorisDisaggregatedCluster` change two settings:

- `volumePermissionMigration` on a component selects how its existing PVCs are
  prepared for a new identity. The default `Auto` repairs eligible dedicated
  PVCs only for a root-to-non-root change. Other UID/GID changes, such as one
  between two non-root images, are rejected rather than silently rewriting
  existing data. Declare them with `VerifyOnly` after preparing the storage.
- `enableWorkloadGroup` on BE, CN, or a compute group keeps its meaning,
  Workload Group CPU control, for both root and non-root images. A root
  container still runs privileged. A non-root container stays unprivileged,
  and the Operator adds the privileged CPU helper described below. CN gains
  the same field. The default is `false`.

## Installation and upgrade

| Transition | Required CR change | Operator behavior |
| --- | --- | --- |
| New non-root cluster | Create the normal CR | Resolve the image user; set fsGroup; check writable PVC mounts as that user. No privileged or root repair container. |
| Root image to root image | Change image references | Preserve the existing default initializer, explicit WG policy and runtime settings; no ownership migration. |
| Root image to non-root image | Change image references | Prepare dedicated existing PVC permissions before starting the target user. A component with `enableWorkloadGroup: true` replaces its privileged main container with the CPU helper. BE, CN and compute groups keep the privileged `default-init` until you [prepare the nodes](non-root-k8s-preflight.md#choose-how-to-prepare-be-nodes). |
| Non-root to non-root, same UID/GID | Change image references | Reuse permissions and check access; no repeated full-tree repair on subsequent image upgrades. |
| Non-root cluster created again on its earlier PVCs | Create the same CR | Check every file on the PVCs as the target user before Doris starts. See [PVCs from an earlier cluster or a scale-in](#pvcs-from-an-earlier-cluster-or-a-scale-in). |

Upgrade the Operator before changing the workload image. The existing
StatefulSet supplies the image, startup settings, and configured identity for
components whose runtime settings stay the same. This adoption path can use
running workloads whose old image can no longer be pulled. Neither the Operator
upgrade nor a scale-out changes the Pod template of these components, so their
running Pods stay. Normal changes to the Pod template still replace Pods.

Use immutable tags or digests. For images without a fully specified runtime
UID/GID, the Operator runs a short image-identity Pod, using the workload's pull
secrets, service account name, node selector, tolerations and node affinity. It
executes `id`, mounts no data or API token, drops all capabilities, and stores
the numeric user in its termination message. A probe Pod is named after the CR
generation and its probe settings, and is reused while they stay the same. A new
CR generation, such as a scale-out step of a pool, can therefore wait for a new
probe Pod before the Operator changes the workload. The Operator deletes the
probe Pods of earlier CR generations, such as a probe that could not pull its
image or could not be scheduled before the CR was corrected. Garbage collection
removes the others when the CR is deleted. The Operator service account needs
`create` and `delete` on Pods in addition to its existing read permissions, and
`create` and `patch` on Events to record migration and helper events in the
cluster namespace. For an upgrade, the previous identity comes from the recorded
runtime user, explicit settings, or a probe of the image digest observed on
existing Pods. A root-to-non-root migration that probes the target image keeps
the resolved digest for the rollout and its retries. Images scheduled on
multiple architectures must use the same UID/GID on each platform. Set an image
index digest or configure both numeric IDs for those workloads because the
kubelet may report a digest specific to the probe node's architecture.

In namespaces enforcing Restricted Pod Security, configure numeric UID/GID in the existing
container security context to avoid identity probes whose user is not yet known
to admission. Automatic root-owned volume repair still needs a policy exception
or storage administrator preparation.

Before the first rollout of a migration, the Operator dry-runs a Pod of the
new revision, including the Workload Group helper, with the API server. Like
the Pods of the StatefulSet, the dry-run Pod has the StatefulSet as its owner,
or the cluster before the StatefulSet exists, so policies that reject Pods
without an owner admit it. If
admission rejects it, for example the root repair init in a Restricted
namespace, the StatefulSet keeps its current template and every Pod keeps
running. The `Reconciled` condition and a Warning event with the reason
`VolumePermissionMigrationBlocked` quote the admission response. The Operator
records nothing for the rejected migration, so you can declare `VerifyOnly` or
restore the previous image without a rollback. If a later step stops the
rollout instead, the recorded migration stays until restoring the previous
image and configuration cancels it or a `VerifyOnly` declaration replaces it.

### Choose a PVC permission policy

Set `volumePermissionMigration` on `feSpec`, `beSpec`, or `cnSpec` in a
`DorisCluster`. For a disaggregated cluster, set it on `metaService`,
`feSpec`, or an individual `computeGroups` entry. Omit the field to use
`Auto`.

`Auto` repairs a PVC that is dedicated to one StatefulSet ordinal when its
files are from this component while it ran as root: a Pod uses the PVC, an
earlier migration recorded it, or the PVC was made for this cluster and a
scale-in left it. Until the next image change, it also prepares the new,
empty PVCs of a scale-out. The repair init uses UID 0 with `privileged: false`
and the `CHOWN`, `FOWNER`, and `DAC_OVERRIDE` capabilities. It works within
the eligible mounts, skips symbolic links and other filesystems, and stops
at hard links that would require changes. Shared and external volumes
receive permission checks. Read-only mounts are excluded from repair.

Use `VerifyOnly` when a storage administrator prepared the volumes or when
you need an explicit identity change or rollback. A change affecting
existing PVCs requires both numeric identities. For example, configure the
following on a BE adopting root-owned data prepared for UID and GID 10001.

```yaml
spec:
  beSpec:
    systemInitMode: NodePrepared
    volumePermissionMigration:
      mode: VerifyOnly
      source: {uid: 0, gid: 0}
      target: {uid: 10001, gid: 10001}
```

The verifier runs as the target user. It checks access to the actual
existing files and tests directory writes with a temporary file. The
Operator adds neither a repair init nor an automatic `fsGroup` in
`VerifyOnly`. Kubernetes or a CSI driver can still apply a configured
`fsGroup`. If your storage creates volumes that belong to root, configure an
`fsGroup` or prepare the new PVCs of a scale-out as well. Use a target and a
Pod template that pass namespace admission.

The Operator also adds no `fsGroup` to a component that mounts a PVC which you
created yourself, such as a shared one, because that would change the group of
all its files. Configure `fsGroup` if the other PVCs of this component need it.

On a running cluster, each old Pod keeps writing until it is replaced. A BE,
for example, keeps creating tablet directories, snapshots and cache files.
Files written after the preparation keep the old owner, and the check of the
new Pod fails on them. Prepare each volume after its old Pod stops, or prepare
the volumes in advance and prepare a volume again when the check of its new Pod
fails. Only one Pod can mount a `ReadWriteOncePod` volume, so prepare such a
volume on the storage side. The check runs again each time the init container
restarts, so the Pod starts once the files are prepared. Delete the Pod to
retry at once. The
`VolumePermissionMigration` condition names the Pod. The log and the
termination message of `check-volume-permissions` name the first path that the
target user cannot use, with its owner, mode and modification time.

Helm accepts the same object under the corresponding component values.
For disaggregated compute groups, set the common object under
`computeSpec.volumePermissionMigration`. The object under
`computeGroupOverrides.<uniqueId>.volumePermissionMigration` replaces that
group's entire declaration.

### Monitor or reverse a migration

The Operator stores progress in a ConfigMap named
`doris-volume-migration-<hash>` in the workload namespace. The
`progress.json` entry records the claim name, PVC UID, ordinal, migration
direction, phase, and verified Pod revision. A claim reaches `Verified`
after the permission init succeeds and a Pod on the target revision is
Ready. The repair instructions omit verified claims. While the repair of a
claim is armed, the `doris.apache.org/volume-migration-protection`
annotation and finalizer on the PVC prevent name reuse. The Operator removes
them once the claim is verified, or once the migration is canceled or
replaced, and at the latest when the PVC is deleted.

The `VolumePermissionMigration` condition in the cluster status counts the
verified claims of each migrating component. When a Pod of the migration
revision cannot start, for example because of `ImagePullBackOff` or a failed
permission check, the condition reason is `PodWaiting`, the message names the
Pod and the container, and the Operator records a
`VolumePermissionMigrationWaiting` Warning event. For a failed permission
check, the message also says how to resolve it. Once every claim at the
current ordinals is verified and no Pod waits, the condition turns `False`
with the reason `Verified`. The repair and check init containers stay in the
StatefulSet template until the next image change, but the migration no longer
holds back replica changes or elastic steps. See
[Status conditions](#status-conditions).

You can change the replica count in the same edit as the image, and at any
time during the migration. Change the mounts of PVCs before or after it.

An unchanged old Pod at each affected ordinal proves that the new
revision has not mounted those claims. In that case, restoring the
previous image and configuration cancels the migration. Once any old
Pod has been replaced or the state is unclear, use a reverse
`VerifyOnly` declaration after checking every PVC and preparing the
permissions for the old user. Stop a running repair before changing
its direction or mode. Keep the Operator and progress record during
rollback, and confirm the restored template before replacing any
failed Pod. Keep the same PVCs to preserve writes made after migration.

`fsGroup` support depends on the volume driver. Neither root nor a privileged
container can bypass NFS `root_squash`, server-side ACLs, read-only exports, or
admission policies. For a restricted export, the storage administrator must
prepare the actual exported Doris directories on the server for the target
numeric UID/GID (or equivalent ACLs), including existing files and parent
traversal permissions. Keep `root_squash`; the CPU helper does not solve
this. Policies prohibiting every UID-0 container also prohibit automatic
legacy ownership repair. Prepare storage externally in those environments.

### PVCs from an earlier cluster or a scale-in

A PVC [stays](operation/persistent_volume.md#when-a-pvc-is-deleted-and-when-it-stays)
after most scale-ins and after its cluster is deleted, so a new Pod can find files
that another user wrote. A non-root component in `Auto` mode uses such a PVC again as
follows:

| Origin of the PVC | What the Operator does |
| --- | --- |
| A scale-in before this cluster changed from root to this image | Changes the owner of the files before the new Pod starts. The other Pods keep running. |
| The same, but the image changed again in between | Checks the files, which still belong to root. The Pod starts if the storage supports `fsGroup`, because Kubernetes then gives this user access to them. Otherwise the check fails. |
| A scale-in after this cluster changed to this user | Uses the PVC as it is |
| An earlier cluster with the same name, or a PVC that you made | Checks the files. If the user can use them, the Pod starts. |

The Operator does not change the owner of files whose origin it does not know. If
the check fails, the Pod does not start, and the `VolumePermissionMigration`
condition names it with the reason `PodWaiting`. The log of
`check-volume-permissions` names the first file. Choose one of these:

- Give the user access to the files. The check runs again by itself.
- If you do not need the data, delete the PVCs of this Pod and then the Pod.
- If an image that runs as root wrote the files and no Pod of the component starts,
  set that image. Change to the non-root image when all Pods are ready. The Operator
  then changes the owner of the files.

In `VerifyOnly` mode, the Operator never changes the owner of files. If the PVCs of a
new cluster hold files, declare `source` and `target` as well.

## Status conditions

`status.conditions` of a `DorisCluster` or a `DorisDisaggregatedCluster`
reports what keeps the Operator from applying the desired state. The message
names each affected component by its field, such as `spec.beSpec` or
`spec.computeGroups[cg1]`.

| Condition | Status and reason | Meaning |
| --- | --- | --- |
| `Reconciled` | `True`, `Reconciled` | Every component reconciled without an error. The component statuses report whether the Pods are ready. |
| `Reconciled` | `False`, `ImageIdentityPending` | The image identity Pod has not finished, or the Pods of an existing workload have not reported their image yet. This is a normal step, and the Operator checks again within seconds. |
| `Reconciled` | `False`, `ImageIdentityBlocked` | The image identity Pod cannot finish: admission or quota rejects it, it cannot be scheduled, or its image cannot be pulled or started. The message names the probe Pod and quotes the scheduler's or the kubelet's reason. It is also used when the image of an existing workload cannot be identified for a migration. |
| `Reconciled` | `False`, `VolumePermissionMigrationBlocked` | The PVC permission migration rejects the requested change, or admission would reject the Pods of a new migration revision. |
| `Reconciled` | `False`, `WorkloadGroupHelperBlocked` | The CPU helper cannot be added, or admission rejects or changes it. |
| `Reconciled` | `False`, `InvalidConfiguration` | The Operator rejects a field or an annotation of the CR, such as an invalid `doris.apache.org/fe-heap-policy`. |
| `Reconciled` | `False`, `RuntimeConfigPersistenceBlocked` | The settings that are changed online cannot be kept as requested. The message says what is missing. See [Runtime configuration persistence](operation/runtime_config_persistence.md#if-there-is-no-place-for-the-values). |
| `Reconciled` | `False`, `PVCDeleted` | A PVC was deleted while its Pod runs. The data on it are lost when the Pod stops. See [Replace the volume of a Pod](operation/persistent_volume.md#replace-the-volume-of-a-pod). |
| `Reconciled` | `False`, `ScaleInBlocked` | The number of FEs or of BEs in a compute group cannot get smaller now. The other changes are applied. See [Remove FE Observers](operation/scale_up_down.md#remove-fe-observers) and [compute groups](operation/scale_up_down.md#if-the-count-does-not-change). |
| `Reconciled` | `False`, `ComputeGroupRolloutBlocked` | The update of a compute group has stopped at a BE that does not come up. The other BEs keep running. See [Updates of a compute group](operation/upgrade_order.md#updates-of-a-compute-group-in-dorisdisaggregatedcluster). |
| `Reconciled` | `False`, `WaitReplicas` | A new number of BEs in a compute group waits for the end of an earlier change, such as a rolling update. This is a normal step. |
| `Reconciled` | `False`, `WaitFEAvailable` | A BE, CN or Broker in a `DorisCluster` is waiting for a ready address on the FE access Service. The Operator watches the FE endpoints and also retries the check. |
| `Reconciled` | `False`, `WaitBackendUpgrade` | An FE image update waits for the backends to finish their update. |
| `Reconciled` | `False`, `ReconcileFailed` | Another error. The message gives only the error category, and the Operator log has the error. |
| `VolumePermissionMigration` | `True`, `InProgress` or `PodWaiting` | A PVC permission migration is in progress. See [Monitor or reverse a migration](#monitor-or-reverse-a-migration). |
| `VolumePermissionMigration` | `False`, `Verified` | Every claim at the current ordinals of each migrating component is verified. The migration init containers stay until the next image change; replica changes and elastic steps may proceed. |
| `VolumePermissionMigration` | `False`, `PodWaiting` | No migration is in progress, but the user of a Pod cannot use the files on its PVCs. The message names the Pod and says how to resolve it. See [PVCs from an earlier cluster or a scale-in](#pvcs-from-an-earlier-cluster-or-a-scale-in). |
| `VolumePermissionMigration` | `False`, `Idle` | The last migration has ended. A cluster that never migrated has no such condition. |

When several components are held, the reason is that of the first blocked
component, and the message lists every component. A component that
waits, is blocked or fails does not stop the others. In a `DorisCluster`,
such a component keeps its last component status and skips its own cleanup
until it reconciles, and the components reconcile in the order FE, BE, CN,
Broker. In a `DorisDisaggregatedCluster`, the cleanup of removed compute
groups waits until every component reconciles. A compute group whose update has
stopped does not hold it back. The Operator logs a blocked state and records a
Warning event with the same reason when the state appears or changes, and
again every 10 minutes while it lasts. It checks a blocked component again
after a delay that doubles from 10 seconds to 5 minutes, at once when the CR,
its StatefulSets or its Pods change, and at the usual interval while the
cluster is not healthy. Messages keep the reasons of admission and
authorization, but not the values that other API errors can echo from the
manifest.

```shell
kubectl get dcr <name> -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

## Privileged helper

`enableWorkloadGroup: true` on BE, CN, or a compute group requests Workload
Group CPU control. For a root identity the Operator keeps the earlier
behavior: the main container runs privileged and the image entrypoint
prepares the cgroup. For a non-root identity the Operator adds a restartable
init sidecar (`doris-cgroup-helper`) and a shared Pod process namespace.
Only the helper mounts the host cgroup filesystem. The Doris container keeps
its resolved UID and GID and runs without Linux capabilities. The Operator
records a `WorkloadGroupHelperAttached` event when it rolls out a new or
changed helper for a component.

Before a new helper rollout, the Operator dry-runs the generated Pod with
the API server. As in the migration check, the dry-run Pod has the
StatefulSet as its owner, or the cluster before the StatefulSet exists. The
helper needs Kubernetes 1.29 or later, the first version that enables
restartable init sidecars by default. On an earlier version the Operator does
not roll out the component and reports `WorkloadGroupHelperBlocked`. Set
`enableWorkloadGroup: false` there. Namespace admission must allow the privileged
sidecar, the host cgroup mount, and mount propagation. At startup the helper
requires Linux cgroup v2, the CPU controller, and a containerd systemd scope
under the current Pod. Check the kubelet on every eligible node for
restartable-sidecar support. `dorisctl preflight --probe` checks cgroup v2
and the CPU controller on each eligible node.

The main wrapper writes its PID and process generation to a fixed file. The
helper checks the PID generation, UID, GID, Pod scope, and shared control
mount. It acknowledges the request only after mounting the container's
existing memory domain as `/doris-helper/cgroup/query`. The BE process stays in
that domain. Doris moves WG worker threads into its threaded children. The
helper delegates cgroup directory creation and membership while keeping
`cpu.max`, `memory.max`, and the parent `cgroup.type` under root ownership.
The Doris container can see its own delegation view.

The helper reuses the request after a helper-only restart and validates the
new process after a main-container restart. The readiness probe checks the
acknowledged process generation and the query mount. A node that fails
these checks keeps the first replaced Pod from becoming ready, which stops
the rolling update there. If a rollout stalls, check the workload event and
the relevant container logs. To back out, set `enableWorkloadGroup: false`
for the component or schedule it on supported nodes. A StatefulSet may need
the stuck Pod deleted before it replaces it with the corrected template.

| Diagnostic | Where to look |
| --- | --- |
| `HelperAdmissionBlocked` | The `Reconciled` condition and the Warning event with the reason `WorkloadGroupHelperBlocked`, which quote the API admission response. |
| `HelperPlatformUnsupported` | The Kubernetes version, which must be 1.29 or later, and Operator output for API-side sidecar support, or helper logs for cgroup v2, controller, and CRI scope. |
| `HelperHandshakeTimeout` or `HelperHandshakeRejected` | Helper and main startup logs for process identity, sidecar startup, and mount propagation. |
| `HelperConfigInvalid` | The component security context, config mount, and effective `be.conf`. |

The wrapper preserves the last explicit positive `num_cores` in the
prepared `be.conf`. Otherwise it uses the process CPU affinity and the
tightest finite `cpu.max` at the container or its cgroup ancestors.
Fractional quota capacity rounds up to an integer. It reads the prepared
config again after a main-container restart. With the helper enabled, the
entrypoint's `BE_CPU_LIMIT` override is disabled so it cannot replace the
explicit or calculated value.

Leave `doris_cgroup_cpu_path` unset or set it to
`/doris-helper/cgroup` for a non-root component. Keep `enableWorkloadGroup`
when moving a component from a root image to a non-root image. Root
components keep the original Workload Group behavior even while non-root
components in the same cluster use the helper. Setting
`enableWorkloadGroup: false` removes the sidecar, its mounts, and its startup
wrapper on the next Pod rollout.

A component created by an earlier release keeps its current template until its
image or identity changes. If its CR declares a non-root identity (`runAsUser`
or `runAsNonRoot`) together with `enableWorkloadGroup`, that template has a
privileged main container but does not limit the CPU, because earlier releases
supported this only for a root process. The Operator records a
`WorkloadGroupPending` Warning event. The next image change makes the main
container unprivileged and adds the helper, so the limit starts to work then.
On Kubernetes before 1.29, set `enableWorkloadGroup: false` no later than the
image change.

Earlier releases also wrote `containerSecurityContext.privileged: true` into the
compute groups that enabled Workload Group. The Operator ignores it for a
non-root group and records a `PrivilegedIgnored` Warning event. Remove it from
the custom resource. In a `DorisCluster`, a new template with a privileged
non-root main container is rejected.

Workload Group CPU control is independent of node initialization. BE, CN,
and Compute select node initialization with `systemInitMode`. See
[Choose how to prepare BE nodes](non-root-k8s-preflight.md#choose-how-to-prepare-be-nodes).

## CPU and memory accounting

A threaded CPU child has no memory controller of its own. Some Doris images
check only the leaf `cgroup.controllers` before looking for ancestor memory
files; moving the whole BE process there makes them fall back to host RAM. The
kernel limit remains enforced, but the inflated Doris budget can cause OOMs.

The helper avoids that layout. BE's leader stays in its original container
memory domain and sees the real `memory.max`; WG worker threads share that same
memory domain while their CPU usage is controlled in threaded children. This
requires no BE memory-reader patch and no numeric `mem_limit` override. Test the
actual image with `enableWorkloadGroup` off and on, including memory detection,
WG CPU quotas, Pod resource limits, and both helper and main-container restarts.
With the field off, a non-root component has no OS-level WG resource control;
with it on, the helper must preserve the resource behavior expected from a root
deployment.
