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
`DorisDisaggregatedCluster`. The first `electionNumber` FEs of a new cluster vote: they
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
Doris before it replaces an FE that works. Until then, a new image or new resources are
saved, but do not reach the FE Pods.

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

1. [Pause](operator_upgrade_control.md#pause-a-cluster) the cluster, and reduce the StatefulSet. This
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

### Change the role of an FE

An FE gets its role when it joins: it votes if the number in its Pod name is lower than
`electionNumber`. A later change of `electionNumber` does not change the role. In a
`DorisDisaggregatedCluster`, `electionNumber` has to match the number of voting FEs.
Otherwise, the Operator does not replace FEs, and the message of the `Reconciled`
condition names the FEs that vote. Either set `electionNumber` to their number, or let the
FEs join again with the new role.

For example, only `fe-0` votes in a cluster that was created without `electionNumber`. To
let three FEs vote:

1. Set both numbers. `fe-2` joins as a voting FE if the cluster had only two FEs.

   ```sh
   kubectl -n default patch dorisdisaggregatedcluster test-disaggregated-cluster --type=merge -p '{"spec":{"feSpec":{"replicas":3,"electionNumber":3}}}'
   ```

2. When all FEs are alive in `SHOW FRONTENDS`, drop an observer whose number is lower than
   `electionNumber`, with its `Host` and `EditLogPort`. Doris refuses this during the first
   five minutes after the FE joined.

   ```sql
   ALTER SYSTEM DROP OBSERVER "test-disaggregated-cluster-fe-1.test-disaggregated-cluster-fe-internal.default.svc.cluster.local:9010";
   ```

3. Delete its PVCs, if it has any, and its Pod. `kubectl -n default get pvc` lists them, for
   example with the volume name `fe-meta`:

   ```sh
   kubectl -n default delete pvc --wait=false fe-meta-test-disaggregated-cluster-fe-1
   kubectl -n default delete pod test-disaggregated-cluster-fe-1
   ```

4. The FE joins again and votes. When `SHOW FRONTENDS` lists it as alive with the Role
   `FOLLOWER`, repeat steps 2 and 3 for the next observer.

## Disaggregated compute group decommission

To remove BEs from a compute group of a `DorisDisaggregatedCluster`, lower its
`replicas`. The Pods with the highest numbers leave. The Operator also removes their
BEs from Doris, so the management account needs `NODE_PRIV`, as in the
[management account guide](initial_password.md).

| `spec.enableDecommission` | How the BEs leave |
| --- | --- |
| `false`, the default | One BE after the other finishes its running work and stops. |
| `true` | The BEs first [hand their work over](#hand-the-work-over) to the BEs that stay. This takes about 90 seconds for idle BEs. |

With `replicas: 0`, all BEs leave in the default way, because none stays to take over
the work.

### Hand the work over

With `enableDecommission: true`, the Operator does these steps:

1. It waits until a BE that stays is ready.
2. It runs `ALTER SYSTEM DECOMMISSION BACKEND` for the BEs that leave. Doris moves
   their tablets, and waits for the loads that began before.
3. When the meta service reports `DECOMMISSIONED`, the Operator waits for two
   synchronization periods of the FE, and runs `ALTER SYSTEM DROPP BACKEND`.
4. When the BEs have been gone from Doris for two periods, it lowers the count of the
   StatefulSet.

Two periods are at least 20 seconds. If you change `cloud_cluster_check_interval_second`,
set it in `fe.conf`, because the Operator reads the period there. The Operator needs
access to the query port of the FEs and to the `brpc_listen_port` of the meta service.

If a statement has no effect after two periods, the Operator sends it again. If you
decommissioned the BEs yourself before you lowered the count, the Operator continues
from there.

You can change the cluster during a scale-in:

- **Another count.** Doris cannot take back a decommission. If you raise the count
  again, a BE whose decommission has begun leaves first. Then the Operator adds a new
  one. The event `ScaleInFinishesFirst` tells you about it.
- **Another change of the group, such as a new image.** It waits for the end of the
  decommission. It goes first if the decommission cannot continue, or takes more than
  ten minutes.

### If the count does not change

The `Reconciled` condition says what the Operator waits for:

```sh
kubectl -n default get dorisdisaggregatedcluster test-disaggregated-cluster \
  -o jsonpath='{.status.conditions[?(@.type=="Reconciled")].message}'
```

The Operator applies the other changes of the group, and continues with the count when
the cause is gone. You can also set the old count again.

| The message contains | What to do |
| --- | --- |
| `cannot ask Doris about its backends` | Correct the login or the connection. The message has the answer of Doris. No BE has stopped. |
| `the FE does not list any of them yet` | Wait about ten seconds. If the message stays, restart the Pods of the group, so that the BEs join Doris. |
| `needs a running backend to take over the work` | Repair the Pod that the message names, for example with more memory for the group. |
| `has not decommissioned a backend` | Read the answer of Doris in the message, such as a missing privilege. The Operator sends the statement again. |
| `still moves the work of a backend` | Wait. The message says how many tablets are left, or that earlier loads have not ended. |
| `does not report the end of a decommission` | The BE has no tablets left. If no load writes to it any more, run the `DROPP` statement in the message. |

### After an upgrade from Operator 26.0.1

With `enableDecommission: true`, Operator 26.0.1 did not always finish a scale-in. If
the count was then set back, the Pods are ready, but Doris gives no work to some of
them.

When the new Operator starts, it looks once for such BEs in the groups that have
`enableDecommission: true`. It removes them from Doris and restarts their Pods, so that
they join again. The event `RetiredBackendRejoins` names the Pods. The Operator treats
BEs that you decommissioned by hand in the same way. To remove a BE, lower the count.

Without decommission, earlier releases could leave a ready Pod whose BE is missing in
`SHOW BACKENDS`, if the count was set back during a scale-in. Delete such a Pod. Its BE
joins Doris when the new Pod starts.

### Spelling of a compute group ID

A `uniqueId` with a hyphen and one with an underscore, such as `cg-1` and `cg_1`, name
the same compute group in Kubernetes and in Doris. Do not use both, and do not change
the spelling of a group that runs. If it changes, the Operator leaves the group as it is,
and the `Reconciled` condition says which `uniqueId` to set.
