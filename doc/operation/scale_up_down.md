# Scale a Doris cluster

For a `DorisCluster` with integrated storage and compute, **decommission a BE
in Doris before reducing `spec.beSpec.replicas`**. The Operator can remove
Pods before their data has moved. See [Manual scale-in](#manual-scale-in).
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
before removing this section. This cleanup skips FE PVC recycling.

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
directly.

### Remove one BE

The example reduces `doriscluster-sample` in `default` from four BEs to
three. Keep the desired count at four until step 4. Repeat the entire
procedure for each further reduction.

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
   SHOW PROC '/statistic';
   ADMIN SHOW FRONTEND CONFIG LIKE 'drop_backend_after_decommission';
   ```

   Record the target's `BackendId`, host and `HeartbeatPort`. Confirm its
   FQDN or current Pod IP matches exactly one row. Verify the remaining
   BEs have space and satisfy replica placement and tag requirements. For
   example, two BEs cannot host three replicas of a tablet.

2. **Start data migration.** Replace the example address with the exact
   host and heartbeat port recorded above. Keep the BE running.

   ```sql
   ALTER SYSTEM DECOMMISSION BACKEND "doriscluster-sample-be-3.doriscluster-sample-be-internal.default.svc.cluster.local:9050";
   ```

3. **Wait for Doris to finish.** Repeat `SHOW BACKENDS` and
   `SHOW PROC '/statistic'`. `SystemDecommissioned=true` means retirement
   has started. Watch `TabletNum` fall. With automatic removal enabled,
   wait for the recorded member to disappear and verify the retained BEs
   and replicas are healthy. Recheck for a new registration at the same
   address. A zero tablet count alone is insufficient.

   If automatic removal is disabled, stop here until the database
   administrator has verified migration and completed member removal
   according to the installed Doris version. If migration stalls, check
   capacity, placement and unfinished transactions. Do not force a drop.
   To abort an active decommission while the same BE is still registered,
   use `CANCEL DECOMMISSION BACKEND "host:heartbeat_port";` with the recorded
   endpoint and verify recovery. See [Doris scaling](https://doris.apache.org/docs/3.x/admin-manual/cluster-management/elastic-expansion/).

4. **Reduce the desired count by one.** Only proceed after confirming the
   target is still absent. This patch checks the starting count.

   ```sh
   kubectl -n default patch doriscluster doriscluster-sample --type=json -p='[{"op":"test","path":"/spec/beSpec/replicas","value":4},{"op":"replace","path":"/spec/beSpec/replicas","value":3}]'
   kubectl -n default get sts doriscluster-sample-be
   kubectl -n default get pods -o wide
   ```

   Wait for `be-3` to terminate and all three retained Pods to become
   ready. Recheck membership and replica health in Doris. Keep the PVCs
   until recovery is no longer necessary. If you already reduced the count
   prematurely, protect the volumes and have the administrator check the
   original member identities and remaining replicas before recovery.

### Remove one FE Observer

Use `SHOW FRONTENDS;` to match every FE Pod to its actual role. For four
FEs and `electionNumber: 3`, continue only if `fe-3` is the sole Observer
and the three voting FEs are healthy. Stop on stale, missing or ambiguous
records. Do not reduce `electionNumber` to remove a voter.

```sh
kubectl -n default patch doriscluster doriscluster-sample --type=json -p='[{"op":"test","path":"/spec/feSpec/replicas","value":4},{"op":"replace","path":"/spec/feSpec/replicas","value":3}]'
```

The Operator uses its management login to drop the Observer before
reducing the StatefulSet. Do not submit a second drop. Verify `fe-3` is
gone from both Kubernetes and `SHOW FRONTENDS`, the retained FEs are alive,
and there is one master. On failure, check cluster events and credentials
before retrying.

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
