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
and use both the desired main container image and the StatefulSet's update
revision. The comparison uses the StatefulSet generation, not the CR generation:
a later FE-only patch does not require another BE rollout.

Graceful compute-group rollouts must also finish their existing graceful action.
OnDelete rollouts are checked using individual Pod revisions rather than
`currentRevision == updateRevision`, which can remain false after an OnDelete
rollout is complete. Groups intentionally scaled to zero do not require Pods.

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
  revision and image, including replacements that are still starting.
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

## Master-aware FE updates in DorisDisaggregatedCluster

For two or more FE Pods, the operator uses an `OnDelete` StatefulSet.
Switching the strategy alone leaves running Pods in place. A change to the
Pod template, including an image change or a configuration change that alters
the rendered template, creates a new revision. The operator replaces one
outdated Pod at a time in this order.

1. Observers, highest ordinal first.
2. Voting followers, highest ordinal first.
3. The current master, if it still needs an update.

For example, with four FEs, `electionNumber: 3` and `fe-1` as master, the
order is `fe-3 → fe-2 → fe-0 → fe-1`. An election can change the order.
The operator reads `SHOW FRONTENDS` on the master again before deleting
each Pod. It checks Pod ownership, readiness, membership and voting roles.
The delete is conditional on the original Pod UID and resource version.

Plan for a metadata write interruption during master shutdown and election.
A majority of healthy voters allows an election, but clients can still lose
connections or fail to reach the master while the old process shuts down.
Verify the outcome of an interrupted operation before retrying it.

### Before updating

- Persist the configured FE `meta_dir` with `persistentVolume` or
  `persistentVolumes`. A log PVC alone is insufficient. For an existing
  `emptyDir` deployment, plan a metadata migration before updating. The
  operator pauses automatic replacement to avoid discarding metadata.
- Use at least three voters for a highly available rollout. Two voters cannot
  retain a majority when one stops, so the operator blocks automatic replacement.
  With one voter and any number of observers, expect downtime when the sole
  voter restarts. A single FE Pod retains the native rolling update strategy.
- The operator needs SQL access to the FE Service and the elected master.
  The management user must be able to run `SHOW FRONTENDS`.
- The default Pod termination grace period is 330 seconds. A shorter positive
  `grace_shutdown_wait_seconds` override is honored and produces a
  `ShortFEGracePeriod` warning. Allow enough time for active queries and FE
  shutdown. The existing Pod's grace period applies when it is deleted.

### Tracking progress and recovery

The operator records the selected Pod UID, revision, master, cluster ID,
start time and a fixed master journal position in the StatefulSet annotation
`doris.disaggregated.cluster/fe-graceful-action`. This survives an operator
restart. Before stopping a voter, the operator waits for voters to reach
the recorded position. It takes a fresh position for each selection,
including the final handoff. Writes can continue during catch-up.

The replacement must have a new UID, the target revision and a Ready Pod.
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
progress. There is no timeout that skips an unhealthy member. Scale and
template changes normally wait for the current revision to finish. If a
replacement fails to start, for example due to an image pull error, correct
or revert the FE image in the cluster spec. The operator can retry that
failed ordinal while retaining its original rejoin checks. A running FE
that fails to rejoin needs diagnosis before the rollout can proceed.
