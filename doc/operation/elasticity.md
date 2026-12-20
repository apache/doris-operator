# Experimental pool autoscaling

Install the CRDs in `config/crd/bases/crds.yaml` with server-side apply and
update the Operator role before upgrading the Operator. `helm upgrade` does
not update CRDs. With the old CRDs the API server drops the `elasticity`
field, and no pool is created. Without the
`dorisscaletargets.autoscaling.doris.apache.org` CRD a pool reports
`Unsupported` and names that CRD; it continues once the CRD exists. Restart
the Operator afterwards so that it also watches the new objects. No existing
pool opts in on upgrade. Keep the target CRD installed until every managed
pool has been released.

A policy belongs in `spec.computeGroups[].elasticity` on a
DorisDisaggregatedCluster or `spec.cnSpec.elasticity` on a DorisCluster.
Helm uses `computeGroupOverrides.<name>.elasticity` and `cnSpec.elasticity`.
Keep the full group list on updates. The classic chart enables the legacy
CN HPA by default. To migrate, pin the old HPA at its live count, align
`replicas`, disable `cnSpec.autoScalingPolicy.enable`, and wait for the old
HPA to disappear before adding the policy.

Start with this fragment in a compute group. Keep its current replica
count in the specified range and set a CPU request for the main container.

```yaml
elasticity:
  mode: Observe
  minReplicas: 2
  maxReplicas: 6
  metrics:
    - type: ContainerResource
      containerResource:
        name: cpu
        container: compute
        target: {type: Utilization, averageUtilization: 65}
  behavior:
    scaleUp:
      stabilizationWindowSeconds: 60
    scaleDown:
      stabilizationWindowSeconds: 1800
  cooldown: 15m
  scaleIn: {enabled: false}
```

For CN, use container `cn`, configure `be_node_role=computation` in
`be.conf`, and verify that every CN is alive and has zero tablets. Check
external query profiles to confirm work reaches the CNs. The new policy
does not manage regular BE, FE, MS or Broker nodes.

## Observe and enable

Check `kubectl get dorisscaletargets,hpa,sts` and the parent field
`status.elasticity.pools`. Each pool has its own target. HPA writes the
recommendation to its scale subresource. The Operator publishes the
StatefulSet selector and observed count. In Observe mode the declared
replica count still controls the workload.

Change to `Auto` to transfer control at the current stable count. Each
action changes one replica. Leave the declared count alone during Auto.
The cooldown starts after the action finishes and defaults to 15 minutes
for compute groups and 5 minutes for CN. A new action requires fresh
metric samples, also after a rollout or restart of the pool. One action can
run per parent. A scale-out goes first: while one pool cools down or waits
for fresh samples with a recommendation above its count, the scale-ins of
other pools show `reason: Queued`.

`maxReplicas` limits scale-out. If you lower it below the live count, the
pool removes members only while scale-in is enabled and fresh demand fits
the smaller count. The status says when a pool stays above `maxReplicas`.
This differs from a plain HPA, which shrinks a workload at once.

`phase: Blocked` and Warning events mean that the Operator needs attention.
Expected waits keep their phase and show the reason: `WaitingForWorkload`,
`WaitingForPods`, `WaitingForRegistration` for a member that became Ready
less than five minutes ago, `WaitingForMetrics`, `WaitingForPerformance`,
`WaitingForDrain` and `WaitingForFESync`. A step without progress for 15
minutes reports `ProgressDeadlineExceeded` with a Warning. When the cluster
controller is blocked, for example by a quota or an invalid group, the pool
quotes its `Reconciled` condition.

`Paused` on a pool that was never taken over keeps it unmanaged:
`phase: Paused`, `reason: NotManaged`, with no target and no HPA.

The Operator rechecks resource metrics through metrics.k8s.io. For custom
and external metrics grant the Operator read access separately to the
specific adapter resources in the workload namespace. For example, the
following additional Role rule allows one external demand metric.

```yaml
- apiGroups: ["external.metrics.k8s.io"]
  resources: ["query_demand"]
  verbs: ["list"]
```

Bind the Role to the Operator service account. The HPA controller also
needs its normal metric permissions and get/update on
`dorisscaletargets/scale`. Use an adapter that returns a single fresh
series for an external metric, scoped by namespace, `cluster` (parent
name) and `pool` (uniqueId or cn). A compute group can use its actual
`compute_group_id` instead of pool. Pod metrics require every selected
Pod. Object metrics support a Service owned by the parent that selects
exactly the pool. Missing series must stay unavailable.

## Test address reuse before allowing a second scale-out

A StatefulSet can reuse an ordinal and DNS name with a different Pod IP.
In a local test with Doris 4.1.5, an existing CN sent BRPC exchanges to
the previous IP after the replacement CN had already registered. A query
failed even though both Pods were Ready and both heartbeats were healthy.
The BE DNS cache refreshes once per minute and keeps the last address
when lookup fails. Extending the cooldown **before** creating the Pod
cannot ensure its new address has propagated.

For this image, keep automatic scale-in off until a full
expand, retire, expand cycle succeeds under concurrent queries. Verify
the new address in peer logs before the new backend accepts traffic. A
separate maintenance change can use the existing `initContainers` field
on the CN spec or compute group to delay registration. The following
example is for a test pool that never scales below one and uses a
headless Service with `publishNotReadyAddresses: true`.

```yaml
initContainers:
  - name: wait-for-peer-dns
    image: apache/doris:be-4.1.5
    command:
      - /bin/sh
      - -ec
      - |
        case "$(hostname)" in *-0) exit 0;; esac
        sleep 90
    securityContext:
      runAsNonRoot: true
      runAsUser: 65534
      runAsGroup: 65534
      allowPrivilegeEscalation: false
      capabilities: {drop: ["ALL"]}
    resources:
      requests: {cpu: 10m, memory: 16Mi}
      limits: {cpu: 100m, memory: 64Mi}
```

This changes the Pod template and delays restarts as well as scale-out.
The Operator never inserts the delay automatically. Preserve other init
containers when editing the list. Measure DNS publication, negative
caching, peer refresh and scheduling in the actual deployment. A fixed
wait alone cannot prove that every peer has refreshed its cache.

## Before enabling scale-in

Validate the exact Doris image, FE membership, metrics endpoints and
storage lifecycle in staging. Only enable scale-in for pools where new
writes go through FE scheduling. Exclude fixed direct-to-BE clients.
Confirm spare capacity, failure domains and query completion independently.
The Operator checks registration, advancing heartbeats, fragments, load
channels, Stream Load and WAL. It cannot follow a complete client request
across distributed query stages or prove that an external router drained.
Keep scale-in off if these conditions cannot be verified. If work comes
back to a retiring backend after it was idle, FE no longer schedules that
backend, so a client may be writing to it directly. This includes a Stream
Load that starts and ends between two checks: the Operator compares the
backend's `streaming_load_requests_total`. The pool then reports
`DirectTrafficSuspected` and continues only after five minutes without any
work. Stop such clients. Detection is only a safety net: it sees work
that arrives while the Operator watches the drain.

A decommission that someone submits by hand cannot be cancelled on a
compute group: Doris in shared-storage mode rejects `CANCEL DECOMMISSION`.
The Operator never takes over, widens or cancels it.

Set `scaleIn.enabled` to true only after these checks. Automatic compute
group removal always uses MS decommission and all registered FE views,
including when `enableDecommission` is false. CN requires automatic backend
removal after decommission and waits for scheduling to stop before
submission. Stopping and restoring CN scheduling needs NODE privilege. The
Operator shows a failed statement in the pool status and sends it again.
To cancel before submission, set the mode to `Paused`. The Operator then
restores scheduling. Allow access to FE SQL, MS management HTTP for
compute groups, BE HTTP metrics and BRPC bvars. Investigate uncertain
submissions using the persisted action, FE audit log and MS state. If a
compute group DECOMMISSION was recorded but neither MS nor FE shows it, for
example because the Operator stopped in between, the pool reports
`SubmissionUnknown` and names the statement. The Operator never sends it
again: if the FE audit log does not contain it, submit it once by hand and
the step continues. Never clear an action or force-delete its Pod to
bypass a wait.

Compute groups follow the Doris balance policy. `warmup.mode` defaults
to `FollowDoris`. Neither this mode nor `Disabled` sends extra warmup SQL.
For `Explicit`, give the management identity USAGE on the group and SELECT
on each table. Specify up to 32 entries in `warmup.tables`, each with
`database`, `table` and optionally `partition`. Check byte budgets before
use. Expansion runs one job at a time and waits for its recorded JobId.
The Operator observes tablet counts over three minutes. Verify the
rebalancer and data placement separately, especially for colocated tables.
The Operator never submits a job twice. If the job is cancelled, fails or
disappears, or if a submission has no recorded JobId, the pool reports
`WarmupFailed` or `SubmissionUnknown`. Set the mode to `Paused` to end the
step at its new count without the remaining warmup. An event records this,
and you can then release the pool or return to `Auto`.

Optional `warmup.verifyPerformance` requires a trusted external metric
`doris_compute_group_performance_verified` selected by cluster and
compute_group_id. Grant the Operator `list` on it like the other external
metrics. Publish 1 only for a complete successful window per your P95,
error and remote-read budgets. Omit the series on missing data. A missing
or old window is a wait (`WaitingForPerformance`), including a metrics API
that answers 404 because no series of the metric exists. A value other
than 1 or another metrics API error, such as a missing permission, blocks
the pool with `WarmupUnverified`. This check gates further actions. It does not roll
back a completed step.

## Release before removing a group or downgrading

1. Set mode to `Paused`. Wait for the HPA to disappear and the action to finish.
2. Set the declared count in the parent and deployment source to the live
   count. Wait for `releaseReady: true`.
3. Remove the policy. Verify that the pool record, target and
   `autoscaling.doris.apache.org/managed-pool` annotation on the StatefulSet
   have disappeared before changing manual replicas or reverting the binary.

An early removal can produce `ReleaseBlocked`. Restore the same pool key
and policy, then follow the release steps. Resolve any unexpected changes
of Pod, backend or workload identity before continuing.

A retirement stops for good when its member changes during the step: a new
Pod UID, a restarted container, a new BackendId or endpoint, or a change of
a retained member. The message names the ordinal and Pod and shows the
recorded and the current values. The Operator sends no further SQL for this
step. Check the backend in `SHOW BACKENDS`, the MS node list for compute
groups, and the Pod's restarts before you decide how to finish the
retirement by hand.
