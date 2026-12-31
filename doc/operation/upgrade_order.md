# Backend-first image updates

For an existing FE StatefulSet, the operator defers an FE image change until
backends have reached their current desired images and are Ready:

- `DorisCluster`: the BE StatefulSet and all expected BE Pods.
- `DorisDisaggregatedCluster`: every compute group and all its expected BE Pods.

Users can update FE and BE images in one CR patch, or submit the BE patch first
and the FE patch later. The check uses the complete current CR and actual
workloads, so it also works after an operator restart.

Before updating FE, the backend StatefulSet must contain the desired main
container image and replica count, and its controller must have observed its
current generation. Each expected Pod must be Running, Ready, not terminating,
and use the StatefulSet's update revision. The image of the Pod itself does not
count, because an admission webhook can change it, for example to the address of a
mirror. The comparison uses the StatefulSet generation, not the CR generation:
a later FE-only patch does not require another BE rollout.

Graceful compute-group rollouts must also finish their existing graceful action.
OnDelete rollouts are checked using individual Pod revisions rather than
`currentRevision == updateRevision`, which can remain false after an OnDelete
rollout is complete. Groups intentionally scaled to zero do not require Pods.

FE does not wait in these cases:

- So many of the voting FEs cannot start that the others have no majority. The
  backends cannot become Ready before FE does. For example, a wrong image keeps all
  three FEs from starting. You correct it, and update the image of BE in the same
  patch. The operator updates FE first, and then BE.
- The StatefulSet of a backend does not exist yet. Its first Pods start with the
  desired image.
- A backend Pod fails after all Pods of its StatefulSet were Ready with the newest
  settings, for example because its disk is full. A Pod that does not become Ready with
  the new image holds FE back, and the event names it with the reason.

The operator replaces the FEs that do not run all at once after a correction, because
they can need each other for a majority. An FE that has run needs its metadata on a
persistent volume for that.

While FE waits, backend reconciliation and FE Service repair continue. The
operator emits a Normal `WaitBackendUpgrade` event naming the blocking backend
or Pod and retries after five seconds, even if the old workloads still appear
healthy in CR status:

```sh
kubectl --namespace <namespace> get events \
  --field-selector reason=WaitBackendUpgrade
```

An absent FE StatefulSet uses the existing creation/recovery path and retains
the FE-before-BE startup dependency. When the FE StatefulSet already has the
desired image, ordinary configuration changes, scaling, restart handling, and
repair retain their existing behavior. If an FE
image change and other FE changes are submitted together, the FE StatefulSet
changes wait together; Services can still be repaired.

Use a distinct image tag or digest for each version. Replacing the contents of
an unchanged tag is not an image-reference change and cannot trigger this gate.
The gate also applies to image-reference changes used for rollback. It does not
cancel an FE rollout that has already been submitted before a later BE change.

This ordering check establishes Kubernetes rollout readiness. It does not
validate Doris version compatibility or provide uninterrupted service for
single-replica components; application health checks remain the responsibility
of the upgrade caller and the existing Doris probes/graceful rollout logic.

## Check rollout completion in DorisDisaggregatedCluster

Install the matching CRD before upgrading the Operator so that the API
server stores the new `status.computeGroupStatuses[].updatedReplicas` field.
An older revision can still serve traffic. For example, three ready Pods
with one updated Pod means two replacements are still pending.

- `availableReplicas` counts running, ready Pods owned by the StatefulSet
  that are not terminating. `updatedReplicas` counts Pods on its target
  revision, including replacements that are still starting.
  An omitted count is zero.
- `cgAvailableCount` counts groups with at least one ready Pod.
  `cgFullAvailableCount` counts groups that reached Ready. An unfinished
  rollout keeps an otherwise green cluster yellow. The existing red
  thresholds for unavailable components still apply.
- `Reconciled` describes the Operator's attempt to apply the spec.
  `RolloutComplete` also waits for the StatefulSet controllers, the target
  Pods, and any outstanding graceful replacements. A group scaled to zero
  needs no serving Pods once its StatefulSet has converged.

For a spec update, check that `RolloutComplete` is True **and** that its
`observedGeneration` matches the generation you requested. Immediately
after a patch the API can still serve the previous generation's status.
The following check exits successfully only for the current generation.

```sh
kubectl -n "$namespace" get ddc "$cluster" -o json |
  jq -e '.metadata.generation as $g | any(.status.conditions[]?;
    .type == "RolloutComplete" and .status == "True" and .observedGeneration == $g)'
```

During an update, inspect the condition reason and message. `Progressing`
indicates an outstanding step. `Blocked` names a problem preventing the
update. `Unknown` with reason `ObservationFailed` means the Operator could
not confirm the result and will retry. For changes outside the spec such
as a ConfigMap edit, verify that the expected template reached the
StatefulSet before relying on its rollout status. Such changes can leave
the cluster generation unchanged.

## Updates of a compute group in DorisDisaggregatedCluster

The operator replaces the BEs of a compute group one after another. It begins with those
that do not serve, and goes on with the highest number. A BE that serves gets up to
`grace_shutdown_wait_seconds` to finish its queries and loads. The operator replaces the
next one when FE reports the new BE alive, and the new Pod has been Ready for 30 seconds. If its
container has exited before, the Pod has to be Ready for 2 minutes.

If a new BE does not come up, the update stops, and the other BEs keep running. The
`Reconciled` condition then has the reason `ComputeGroupRolloutBlocked`. For example, you
set an image that does not exist for a group of three BEs:

```text
spec.computeGroups[cg1]: test-disaggregated-cluster-cg1-2 does not come up: container compute is waiting (ImagePullBackOff). The rollout goes on when it does, or when you correct the compute group or its ConfigMaps. The other nodes keep running until then
```

Correct the setting or undo the change. The operator then replaces this BE again and goes
on with the others. You do not have to delete a Pod.

The update also stops in these cases:

- The container of a new BE exits more than twice, or its Pod is not Ready after 400 seconds.
- Kubernetes cannot create the new Pod, for example because of a quota.
- FE does not report the new BE alive within 400 seconds, or the operator cannot ask FE.

A change of `replicas` waits until the update is complete.

## Master-aware FE updates in DorisDisaggregatedCluster

For two or more FE Pods, the operator uses an `OnDelete` StatefulSet.
Switching the strategy alone leaves running Pods in place. A change to the
Pod template, including an image change or a configuration change that alters
the rendered template, creates a new revision. The operator replaces one
outdated Pod at a time in this order.

1. Observers, highest ordinal first.
2. Voting followers, highest ordinal first.
3. The current master, if it still needs an update.

For example, with four FEs, of which `fe-3` is an observer and `fe-1` the
master, the order is `fe-3 → fe-2 → fe-0 → fe-1`. An election can change the order.
The operator reads `SHOW FRONTENDS` on the master again before deleting
each Pod. It checks Pod ownership, readiness, membership and voting roles.
The delete is conditional on the original Pod UID and resource version.

Plan for a metadata write interruption during master shutdown and election.
A majority of healthy voters allows an election, but clients can still lose
connections or fail to reach the master while the old process shuts down.
Verify the outcome of an interrupted operation before retrying it.

### Before updating

- Persist the configured FE `meta_dir` with `persistentVolume` or
  `persistentVolumes`. A log PVC alone is insufficient. For FEs that exist
  without such a volume, see
  [FEs without a persistent volume](#fes-without-a-persistent-volume).
- Use at least three voters for a highly available rollout. With one or two
  voters, Doris has no majority while a voter restarts, so expect downtime. A
  single FE Pod with a persistent volume retains the native rolling update strategy.
- Set `electionNumber` to the number of FEs with the Role `FOLLOWER` in
  `SHOW FRONTENDS`. It does not change the role of an FE that has joined. If the
  numbers differ, the operator names the FEs and waits. See
  [Change the role of an FE](scale_up_down.md#change-the-role-of-an-fe).
- The operator needs SQL access to the FE Service and the elected master.
  The management user must be able to run `SHOW FRONTENDS`.
- The default Pod termination grace period is 330 seconds. A shorter positive
  `grace_shutdown_wait_seconds` override is honored and produces a
  `ShortFEGracePeriod` warning. Allow enough time for active queries and FE
  shutdown. The existing Pod's grace period applies when it is deleted.

### Tracking progress and recovery

The operator records the selected Pod UID, master, cluster ID, start time
and a fixed master journal position in the StatefulSet annotation
`doris.disaggregated.cluster/fe-graceful-action`. This survives an operator
restart. Before stopping a voter, the operator waits for voters to reach
the recorded position. It takes a fresh position for each selection,
including the final handoff. Writes can continue during catch-up.

The replacement must have a new UID and a Ready Pod.
The master must report a different FE start time, `Alive=true`, `Join=true`
and replay through the saved position. `Join` does not matter for an observer,
because Doris can list a running observer with `Join=false`. This check includes
the last Pod.
Until then, `status.feStatus.phase` stays `GracefulRolling`. Check the
`Reconciled` condition for `WaitFERollout` or `FERolloutBlocked` and the
events for replacement order.

```sh
kubectl -n <namespace> describe dorisdisaggregatedcluster <name>
kubectl -n <namespace> get pods -L controller-revision-hash
kubectl -n <namespace> get events --field-selector reason=GracefulPodDeleted
```

Missing or ambiguous membership, SQL failures or a lagging voter pause
progress. There is no timeout that skips an unhealthy member.

You can change the FE settings again during an update, for example to undo the
change. The operator goes on with the newest settings, and replaces an FE a second
time if needed. Only a change of `replicas` waits until the update is complete.

If an FE cannot start with the new settings, for example due to an image pull
error, the operator does not touch the FEs that work. The message of the
`Reconciled` condition names the FE and the reason. Correct or revert the setting in
the cluster spec or the ConfigMap. The operator then first replaces all FEs that do
not run. It does not wait for `SHOW FRONTENDS` in between, because these FEs can need
each other for a majority. A running FE that fails to rejoin needs diagnosis before
the rollout can proceed.

### FEs without a persistent volume

Without a persistent volume at `meta_dir`, an FE loses its metadata with its Pod: the
databases, tables and users. The new Pod has to copy them from the master. If `fe-0` does not
find a master within 30 seconds, it starts a new, empty cluster, and clients that reach it
miss all databases. The operator therefore does not replace an FE that runs without a
volume, also if it is the only one, and `Reconciled` has the reason `FERolloutBlocked`. Do
not delete such Pods without the steps below, and do not
[return to Operator 26.0.1](operator_rollback.md), which can replace all of them. An FE that
has never started has no metadata, and the operator replaces it as usual.

We recommend a volume in test and production environments alike. Kubernetes cannot add
one to the FEs of an existing cluster. Create a new cluster with `persistentVolume`, copy
your data to it, and delete the old one.

To apply a change to a cluster without volumes, replace its FEs yourself. At any time, more
than half of the voting FEs have to be alive, so this needs three voting FEs. The steps use
`test-disaggregated-cluster` in `default`.

1. Compare the revision of each FE Pod with the newest one. Only FEs with another revision
   need the following steps.

   ```sh
   kubectl -n default get sts test-disaggregated-cluster-fe -o jsonpath='{.status.updateRevision}{"\n"}'
   kubectl -n default get pods -L controller-revision-hash
   ```

2. Check in `SHOW FRONTENDS` that all FEs are alive, and that three have the Role
   `FOLLOWER`. If fewer have it, set both numbers. The new FEs join without a restart
   of the others. Then let the observers among the first three FEs vote, with the steps in
   [Change the role of an FE](scale_up_down.md#change-the-role-of-an-fe). This replaces
   them too.

   ```sh
   kubectl -n default patch dorisdisaggregatedcluster test-disaggregated-cluster --type=merge -p '{"spec":{"feSpec":{"replicas":3,"electionNumber":3}}}'
   ```

3. Replace each FE that is not the master, one after the other. First drop it from Doris,
   with the `Host` and `EditLogPort` from `SHOW FRONTENDS`. Use `DROP OBSERVER` for an observer.

   ```sql
   ALTER SYSTEM DROP FOLLOWER "test-disaggregated-cluster-fe-2.test-disaggregated-cluster-fe-internal.default.svc.cluster.local:9010";
   ```

   Doris refuses this during the first five minutes after the FE joined. Only if the
   statement succeeds, delete the Pod at once:

   ```sh
   kubectl -n default delete pod test-disaggregated-cluster-fe-2
   ```

   Go on with the next FE when `SHOW FRONTENDS` lists this one again with `Alive` and
   `Join` `true`, and its Pod is Ready.
4. The master is the last one. Stop its FE process, for example in `fe-0`. The container
   starts again and keeps the metadata, and another FE becomes the master. The command ends
   with `exit code 137`, because the container stops with the process.

   ```sh
   kubectl -n default exec test-disaggregated-cluster-fe-0 -c fe -- /opt/apache-doris/fe/bin/stop_fe.sh
   ```

   When `SHOW FRONTENDS` lists another FE as the master and all FEs are alive, replace this
   FE as in step 3.
