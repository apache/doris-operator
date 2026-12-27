# Scale a Doris cluster

For a `DorisCluster` with integrated storage and compute, **decommission a BE
in Doris before reducing `spec.beSpec.replicas`**. The Operator does not move
data. It stops all BEs above the new count at the same time, and no event or
status warns about data that only they hold:

- With persistent volumes, this data can be unavailable until you
  [set the count back](#if-the-count-was-reduced-too-early).
- Without persistent volumes, it is lost for good.

The same applies to CNs that store data. See [Manual scale-in](#manual-scale-in).
The examples below that increase the replica count are for scale-out only.

## Find the cluster

```shell
kubectl -n default get doriscluster
NAME                  FESTATUS    BESTATUS    CNSTATUS   BROKERSTATUS
doriscluster-sample   available   available
```
## Scale out

### Add FEs

Change `spec.feSpec.replicas` to scale the FE. Removing the entire `spec.feSpec`
section from a running DorisCluster deletes its managed FE StatefulSet and both
FE Services. Switch clients and remaining components to a working external FE
before removing this section. The PVCs of the FEs stay.

**check fe replicas**
```shell
kubectl -n default get pods -l "app.kubernetes.io/component=fe"
NAME                       READY   STATUS    RESTARTS       AGE
doriscluster-sample-fe-0   1/1     Running   0              10d
```
**modify fe replicas**
```shell
kubectl -n default patch doriscluster doriscluster-sample --type merge --patch '{"spec":{"feSpec":{"replicas":3}}}'
```
**check result**
```shell
kubectl -n default get pods -l "app.kubernetes.io/component=fe"
NAME                       READY   STATUS    RESTARTS   AGE
doriscluster-sample-fe-2   1/1     Running   0          9m37s
doriscluster-sample-fe-1   1/1     Running   0          9m37s
doriscluster-sample-fe-0   1/1     Running   0          8m49s
```
### Add BEs
**check be replicas**
```shell
kubectl -n default get pods -l "app.kubernetes.io/component=be"
NAME                       READY   STATUS    RESTARTS      AGE
doriscluster-sample-be-0   1/1     Running   0             3d2h
```
**modify be replicas**
```shell
 kubectl -n default patch doriscluster doriscluster-sample --type merge --patch '{"spec":{"beSpec":{"replicas":3}}}'
```
**check result**
```shell
 kubectl -n default get pods -l "app.kubernetes.io/component=be"
NAME                       READY   STATUS    RESTARTS      AGE
doriscluster-sample-be-0   1/1     Running   0             3d2h
doriscluster-sample-be-2   1/1     Running   0             12m
doriscluster-sample-be-1   1/1     Running   0             12m
```

## Manual scale-in

This procedure applies to `DorisCluster`. For disaggregated compute groups,
see the next section. Stop concurrent upgrades and scaling, check backups,
and use an account authorized to inspect membership and change nodes.
If Helm or GitOps manages the cluster, apply the same changes through that
source at the indicated step. Do not scale the StatefulSet or delete Pods
directly, unless a step says so.

### Remove BEs

The example reduces `doriscluster-sample` in `default` from four BEs to
three. Keep the desired count at four until step 4. To remove several BEs at
once, use the highest ordinals and list all of them in step 2.

1. **Match the highest ordinal to a database member.** Check the current
   spec, StatefulSet and Pods. For four replicas, the target is `be-3`.
   A lower ordinal would remove a different Pod. Stop if the counts disagree
   or any member is unhealthy.

   ```sh
   kubectl -n default get doriscluster doriscluster-sample -o yaml
   kubectl -n default get sts doriscluster-sample-be
   kubectl -n default get pods -o wide
   ```

   Connect to the FE and check the membership and tablet health.

   ```sql
   SHOW FRONTENDS;
   SHOW BACKENDS;
   SHOW PROC '/cluster_health/tablet_health';
   ADMIN SHOW FRONTEND CONFIG LIKE 'drop_backend_after_decommission';
   ```

   Record the target's `BackendId`, host and `HeartbeatPort`. Confirm its
   FQDN or current Pod IP matches exactly one row. The tablets are healthy if
   `HealthyNum` equals `TabletNum` in the `Total` row. Verify the remaining
   BEs have space and satisfy replica placement and tag requirements. For
   example, two BEs cannot host three replicas of a tablet. If fewer than three
   BEs remain, first [lower the replicas](#keep-fewer-than-three-bes).

2. **Start data migration.** Replace the example address with the exact
   host and heartbeat port recorded above. Keep the BE running.

   ```sql
   ALTER SYSTEM DECOMMISSION BACKEND "doriscluster-sample-be-3.doriscluster-sample-be-internal.default.svc.cluster.local:9050";
   ```

   For several BEs, separate the addresses with commas:
   `DECOMMISSION BACKEND "<host>:9050", "<host>:9050"`.

3. **Wait for Doris to finish.** Repeat `SHOW BACKENDS` and
   `SHOW PROC '/cluster_health/tablet_health'`. `SystemDecommissioned=true`
   means retirement has started. Watch `TabletNum` fall. With automatic removal
   enabled, wait for the recorded member to disappear and verify the retained
   BEs and replicas are healthy. A zero tablet count alone is insufficient. Go
   on with step 4 at once: if the removed BE restarts now, it registers again
   with a new `BackendId` and gets data again. Then repeat step 2.

   If automatic removal is disabled, stop here until the database
   administrator has verified migration and completed member removal
   according to the installed Doris version. If migration stalls, check
   capacity, placement and unfinished transactions. Do not force a drop.
   To abort an active decommission while the same BE is still registered,
   use `CANCEL DECOMMISSION BACKEND "host:heartbeat_port";` with the recorded
   endpoint and verify recovery. See [Doris scaling](https://doris.apache.org/docs/3.x/admin-manual/cluster-management/elastic-expansion/).

4. **Reduce the desired count.** Only proceed after confirming the target is
   still absent. Subtract the number of removed BEs. This patch checks the
   starting count.

   ```sh
   kubectl -n default patch doriscluster doriscluster-sample --type=json -p='[{"op":"test","path":"/spec/beSpec/replicas","value":4},{"op":"replace","path":"/spec/beSpec/replicas","value":3}]'
   kubectl -n default get sts doriscluster-sample-be
   kubectl -n default get pods -o wide
   ```

   Wait for `be-3` to terminate and all three retained Pods to become
   ready. Recheck membership and replica health in Doris. Keep the PVCs
   until recovery is no longer necessary.

#### Keep fewer than three BEs

Doris refuses to decommission a BE if the remaining BEs cannot hold all replicas
of a table. The error names one table at a time:

```text
After decommission, partition partition_statistics of table __internal_schema.partition_statistics 's replication allocation { tag.location.default: 3 } > available backend num 2 on tag {"location" : "default"}, otherwise need to decrease the partition's replication num.
```

This always happens when three BEs become two, because internal tables of Doris
have three replicas as soon as the cluster has three BEs. In Doris 4.1, these are
`audit_log`, `column_statistics` and `partition_statistics` in
`__internal_schema`. Lower the replicas of these and of your own tables to the
number of BEs that remain, here two. Run both statements for each table: the first
one is for new partitions, the second one for existing partitions.

```sql
ALTER TABLE __internal_schema.audit_log SET ("default.replication_allocation" = "tag.location.default: 2");
ALTER TABLE __internal_schema.audit_log MODIFY PARTITION (*) SET ("replication_allocation" = "tag.location.default: 2");
```

Start the decommission right after this. If a master FE starts while three BEs are
alive, Doris sets its internal tables back to three replicas.

#### If the count was reduced too early

Set `replicas` back to the previous count, and do not delete any PVC. BEs with
persistent volumes return with their data and their registration. Data that was
only on BEs without persistent volumes cannot be recovered. When `SHOW BACKENDS`
lists every BE as alive and the tablets are healthy, start again with step 1.

#### Stop all BEs

`replicas: 0` stops the BEs and moves no data, so do not decommission them. Until
you set the previous count again, the cluster cannot read or write data. BEs with
persistent volumes then return with their data. To start again with fewer BEs, first
return to the previous count and then remove BEs as above.

### Remove CNs that store data

CNs store data like BEs unless their `be.conf` sets
`be_node_role = computation`. `NodeRole` in `SHOW BACKENDS` is then `mix` instead
of `computation`. Remove such CNs in the same way as BEs, with
`spec.cnSpec.replicas` and the addresses of the CN Pods, such as
`doriscluster-sample-cn-3.doriscluster-sample-cn-internal.default.svc.cluster.local:9050`.
Also decommission all of them before you remove `spec.cnSpec`.

### Remove FE Observers

This section and the next one apply to `DorisCluster` and
`DorisDisaggregatedCluster`. The first `electionNumber` FEs of a cluster vote: they
have the Role `FOLLOWER` in `SHOW FRONTENDS`. All others have the Role `OBSERVER`.
When you reduce `spec.feSpec.replicas`, the Operator asks Doris for the role of each
FE that would stop:

| FEs that would stop | What the Operator does |
| --- | --- |
| Observers | Drops them from Doris, deletes their PVCs and stops their Pods. Do not drop them yourself. |
| At least one voting FE | Leaves all FEs as they are |
| Unknown, because Doris does not answer or rejects the management login | Keeps the number of FEs and applies all other changes |

In the last two cases, the `Reconciled` condition is `False`, and its message and a
Warning event name the reason. The Operator continues by itself as soon as the
reason is gone. A `DorisDisaggregatedCluster` with several FEs also needs an answer of
Doris before each FE is replaced. Until then, a new image or new resources are saved,
but do not reach the FE Pods.

For example, to remove `fe-3` from a cluster with four FEs:

```sh
kubectl -n default patch doriscluster doriscluster-sample --type=json -p='[{"op":"test","path":"/spec/feSpec/replicas","value":4},{"op":"replace","path":"/spec/feSpec/replicas","value":3}]'
kubectl -n default get doriscluster doriscluster-sample -o jsonpath='{.status.conditions[?(@.type=="Reconciled")]}'
```

Verify that `fe-3` is gone from Kubernetes and from `SHOW FRONTENDS`, that the
retained FEs are alive, and that one of them is the master. In a
`DorisDisaggregatedCluster`, Doris refuses to drop an FE during the first five minutes
after it was added. The Operator then tries again.

A registration that belongs to no Pod of the cluster stays in Doris, for example the
previous IP of an FE in [IP mode](fqdn_mode.md#clusters-that-run-in-ip-mode).

An FE that starts with its old metadata reads there that it was removed, and exits
again and again. Before you add an FE again, delete the PVCs of the removed FE if they
still exist, such as `<volume>-doriscluster-sample-fe-3`. The Operator keeps PVCs that you
created yourself without the labels of the FE Pods, and releases up to 26.0.1 also left
others.

### Remove voting FEs

Doris works only while more than half of the registered voting FEs are alive, and
the FE that has to stop can be the master. The Operator therefore does not remove
voting FEs. Changing `electionNumber` does not change the role of an FE that has
joined, so do not reduce it to remove one.

Keep an odd number of voting FEs, such as one or three. With two, Doris stops working
as soon as one of them is down, also during each restart.

To remove voting FEs, back up the FE metadata and check in `SHOW FRONTENDS` that all
FEs are alive. The Pods with the highest ordinals stop, so find out which FE is the
master now (`IsMaster`), and how many of the voting FEs remain:

| Situation | Procedure |
| --- | --- |
| The master remains | [Drop the other FEs](#the-master-remains) |
| The master stops, and more than half of the voting FEs remain, as from five to three | [Stop the Pods first](#more-than-half-of-the-voting-fes-remain) |
| The master stops, and half or fewer remain, as from three to one | [Recover from one FE](#half-or-fewer-of-the-voting-fes-remain) |

The examples use `doriscluster-sample` in `default`, with three voting FEs unless a
step says otherwise. For a `DorisDisaggregatedCluster`, replace `doriscluster` with
`dorisdisaggregatedcluster`. At the end of each procedure, the remaining FEs restart
one after the other, because `electionNumber` is one of their start parameters.

The Operator deletes the PVCs only of the FEs that it stops. Where you stop the Pods
yourself, the procedure has a step for it.

#### The master remains

1. Drop each FE that has to stop, with the `Host` and `EditLogPort` from
   `SHOW FRONTENDS`.

   ```sql
   ALTER SYSTEM DROP FOLLOWER "doriscluster-sample-fe-2.doriscluster-sample-fe-internal.default.svc.cluster.local:9010";
   ALTER SYSTEM DROP FOLLOWER "doriscluster-sample-fe-1.doriscluster-sample-fe-internal.default.svc.cluster.local:9010";
   ```

2. Set both numbers at once. The Operator deletes the PVCs and stops the Pods.

   ```sh
   kubectl -n default patch doriscluster doriscluster-sample --type=merge -p '{"spec":{"feSpec":{"replicas":1,"electionNumber":1}}}'
   ```

#### More than half of the voting FEs remain

1. [Pause](operator_upgrade_control.md) the cluster, and reduce the StatefulSet. This
   example goes from five voting FEs to three.

   ```sh
   kubectl -n default annotate doriscluster doriscluster-sample apache.org.doris/reconcile-paused=true --overwrite
   kubectl -n default scale statefulset doriscluster-sample-fe --replicas=3
   ```

2. Wait until `SHOW FRONTENDS` shows a remaining FE as the master, and drop each
   stopped FE with `ALTER SYSTEM DROP FOLLOWER`, as above.
3. Delete the PVCs of the FEs that you dropped. `kubectl -n default get pvc` lists them,
   for example with the volume name `fe-meta`:

   ```sh
   kubectl -n default delete pvc fe-meta-doriscluster-sample-fe-3 fe-meta-doriscluster-sample-fe-4
   ```

4. Set `replicas` and `electionNumber` to the new number, and continue.

   ```sh
   kubectl -n default patch doriscluster doriscluster-sample --type=merge -p '{"spec":{"feSpec":{"replicas":3,"electionNumber":3}}}'
   kubectl -n default annotate doriscluster doriscluster-sample apache.org.doris/reconcile-paused-
   ```

#### Half or fewer of the voting FEs remain

Doris is unavailable during this procedure. It needs a persistent volume for the FE
metadata. It also repairs a cluster whose voting FEs were already removed: then pause
the cluster and start with step 3.

1. Stop all writes. Note the `ReplayedJournalId` of the master in `SHOW FRONTENDS`, and
   wait until `fe-0` has reached it. What `fe-0` has not replayed is lost.
2. Pause the cluster, and keep only `fe-0`:

   ```sh
   kubectl -n default annotate doriscluster doriscluster-sample apache.org.doris/reconcile-paused=true --overwrite
   kubectl -n default scale statefulset doriscluster-sample-fe --replicas=1
   kubectl -n default wait --for=delete pod/doriscluster-sample-fe-1 pod/doriscluster-sample-fe-2 --timeout=300s
   ```

3. Let `fe-0` start as the master of a new group. The annotation reaches the container
   after up to two minutes. When the second command shows it, stop the FE process, and
   the container starts again.

   ```sh
   kubectl -n default annotate pod doriscluster-sample-fe-0 selectdb.com.doris/recovery=true --overwrite
   kubectl -n default exec doriscluster-sample-fe-0 -c fe -- grep recovery /etc/podinfo/annotations
   kubectl -n default exec doriscluster-sample-fe-0 -c fe -- /opt/apache-doris/fe/bin/stop_fe.sh
   ```

4. When `fe-0` is the master, remove the annotation at once. Otherwise the next start is a
   recovery again.

   ```sh
   kubectl -n default annotate pod doriscluster-sample-fe-0 selectdb.com.doris/recovery-
   ```

5. Drop the other FEs with `ALTER SYSTEM DROP FOLLOWER`, as above.
6. Check that `fe-0` has all your databases. Then delete the PVCs of the other FEs, for
   example with the volume name `fe-meta`:

   ```sh
   kubectl -n default delete pvc fe-meta-doriscluster-sample-fe-1 fe-meta-doriscluster-sample-fe-2
   ```

7. Set both numbers, and continue.

   ```sh
   kubectl -n default patch doriscluster doriscluster-sample --type=merge -p '{"spec":{"feSpec":{"replicas":1,"electionNumber":1}}}'
   kubectl -n default annotate doriscluster doriscluster-sample apache.org.doris/reconcile-paused-
   ```

## Disaggregated compute group decommission

With `spec.enableDecommission: true`, lowering a compute group's `replicas`
starts a persistent scale-down task. The operator uses MS `get_cluster` node
states to decide when decommission has finished. `SystemDecommissioned` and
`TabletNum` alone are not completion signals across SelectDB Cloud versions.

The operator adopts manual decommission SQL for nodes in the requested scale-down
range. On legacy kernels, FE may already report `SystemDecommissioned=true`
while MS still reports `RUNNING`; the operator waits instead of submitting again.
Manual decommission without a CR replica change does not remove Kubernetes pods.

After MS reports `DECOMMISSIONED`, the operator waits two FE synchronization
periods (at least 20 seconds), using both configured and effective FE settings.
Every registered FE, including observers, must be reachable. The operator checks
FE decommission state before DROP and waits until both MS and all FE views have
removed each target across a further synchronization wait before lowering StatefulSet replicas. MS API errors, unknown
states, changed node identities and DROP failures block scale-down.

Progress is stored in the StatefulSet annotation
`doris.disaggregated.cluster/decommission-action`. No CRD update is needed.
Inspect it and cluster warning events if a task stalls. Keep the replica target
and `enableDecommission` unchanged until the task finishes. A SQL submission
whose outcome is uncertain is not automatically retried; verify the target's
MS/FE state and complete the decommission manually if necessary. Do not clear
an active task annotation to force a retry without checking its recorded targets.
The operator requires network access to the MS administrative HTTP port and each
FE query port, plus permission to inspect FE configuration.
