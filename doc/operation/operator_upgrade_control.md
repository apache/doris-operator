# Upgrade the Operator

The CRDs, the permissions and the image of the Operator belong together. Upgrade all of them
to the same release. Doris runs on in the meantime.

Read these sections first if they concern you:

- [Upgrade from 25.8.0](#upgrade-from-2580)
- [Compute nodes of Doris 4.0 that crash after a restart](#compute-nodes-of-doris-40-that-crash-after-a-restart),
  for storage-compute decoupled clusters from a chart up to 25.8.0

1. [Compare the clusters with their resources](#compare-the-clusters-before-the-upgrade), and
   save which Pods run now:

   ```shell
   kubectl get pods -A -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,UID:.metadata.uid' > pods-before.txt
   ```

2. Update the CRDs. `helm upgrade` does not do this. Apply the whole file, also if you use
   only one kind of cluster. **Never delete a CRD.** Kubernetes would delete your clusters
   with it.

   ```shell
   DORIS_OPERATOR_VERSION=<new release>
   BASE_URL="https://raw.githubusercontent.com/apache/doris-operator/${DORIS_OPERATOR_VERSION}"
   kubectl apply --server-side -f "${BASE_URL}/config/crd/bases/crds.yaml"
   ```

   If this reports a conflict,
   [see the README of the chart](../../helm-charts/doris-operator/README.md#update-the-crds).

3. Stop the Operator that runs now, and go on when its Pod is gone. Doris runs on without it.
   If a GitOps tool manages the Operator, suspend the tool first.

   ```shell
   kubectl -n doris scale deployment/doris-operator --replicas=0
   kubectl -n doris wait --for=delete pod -l control-plane=doris-operator --timeout=120s
   ```

   Operator 26.0.1 usually has no permission to delete Pods, so it can have left the
   replacement of a compute node unfinished. If it still ran in the next step, it would get this
   permission and restart that node.

4. Update the Operator. This also starts it again:

   - With YAML, apply the whole manifest and do not only change the image. A new release
     can need other permissions. The manifest removes volumes that you have added to the
     Deployment, such as [bound credentials](initial_password.md#bind-the-operator-first), so
     add them again.

     ```shell
     kubectl apply -f "${BASE_URL}/config/operator/operator.yaml"
     ```

     The webhooks of 26.0.1 stay registered, although nothing uses them any more.
     [Remove them](operator_rbac.md#upgrade-an-existing-installation).

   - With Helm, [add the repository](../../helm-charts/doris-operator/README.md) and run
     `helm upgrade` with the release name and namespace of your installation. If your values set
     `dorisOperator.image.tag`, change it to the new release. Helm keeps the previous image
     otherwise.

     ```shell
     helm list -A | grep doris-operator
     helm -n <namespace> upgrade <release name> doris/doris-operator --version "${DORIS_OPERATOR_VERSION}"
     ```

5. Check the result. The new Operator takes over after about 30 seconds.

   ```shell
   kubectl -n doris rollout status deployment/doris-operator
   kubectl -n doris get deployment doris-operator -o wide
   kubectl get pods -A -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,UID:.metadata.uid' | diff pods-before.txt -
   kubectl get dorisclusters,dorisdisaggregatedclusters -A \
     -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,RECONCILED:.status.conditions[?(@.type=="Reconciled")].status,MESSAGE:.status.conditions[?(@.type=="Reconciled")].message'
   kubectl get events -A --field-selector type=Warning | grep -iE 'doris(disaggregated)?cluster/'
   ```

   The image of the Operator should be that of the new release. Apart from the Operator itself
   and its short-lived `doris-image-user-*` Pods, only the Pods that the
   [next section](#what-an-upgrade-of-the-operator-changes) names may be new. If `RECONCILED` is
   `False`, the message says what to change in the cluster resource. The Operator goes on as
   soon as it is correct.

You can also [return to Operator 26.0.1](operator_rollback.md).

## Upgrade from 25.8.0

Upgrade directly to the new release, as described above. The Pods of your clusters stay, and
get [a few new settings](#what-stays-until-the-next-change) with the next change of the cluster.

Do not restart the Operator before the upgrade. The chart and the manifest of 25.8.0 use the
image tag `operator-latest`, which has been Operator 26.0.1 since August 2026. A restart
therefore starts 26.0.1, which replaces every Pod of your clusters once. If this has happened
already, you can still upgrade in the same way.

## Compute nodes of Doris 4.0 that crash after a restart

This concerns storage-compute decoupled clusters that run Doris 4.0 and were installed with a
`doris-disaggregated` chart up to 25.8.0. These charts set `storage_root_path` and
`file_cache_path` to the same directory. BE creates the directory `wal` in it at its first
start. At the next start, Doris 4.0 mistakes `wal` for a part of the file cache and exits, so
the Pod ends in `CrashLoopBackOff`. The upgrade of the Operator restarts no compute node, but
every later restart has this effect, even if you only delete the Pod.

The following command shows the two settings:

```shell
kubectl -n <namespace> get configmap be-configmap -o yaml | grep -E 'storage_root_path|file_cache_path'
```

If both name `/opt/apache-doris/be/file_cache`, use one of these ways before a compute node
restarts. They also repair compute nodes that already crash.

- Upgrade Doris to 4.1, which ignores the directory. Set the new images in the values of the
  cluster chart.
- To stay on Doris 4.0, separate the two directories:

  1. Upgrade the Operator. Then upgrade the cluster chart to the same release with your values,
     which keep the image tags. This sets `storage_root_path` to `/opt/apache-doris/be/storage`
     and restarts no Pod.
  2. Wait until every compute node has the new file, which can take two minutes:

     ```shell
     kubectl -n <namespace> exec <pod> -c compute -- grep storage_root_path /etc/doris/be.conf
     ```

  3. Look for files in `wal` on every compute node. They belong to group commit loads that Doris
     has not finished. If there are any, upgrade to Doris 4.1 instead.

     ```shell
     kubectl -n <namespace> exec <pod> -c compute -- find /opt/apache-doris/be/file_cache/wal -type f
     ```

  4. Remove the directory and restart the compute node. Go on with the next one when
     `SHOW BACKENDS` shows this one alive again and its Pod has been ready for 30 seconds.

     ```shell
     kubectl -n <namespace> exec <pod> -c compute -- rm -rf /opt/apache-doris/be/file_cache/wal
     kubectl -n <namespace> delete pod <pod>
     ```

  On a compute node that already crashes, `exec` works only in the few seconds while its container
  runs, and Kubernetes waits up to five minutes before it starts the container again. Delete the
  Pod after step 1, so that it starts at once, and repeat each command until it succeeds.

## What an upgrade of the Operator changes

After an upgrade, the cluster resource decides what runs. A cluster that matches
its resource keeps its Pods. If an earlier release left something behind, or if
somebody edited the objects by hand, the Operator corrects it at once:

| Difference from the cluster resource | Correction | Event |
| --- | --- | --- |
| A component is still running although its section, such as `feSpec` or `cnSpec`, was removed | Deletes the StatefulSet and the Services. The PVCs stay. | `ComponentRemoved` |
| A StatefulSet still has a setting that was removed, such as a `nodeSelector` or `tolerations` | Removes the setting. This replaces each Pod once. | |
| The Pod template of a StatefulSet was edited by hand | Reverts the edit. This replaces each Pod once. | |
| The replicas of a StatefulSet were changed by hand | Restores the number of replicas | |
| A Service was edited by hand | Reverts the edit | `ServiceReverted` |
| A Service still has an annotation that was removed from the resource, for example one of a load balancer | Removes the annotation. A load balancer that stayed because of it can go away. | |
| The ports are from a copy of `fe.conf` or `be.conf` that [Doris does not read](persistent_volume.md#several-copies-of-a-configuration-file) | Uses the ports of the right copy. This replaces each Pod once. | |
| The ports, the file cache directory or the path of `krb5.conf` are the default ones, because the earlier release [could not read a line](persistent_volume.md#lines-that-the-operator-cannot-read) of the configuration file | Uses the values from the file. This replaces each Pod once. | |
| The StatefulSets and Services have lost their owner, for example in a restored backup | Manages them again. The Pods stay. | `OwnerRestored` |
| PVCs with `provisioner: operator` are left of a compute group that was removed | Deletes them. They hold the file cache and the logs of the group. | |
| Doris has retired a BE that its compute group needs, after a scale-in with [`enableDecommission: true`](scale_up_down.md#after-an-upgrade-from-operator-2601) | Removes the BE from Doris and restarts its Pod, so that it joins again | `RetiredBackendRejoins` |
| The earlier release has not applied a change of the resource yet | Applies the change | |

An annotation or a label of the Pods that was removed from the resource under an earlier
release stays, because the Operator cannot tell it from those of other programs. To
remove it, add it to the resource with the same value, wait until the `Reconciled`
condition is `True` for this change, and remove it again. The Pods restart one after
another at the second step.

### Compare the clusters before the upgrade

Compare the StatefulSets of each cluster with its resource:

- If `feSpec` is missing, the upgrade deletes the FE. An FE without a persistent
  volume loses the metadata of the whole cluster. Add the section back if the FE
  should stay. While there is no FE, the other components stay as they are, and the
  `Reconciled` condition reports `InvalidConfiguration`.
- BE Pods that were added with `kubectl scale` stop at the same time and without
  moving their data, and so do CN Pods that are not computation nodes. Without
  persistent volumes, data that only they hold is lost. See
  [Nodes that were added by hand](#nodes-that-were-added-by-hand).
- If a component has several copies of its configuration file, or a line in it that
  the earlier release could not read, its volumes can be mounted where Doris does
  not keep the data. The Operator does not update this component until you have
  [moved the data](persistent_volume.md#volumes-that-followed-another-configuration-file).
  [Preflight](../non-root-k8s-preflight.md#existing-clusters) finds these
  components before the upgrade.
- If somebody changed the storage class or other settings of the volumes in the
  cluster resource, but not the claims, the Operator does not update this component
  until you have [restored the settings](persistent_volume.md#volumes-that-differ-from-the-cluster-resource).
  Preflight finds these components as well.
- If a PVC has the status `Terminating`, it was deleted while its Pod runs, and the
  data on it are lost when this Pod stops. The Operator does not update this component
  until you have [replaced the volume](persistent_volume.md#replace-the-volume-of-a-pod).
- If a resource has both spellings of a [compute group](scale_up_down.md#spelling-of-a-compute-group-id),
  such as `cg-1` and `cg_1`, change this only after the upgrade. With 26.0.1, the running
  nodes would leave Doris. After the upgrade, the `Reconciled` condition names the group that
  the running StatefulSet belongs to. Remove the other one.

### Nodes that were added by hand

Compare the number of Pods that each StatefulSet of a `DorisCluster` runs with the
number in its resource. `<none>` means 1 if the component is in the resource. CNs
with an `autoScalingPolicy` can differ.

```shell
kubectl get statefulsets -A -l 'app.kubernetes.io/component in (fe,be,cn,broker)' \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,RUNNING:.spec.replicas'
kubectl get dorisclusters -A \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,FE:.spec.feSpec.replicas,BE:.spec.beSpec.replicas,CN:.spec.cnSpec.replicas,BROKER:.spec.brokerSpec.replicas'
```

If BE or CN runs more Pods than the resource says, choose one of these ways before the
upgrade:

- To keep the Pods, set `replicas` in the resource to the number that runs. No Pod
  restarts. You can [remove nodes](scale_up_down.md#remove-bes) at any time later.
- To remove them, [decommission them in Doris](scale_up_down.md#remove-bes), starting
  with the highest ordinal. When they have disappeared from `SHOW BACKENDS`, use
  `kubectl scale` to return the StatefulSet to the number in the resource.

Observers of FE that were added in this way are dropped from Doris before their Pods
stop. If voting FEs were added, the Operator changes nothing of FE and
[says what to do](scale_up_down.md#remove-fe-observers).

### Upgrade one cluster at a time

To decide when each cluster changes, pause all clusters before the upgrade.
Release 26.0.1 ignores the annotation and manages them until you upgrade it.

```shell
kubectl annotate dorisclusters,dorisdisaggregatedclusters --all --all-namespaces \
  apache.org.doris/reconcile-paused=true --overwrite
```

Upgrade the Operator, and then remove the annotation from one cluster after the
other. New clusters without the annotation reconcile in the meantime.

### What stays until the next change

The Operator keeps some differences until you change the Pod template through the
cluster resource, for example with another image. That change replaces each Pod
once and brings in everything that was kept until then.

- An FE, BE or CN without a persistent volume can have metadata or data inside its
  Pods, and new Pods would lose it. A setting that is not in the resource, such as
  a `nodeSelector`, therefore stays for now. So do the ports and probes. An edited
  environment variable or resource request is still reverted at once. Pause such a
  cluster before the upgrade and compare its StatefulSets with the cluster resource.
- The settings of a StatefulSet also stay while its update is
  [halted by hand](#updates-that-were-halted-by-hand).
- Earlier releases computed another
  [grace period for BE, CN and compute groups](delete_cluster.md#check-be-settings-before-upgrading-the-operator).
  This difference alone does not replace Pods.
- Operator 25.8.0 wrote a few settings differently that this Operator chooses itself:
  the readiness probe of FE, BE and CN, the time that a component has at least to start, some
  environment variables, and a volume for the shutdown of compute groups. The Pods work
  without these changes.
- If earlier releases [could not read the configuration file](persistent_volume.md#lines-that-the-operator-cannot-read),
  the Pods of FE, BE and CN do not declare the Arrow Flight port. They work without
  this declaration, and the Services get the port at once.

A `PodSettingsKept` Warning event names these settings:

```shell
kubectl -n <namespace> get events --field-selector reason=PodSettingsKept
```

The Operator remembers them in the StatefulSet annotation
`doris.apache.org/template-record`. Do not edit the Pod template of a StatefulSet
by hand. The Operator reverts such changes, which replaces the Pods again.

### Updates that were halted by hand

If somebody halted an update before the upgrade by setting `OnDelete` or a
`partition` in the update strategy of a StatefulSet, it stays halted. The Pods
keep their images, and a `RolloutPaused` Warning event counts the Pods that run
the new template. You can continue in one of these ways:

- Finish the update. This replaces the remaining Pods:

  ```shell
  kubectl -n <namespace> patch statefulset <name> --type=merge \
    -p '{"spec":{"updateStrategy":{"type":"RollingUpdate","rollingUpdate":{"partition":0}}}}'
  ```

- Skip it by setting the next image in the cluster resource. The Operator
  restores the update strategy and replaces all Pods.
- Return to the previous image in the cluster resource. This is a change too. It
  can replace Pods that already run that image, because it brings in what else
  this release of the Operator changes in the Pod template.

An FE image change [waits for BE](upgrade_order.md), and so for a halted update
of BE. The Operator does not keep a strategy that you change by hand after the
upgrade.

## Pause a cluster

The Operator can pause reconciliation for one `DorisCluster` or
`DorisDisaggregatedCluster`. It then leaves the StatefulSets, Services and other
objects of that cluster as they are. Deletion cleanup is not paused, and removing
the annotation triggers reconciliation again.

```shell
kubectl -n <namespace> annotate doriscluster <name> \
  apache.org.doris/reconcile-paused=true --overwrite

kubectl -n <namespace> annotate doriscluster <name> \
  apache.org.doris/reconcile-paused-
```

For a storage-compute decoupled cluster, use `dorisdisaggregatedcluster` instead
of `doriscluster`. The legacy `selectdb.com.doris/reconcile-paused` annotation is
also accepted.

Only the value `true` pauses a cluster. A `ReconcilePaused` event confirms the
pause. Another value, such as `True`, does not pause the cluster and causes an
`InvalidPauseAnnotation` Warning event.

## Leader election ID

The leader election lease name can be configured with
`--leader-election-id`. Its default remains `e1370669.selectdb.com`. When two
operators run in the same operator namespace, give them different IDs only if
their `--namespace` watch scopes do not overlap:

```shell
/dorisoperator --leader-elect \
  --leader-election-id=doris-operator-team-a \
  --namespace=team-a
```

Overlapping watch scopes with different leader election IDs are unsafe because
both operators can reconcile the same resources.

This also applies when you change the ID of a running operator. During the rolling
update, the new Pod takes the new lease at once, while the old Pod keeps leading
under the old lease until it stops. For several seconds, both reconcile the same
clusters. Stop the operator before you change its ID:

```shell
kubectl -n <namespace> scale deployment doris-operator --replicas=0
kubectl -n <namespace> wait --for=delete pod -l control-plane=doris-operator --timeout=60s
# Change --leader-election-id in the Deployment, then start the operator again.
kubectl -n <namespace> scale deployment doris-operator --replicas=1
```

For the lease timing, and for removing or reinstalling the operator, see
[Operator leader election](operator_leader_election.md).
