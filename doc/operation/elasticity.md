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
HPA to disappear before adding the policy. A CN with both settings is a
configuration problem: `Reconciled` reports `InvalidConfiguration`, and the
CNs stay as they are until you remove one of them. Keep
`cnSpec.autoScalingPolicy.enable: false` in your values after you remove
`elasticity`: the chart default `true` creates the legacy HPA again.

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

The Operator sends SQL as the cluster's management identity (`adminUser`,
`authSecret` or `authSecretProviderClass`). Use `root`, or give that
identity both ADMIN_PRIV and NODE_PRIV. With Doris 4.1.5, the Operator
reads FE configuration with `ADMIN SHOW FRONTEND CONFIG` before it takes
over a pool, which needs ADMIN_PRIV. In a local test, an identity with
NODE_PRIV and USAGE on the group, but without ADMIN_PRIV, left the pool
`Blocked` with `SafetyCheckFailed` and FE's `Access denied` message before
the Operator changed anything. NODE_PRIV is needed to stop and restore CN
scheduling and to decommission backends. An account created only with
NODE_PRIV, as in the [management account guide](initial_password.md), is not
enough for elasticity.

The Operator reads the management login again before each operation. When
the Secret cannot be read or FE rejects the login (MySQL 1045), the pool
reports `Blocked` with `SafetyCheckFailed` and the reason, sends no further
SQL and never falls back to another login. After the login is fixed, the
pool continues by itself, and a step that was already retiring a member
continues with the same action.

## Observe and enable

Check `kubectl get dorisscaletargets,hpa,sts` and the parent field
`status.elasticity.pools`. Each pool has its own target. HPA writes the
recommendation to its scale subresource. The Operator publishes the
StatefulSet selector and observed count. In Observe mode the declared
replica count still controls the workload.

Change to `Auto` to transfer control at the current stable count. Each
action changes one replica. Leave the declared count alone during Auto. If
somebody deletes the StatefulSet, the Operator creates it again with the last
count of the pool. The cooldown starts after the action finishes and defaults
to 15 minutes for compute groups and 5 minutes for CN. A new action requires
fresh metric samples, also after a rollout or restart of the pool.

Each pool scales out on its own. A new member that cannot start in one
compute group does not hold back the other groups. Members leave a cluster
one at a time: while a backend leaves one pool, the scale-ins of the other
pools show `reason: Queued`. They go on once the StatefulSet has the lower
count, or if that step needs attention.

`maxReplicas` limits scale-out. If you lower it below the live count, the
pool removes members only while scale-in is enabled and fresh demand fits
the smaller count. The status says when a pool stays above `maxReplicas`.
This differs from a plain HPA, which shrinks a workload at once.

`phase: Blocked` and Warning events mean that the Operator needs attention.
Expected waits keep their phase and show the reason: `WaitingForWorkload`,
`WaitingForPods`, `WaitingForRegistration` for a member that became Ready
less than five minutes ago, `WaitingForMetrics`, `WaitingForBalance`,
`WaitingForDrain` and `WaitingForFESync`. A step without progress for 15
minutes reports `ProgressDeadlineExceeded` with a Warning that names what the
step waits for. See
[Leave a step that does not go on](#leave-a-step-that-does-not-go-on).

The HPA keeps a recommendation during its stabilization window, under a rate
policy and while the load is close to the target. Fresh samples may not
support a step then: the pool waits with `WaitingForMetrics` and keeps its
count. It waits in the same way while samples are missing or too old. It
blocks when the metrics API refuses the request, for example because of a
missing permission.

When the cluster is not ready, the pool waits with `WaitingForCluster` and
says why: the cluster controller has not reconciled the current generation or
is blocked, for example by a quota or an invalid setting of this pool (the
pool quotes the `Reconciled` condition), a PVC permission migration of this
pool is in progress, or the meta service or the FEs of a
DorisDisaggregatedCluster are not ready. What only other components wait for
does not count. While the `VolumeExpansion` condition reports
`ExpansionBlocked` for the pool's StatefulSet or one of its claims, the
cluster controller does not create new members, so the pool does not start
a scale-out and waits with `WaitingForCluster`; scale-in still works. If the
cluster controller refuses a step that already started, before it adds a
member, the step ends with a Warning event `ElasticityStepRefused` and the
pool waits for two minutes before it plans again.

While a new member is Pending, the message names the Pod, the scheduler's
reason, a Pending PVC with its StorageClass (and whether that StorageClass
exists) and the latest Warning event of the claim, such as
`ProvisioningFailed`. Reading these needs the `get` and `list` permissions on
events and `get` on StorageClasses that the Operator's ClusterRole grants; a
single-namespace installation cannot read StorageClasses. During a change of
`mode`, the pool shows `phase: SwitchingMode` until the HPA and scale target
of the old mode are removed.

Events about a pool use the reason `Elasticity` followed by the phase, for
example `ElasticityWaitingForDrain`; the message names the pool, the step
and the reason. `ProgressDeadlineExceeded` therefore appears in the message
of a Warning event, not as its reason: alert on Warning events of the
cluster rather than on that reason. A step records about five events.
Elasticity events have their own recorder, which allows 60 events per
cluster and event type and then one every 10 seconds, so a series of steps
does not exhaust the budget of the cluster controller's events or lose its
own. The pool status remains the complete record of a step.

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

A custom metric uses the resource `pods/<metric>` for a `Pods` metric and
`services/<metric>` for an `Object` metric on a Service:

```yaml
- apiGroups: ["custom.metrics.k8s.io"]
  resources: ["pods/query_load", "services/query_load"]
  verbs: ["get", "list"]
```

Bind the Role to the Operator service account. The HPA controller also
needs its normal metric permissions and get/update on
`dorisscaletargets/scale`. The HPA reads the live count from the
DorisScaleTarget status, which the Operator writes. Before each step the
Operator checks with a server-side dry run that it can still update
`dorisscaletargets/status`; without that permission the pool is `Blocked`
with the reason `PermissionDenied` and the count does not change. Use an
adapter that returns a single fresh series for an external metric, scoped
by namespace, `cluster` (parent name) and `pool` (uniqueId or cn). A
compute group can use its actual `compute_group_id` instead of pool. Pod
metrics require every selected Pod. Object metrics support a Service owned
by the parent that selects exactly the pool. Missing series must stay
unavailable.

With several metrics, the HPA follows the one that asks for the most
replicas: any metric can start a scale-out, and a scale-in needs all of
them to allow it. A condition that combines signals, for example high CPU
and a long queue at the same time, holds only as the single metric of the
policy. Compute it in the metrics adapter as one external metric. Another
metric next to it turns the combination into "either".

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
Keep scale-in off if these conditions cannot be verified. FE sends no loads
to a retiring backend, and no queries to a retiring CN. If such work comes
back after the backend was idle, a client may be sending it directly. This
includes a Stream Load that starts and ends between two checks: the Operator
compares the backend's `streaming_load_requests_total`. The pool then reports
`DirectTrafficSuspected` and continues only after five minutes without such
work. Stop these clients. Detection is only a safety net: it sees work
that arrives while the Operator watches the drain.

In a compute group, FE goes on sending query fragments that read no tablets
to a retiring backend, for example those of `INSERT INTO ... VALUES`. The
Operator waits up to five minutes for running fragments. It then removes the
backend from Doris, so that it gets no new ones. The BE finishes the others
when it stops, by default within two minutes. Queries that take longer fail.

A decommission that someone submits by hand cannot be cancelled on a
compute group: Doris in shared-storage mode rejects `CANCEL DECOMMISSION`.
The Operator never takes over, widens or cancels it.

Set `scaleIn.enabled` to true only after these checks. Automatic compute
group removal always uses MS decommission and all registered FE views,
including when `enableDecommission` is false. CN requires automatic backend
removal after decommission and waits for scheduling to stop before
submission. Stopping and restoring CN scheduling needs NODE privilege. Allow
access to FE SQL, MS management HTTP for compute groups, BE HTTP metrics and
BRPC bvars.

Until the Operator sends the DECOMMISSION, a scale-in can still end without a
change: when you set the mode to `Paused`, when the HPA no longer recommends
it, or when anything unexpected happens to a member. A CN then gets queries
and loads again. After the statement the backend leaves, because Doris cannot
take a decommission back on a compute group. The step goes on to the end, also
when you set the mode to `Paused`, and also when Pods of the pool restart: a
restarted Pod is still the same backend, and the Operator removes no other
one.

If the connection breaks or the Operator stops while it sends the statement,
the Operator looks in FE and MS whether the statement has arrived, and sends
it again if not. If FE refuses the statement, the pool is `Blocked` with
`StatementFailed` and FE's answer. The Operator asks again, so the step goes
on once you have granted the privilege. `Paused` ends it too, because Doris
has not begun.

## The end of a scale-out

A CN step ends when every FE lists the new CN as alive. A step of a compute
group ends when Doris has kept its tablets balanced for three minutes, by the
FE settings `cloud_rebalance_number_threshold` and
`cloud_rebalance_percent_threshold`. Until then the pool shows
`WaitingForBalance` and the tablet count of each backend. New tables and
partitions do not extend the wait. Only an imbalance does.

A finished step does not mean that the caches of the new members are warm.
With the group's `balance_type` set to `async_warmup`, Doris moves a tablet
without its cache once `balance_warm_up_task_timeout` passes, and queries on
the new member then read from object storage. The Operator sends no warmup
statements.

## Leave a step that does not go on

`status.elasticity.pools` and the Warning event name what the step waits for.
Remove that cause if you can: the step then goes on by itself. Changes to the
cluster definition are applied during a step, except to a pool while Doris
decommissions one of its backends. For example, if no machine has room for a
new member (`Insufficient memory`), a smaller request reaches the waiting Pod,
and the step completes. The other members get the smaller request with a
rolling restart, as after every change of the resources.

Otherwise leave the step in one of these ways:

- Set the mode to `Paused`. A scale-out ends at once and keeps the higher
  count. A scale-in that has already lowered the count and waits for the
  remaining members ends at once, too. The Operator removes no member, and
  changes to the cluster definition still reach a member that has not started.
- Reduce `maxReplicas`, or let the load fall. The Operator takes back a new
  member whose container has never started and which Doris does not know. As
  for every scale-in, `scaleIn.enabled` must be true.
- Remove `elasticity`. The count then follows `replicas`, as described in the
  next section.

A backend that Doris already decommissions leaves in any case. If it stays in
`SHOW BACKENDS`, look for the cause there and in the MS node list, for example
tablets that no other backend of the group can take. If the backend is down for
good, it takes longer: FE 4.1.5 waits three minutes for it each time it checks
the decommission, and it moves some of the tablets of a compute group between
two checks.

## Stop autoscaling or remove a pool

Remove `elasticity` to stop autoscaling. The Operator removes the HPA, the
target and the `autoscaling.doris.apache.org/managed-pool` annotation of the
StatefulSet, and the count follows `replicas` again. **Set `replicas` to the
count that you want in the same edit.** An old, lower value removes members at
once. To keep the live count, read it from the StatefulSet. If the load can
still change it, set the mode to `Paused` first and wait for
`releaseReady: true`, which means that `replicas` equals the live count.

If you remove the CNs or a compute group from the cluster definition, the
Operator deletes them together with their HPA and target. This also works
during a step.

If you [return to Operator 26.0.1](operator_rollback.md), set `replicas` to the live
count while no Operator runs. 26.0.1 does not know `elasticity` and would remove the
other members at once. The policy, the HPA and the target can stay. They have no
effect until the next upgrade.
