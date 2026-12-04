# Non-root images, privileged CPU helper, and existing volumes

`DorisCluster` and `DorisDisaggregatedCluster` expose one new switch:

```yaml
spec:
  enablePrivilegedHelper: false
```

The default is `false`. The image supplies the process identity; this switch
never changes the Doris process to root or makes its container privileged.
Explicit existing `runAsUser`/`runAsGroup` settings take precedence over the
image. Remove an explicit UID 0 override when switching to the image's non-root
identity. UID/GID changes between two non-root images require a storage migration
and are rejected rather than silently rewriting existing data.

## Installation and upgrade

| Transition | Required CR change | Operator behavior |
| --- | --- | --- |
| New non-root cluster | Create the normal CR | Resolve the image user; set fsGroup; check writable PVC mounts as that user. No privileged or root repair container. |
| Root image to root image | Change image references | Preserve the existing default initializer, explicit WG policy and runtime settings; no ownership migration. |
| Root image to non-root image | Change image references | Prepare dedicated existing PVC permissions before starting the target user. The helper switch can stay false. |
| Non-root to non-root, same UID/GID | Change image references | Reuse permissions and check access; no repeated full-tree repair on subsequent image upgrades. |

Upgrade the Operator before changing the workload image. The existing
StatefulSet supplies the image, startup settings, and configured identity for
components whose runtime settings stay the same. This adoption path can use
running workloads whose old image can no longer be pulled. Normal changes to
the Pod template may still replace Pods.

Use immutable tags or digests. For images without a fully specified runtime
UID/GID, the Operator runs a short image-identity Pod, using the workload's pull
secrets, service account name, node selector and tolerations. It executes `id`,
mounts no data or API token, drops all capabilities, and stores the numeric user
in its termination message. Owned probe Pods are reused and removed by garbage
collection when the CR is deleted. The Operator service account needs `create`
on Pods in addition to its existing read permissions. For an upgrade, the previous identity comes from the recorded runtime user,
explicit settings, or a probe of the image digest observed on existing Pods.
A root-to-non-root migration that probes the target image keeps the resolved
digest for the rollout and its retries. Images scheduled on multiple
architectures must use the same UID/GID on each platform. Set an image index
digest or configure both numeric IDs for those workloads because the kubelet
may report a digest specific to the probe node's architecture.

In namespaces enforcing Restricted Pod Security, configure numeric UID/GID in the existing
container security context to avoid identity probes whose user is not yet known
to admission. Automatic root-owned volume repair still needs a policy exception
or storage administrator preparation.

### Choose a PVC permission policy

Set `volumePermissionMigration` on `feSpec`, `beSpec`, or `cnSpec` in a
`DorisCluster`. For a disaggregated cluster, set it on `metaService`,
`feSpec`, or an individual `computeGroups` entry. Omit the field to use
`Auto`.

`Auto` can repair a root-owned PVC when an existing Pod or a previous
migration establishes its identity and the claim is dedicated to one
StatefulSet ordinal. The repair init uses UID 0 with `privileged: false`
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
`fsGroup`. Use a target and a Pod template that pass namespace admission.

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
Ready. The repair instructions omit verified claims. A PVC finalizer
prevents name reuse while a repair is still armed.

An unchanged old Pod at each affected ordinal proves that the new
revision has not mounted those claims. In that case, restoring the
previous image and configuration cancels the migration. Once any old
Pod has been replaced or the state is unclear, use a reverse
`VerifyOnly` declaration after checking every PVC and preparing the
permissions for the old user. Stop a running repair before changing
its direction or mode. Keep the Operator and progress record during
rollback, and confirm the restored template before replacing any
failed Pod. Keep the same PVCs to preserve writes made after migration.

A retained claim or a claim reused by a recreated StatefulSet needs
a matching UID and recorded identity. For an unknown claim, confirm
its contents and ownership and declare the direction with `VerifyOnly`.
Apply scaling and mount layout changes separately from cross-identity
migration.

`fsGroup` support depends on the volume driver. Neither root nor a privileged
container can bypass NFS `root_squash`, server-side ACLs, read-only exports, or
admission policies. For a restricted export, the storage administrator must
prepare the actual exported Doris directories on the server for the target
numeric UID/GID (or equivalent ACLs), including existing files and parent
traversal permissions. Keep `root_squash`; opening the helper switch does not
solve this. Policies prohibiting every UID-0 container also prohibit automatic
legacy ownership repair. Prepare storage externally in those environments.

## Privileged helper

Set `enablePrivilegedHelper: true` to enable CPU cgroups for BE/CN and DDC compute
containers. It creates a restartable init sidecar (`doris-cgroup-helper`), sharing
the Pod's process namespace. Only the auxiliary containers use privilege; the runtime helper mounts the host
cgroup filesystem. Doris remains under its resolved user with no capabilities
when non-root.

The main startup wrapper sends its PID and process start time. The helper
validates the UID, Pod UID, container cgroup scope and process generation. It
keeps the BE leader in the container's memory domain. A propagated bind mount
makes `/doris-helper/cgroup/query` refer to that same domain: Doris writes its
process to `query/cgroup.procs`, so this is deliberately an alias, not a nested
threaded cgroup. Only WG worker threads move into the numeric threaded children
that Doris creates below it. A small home directory exposes the required cgroup
control files as bind mounts; it does not fabricate controller or memory values.

The helper delegates directory creation and the process/thread membership and
subtree-control files. It does not change ownership or values of the container's
`cpu.max`, `memory.max`, or `cgroup.type`. These limit files remain root-owned and
are not writable by the non-root BE. The host cgroup mount is helper-only; Doris
receives only its own container's delegation view.

The wrapper waits for a root-owned readiness acknowledgement before executing
the ordinary Doris entrypoint. The helper handles main-container restarts and
remounts the new container's domain. Helper readiness is included in Pod
readiness. For images that skip CPU quota lookup at a cgroup namespace root, the
wrapper supplies `num_cores` from the container's CPU quota and process affinity
when the effective configuration has no positive explicit `num_cores`. An
explicit positive value remains the administrator's choice. Resource changes
that affect this startup value require a Pod restart.

The helper configures `doris_cgroup_cpu_path=/doris-helper/cgroup`; do not override
this path in persistent/custom BE configuration when using this mode. For non-root
images, use the new switch for OS-level CPU control. Root BE and compute containers
retain the existing `enableWorkloadGroup` behavior regardless of the helper
switch. Disable the component's legacy `enableWorkloadGroup` setting when
switching it to a non-root image.
Disabling the helper removes the helper and
its host mounts through a rolling Pod replacement. Other WG functions that do
not require OS CPU delegation remain Doris functionality.

This implementation requires Kubernetes restartable init sidecars (1.29+), Linux
cgroup v2, the systemd cgroup driver and containerd's systemd scope layout. An
unsupported hierarchy fails initialization instead of creating an unconstrained
cgroup elsewhere. The helper is trusted privileged infrastructure and must only
run images trusted by the cluster administrator.

BE, CN, and Compute use `systemInitMode` to select node initialization.
`Operator` runs `default-init` with root privileges. `NodePrepared` uses
administrator-prepared nodes and retains BE startup checks. When the field is
omitted, the resolved non-root identity selects `NodePrepared`, and root
components follow the legacy policy. Setting `skipDefaultSystemInit: true`
retains the historical opt-out and conflicts with either explicit mode.
The helper switch controls CPU delegation independently.

## CPU and memory accounting

A threaded CPU child has no memory controller of its own. Some Doris images
check only the leaf `cgroup.controllers` before looking for ancestor memory
files; moving the whole BE process there makes them fall back to host RAM. The
kernel limit remains enforced, but the inflated Doris budget can cause OOMs.

The helper avoids that layout. BE's leader stays in its original container
memory domain and sees the real `memory.max`; WG worker threads share that same
memory domain while their CPU usage is controlled in threaded children. This
requires no BE memory-reader patch and no numeric `mem_limit` override. Test the
actual image with helper off and on, including memory detection, WG CPU quotas,
Pod resource limits, and both helper and main-container restarts. Turning the
switch off does not promise OS-level WG resource control; turning it on must
preserve the resource behavior expected from a root deployment.
