# Runtime configuration persistence

FE and BE read `fe.conf` and `be.conf` when they start. You can also change many settings
online, with the HTTP API of
[FE](https://doris.apache.org/docs/4.x/admin-manual/open-api/fe-http/set-config-action) and
[BE](https://doris.apache.org/docs/4.x/admin-manual/open-api/be-http/config). With
`persist=true`, Doris saves the new values in `fe_custom.conf` or `be_custom.conf`, and
reads this file after the configuration file.

The file is inside the container. When the container ends, for example because of an image
update or a crash, the values are lost, and Doris starts with the settings of the ConfigMap
again. This is the default. A setting that has to stay belongs in the ConfigMap.

With `runtimeConfigPersistence`, the Operator keeps the file on a volume.

## Switch it on or off

```yaml
spec:
  runtimeConfigPersistence:
    enabled: true
```

The field applies to FE and BE of a `DorisCluster`, and to FE and the compute groups of a
`DorisDisaggregatedCluster`. You can switch it on or off at any time. This restarts these
Pods one after another.

- **On**: The Operator first saves the values that the running Pods have on their volumes,
  and then updates the Pods. While a Pod does not answer, the Operator does not restart
  any Pod of that component. If you change a setting online during the update, change it
  again at the end: a Pod that has not been replaced yet loses it.
- **Off**, with `enabled: false` or without the field: The Pods start with the settings of
  the ConfigMap. The files stay on the volumes, but nothing reads them. If you switch it
  on again, the values that the Pods have at that time replace them.

If you [return to Operator 26.0.1](operator_rollback.md), FE and BE lose the values that were
changed online. Write those that you need to the ConfigMaps.

An Operator that was built from `master` after release 26.0.1 kept the values of a new
cluster without the field. Such a cluster goes on with this until you set the field.

## Where the values are

The Operator does not create a volume for the values. It uses the first of these that the
Pods have:

1. The volume of the logs.
2. The volume of the FE metadata.
3. A storage volume of BE in a `DorisCluster`.

It does not use a volume of the file cache, because Doris can clear it.

Each Pod has a directory `.doris-runtime-config/<Pod name>` on the volume. In the container
it is `/var/lib/doris/runtime-config`.

## A saved value wins over the ConfigMap

Doris reads the saved values last. If you change the same setting in the ConfigMap later,
the saved value still counts. This shows the saved values of a BE, and removes one:

```shell
kubectl exec <pod> -- cat /var/lib/doris/runtime-config/be_custom.conf
kubectl exec <pod> -- sed -i '/^streaming_load_max_mb *=/d' /var/lib/doris/runtime-config/be_custom.conf
kubectl delete pod <pod>
```

Do this with one Pod after another, and wait until each one is ready.

A `fe_custom.conf` or `be_custom.conf` in the ConfigMap only gives the first values: The
Operator copies it to a volume that has none. Later changes of it have no effect.

## If there is no place for the values

If the Pods of a component have no such volume, or its `custom_config_dir` is not on a
persistent volume, the Operator does not create or update this component. The `Reconciled`
condition of the cluster is `False` with the reason `RuntimeConfigPersistenceBlocked`, and
its message says what is missing. The other components are not affected.

Remove `custom_config_dir`, or set `enabled: false`. If the component does not exist yet, you
can also add a volume. Kubernetes cannot add one to an existing StatefulSet. After the
correction, the Operator continues by itself.

## Your own directory

If `custom_config_dir` is on a persistent volume, or a volume is mounted at the `conf`
directory of FE or BE, Doris saves the values there itself. The Operator then adds nothing,
with or without the field. It does not move values between this directory and its own.

## What is not kept

- The values of CN and Broker in a `DorisCluster`, and of the meta service in a
  `DorisDisaggregatedCluster`. Set them in the ConfigMap.
- Two settings that BE writes to `be_custom.conf` itself: its broken disks
  (`broken_storage_path`) and the address of the meta service (`meta_service_endpoint`).
  BE finds them out again each time that its container starts. If BE still runs after you
  have repaired a disk, delete the Pod.

## Volumes after a scale-in

If you reduce the `replicas` of a compute group, the Operator keeps the PVCs that have the
values. A Pod that is added again later has its former values. These PVCs use storage until
you delete them or switch `runtimeConfigPersistence` off. The other PVCs, also those of the
file cache, follow the
[normal cleanup](persistent_volume.md#when-a-pvc-is-deleted-and-when-it-stays).

## Permissions

The Operator runs a command in the running Pods to save their values. It needs the
`pods/exec` permission, which the installation manifests give it. An init container with
the image and the user of Doris creates the directory, so this user must be able to write
to the volume. For the files of another user, see
[Non-root images and existing volumes](../non-root-runtime.md).

## Roll out changes to startup configuration

Set `spec.enableRestartWhenConfigChange: true` in a DorisCluster, or
`dorisCluster.enableRestartWhenConfigChange: true` in the doris Helm chart.
This option defaults to false. The Operator watches the core ConfigMaps for
FE (`fe.conf`), BE and CN (`be.conf`). It compares parsed settings, so a change
to a comment, an unrelated file or ConfigMap metadata alone does not restart
the component. Broker and additional mounted files are outside this option.

The Operator puts the digest of the startup settings in the Pod template
annotation `doris.apache.org/core-config-hash`. A manual restart still uses
the component's `restartedAt` timestamp. Existing workloads without the
digest keep their templates until a configuration change requires an update.
The first observation of a legacy workload with no stored hash sets a baseline.

The Operator watches only the ConfigMap at `/etc/doris`, the default
`mountPath`. If Doris reads its configuration file
[from another ConfigMap](persistent_volume.md#several-copies-of-a-configuration-file),
the component has no automatic restart trigger. A file with
[a broken line](persistent_volume.md#lines-that-the-operator-cannot-read) restarts
the component only after its correction.

Kubernetes restarts the Pods from the last one down, and looks only at those that
it has already restarted. If `fe-0` is broken, it would stop `fe-2` and `fe-1`
first, and three FEs would lose their majority. So the restart waits while a Pod
is not Ready and one with a higher number is. The Operator then stops no Pod. The
`Reconciled` condition is `False` with the reason `WaitReplicas`, and its message
names the Pod and its problem. The restart begins by itself when all Pods are
Ready. Changes of `replicas`, the image, the resources or a port do not wait.

The Operator submits the latest template even while an earlier version is
starting. Kubernetes controls Pod replacement. Check the StatefulSet rollout
and the effective settings in Doris. A mounted ConfigMap can change during
startup and persisted runtime overrides survive a restart.

Disabling automatic restarts does not undo an existing template annotation.
The status hash may reflect a newer observation than the running Pods.
If the startup settings changed while the option was off, enabling it again
restarts a workload that has an older template digest at once. Do this at a
quiet time. A legacy workload without a digest uses the stored status as its
baseline. It keeps the old settings until the next change or restart.

If FE, BE or CN cannot start because of a wrong setting, correct the ConfigMap.
Kubernetes updates the file in the Pod within about a minute, and the container
reads it when it starts again. You do not have to delete the Pod, with or without
this option. Ensure FE voting quorum and durable storage
before a rollout. Single-replica components can be unavailable during a
restart, and Pod replacement discards emptyDir contents. This option leaves
replica balancing and repair settings unchanged.
