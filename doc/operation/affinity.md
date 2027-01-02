# Scheduling Doris Pods

[Upgrade the CRDs and Operator](../../helm-charts/doris-operator/README.md) before enabling the field. Helm does not upgrade previously installed CRDs.

A component can reference an existing Kubernetes [PriorityClass](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-priority-preemption/) by name.
For example, to give recovering FE Pods precedence over queued batch work, add these fields to a DorisCluster whose administrator has defined both classes.

```yaml
spec:
  feSpec:
    priorityClassName: database-control
  cnSpec:
    priorityClassName: batch
```

DorisCluster also accepts the field under beSpec and brokerSpec. For DorisDisaggregatedCluster, use metaService, feSpec or individual computeGroups.
In the disaggregated Helm chart use msSpec, feSpec and computeSpec, with computeGroupOverrides for individual groups.
Set priorityClassName to an empty string in a group override to clear an inherited class.
Omitted or empty names use the Kubernetes default. A missing class prevents new Pods from being admitted.
Check the name before changing a running component, since the change updates its Pod template and takes effect when Pods are replaced.

Use nodeSelector, affinity and tolerations to control placement. Priority orders pending Pods but cannot bypass hard constraints, volume topology or resource requests.
Spread voting FE replicas across failure domains and reserve enough capacity to recover quorum.
Prefer a non-preempting class (preemptionPolicy set to Never) when only queue order matters.
A preempting class can evict lower-priority workloads, including other Doris components. Avoid system-reserved classes.

**Volumes that cannot leave their zone need this most.** A Pod with an EBS volume, for example, can only run in the Availability Zone of the volume. When all nodes start again after a failure or a planned stop, Pods without volumes, such as CNs, the MetaService and the Operator, can fill the only node of this zone first. The Pod with the volume then stays `Pending`, and Kubernetes does not move the others away. Give FE, BE and compute groups, and the storage and log Pods of FoundationDB, a PriorityClass that may preempt and is higher than that of the other Pods. Also leave spare capacity in each zone.

Priority applies to component Pods. Temporary image-identity probes and CLI preflight Pods keep the namespace's normal scheduling policy. Leave at least 10m CPU and 16Mi memory available on an eligible node for the identity probe when the image UID or GID needs discovery.

The Operator dry-runs Pod admission when a nonempty class changes. If admission rejects the new class, correct or remove the field. During a disaggregated FE rollout, keep the class available until replacements are Ready. If a class disappears before a selected Pod can be recreated, restore the class or correct the field to let that ordinal rejoin.

## Default placement

Each component has one switch, `enableDefaultAffinity`. It defaults to
`true`. The Operator adds a soft Pod anti-affinity preference with weight 20
across hosts (`kubernetes.io/hostname`). It preserves all user-supplied
`affinity` rules.

| Workload | Pods matched by the built-in preference |
| --- | --- |
| DorisCluster FE, BE, CN or Broker | The same component in the same cluster, identified by the StatefulSet owner and component labels |
| Disaggregated compute group | The same cluster and compute group ID |
| Disaggregated FE or MetaService | Pods carrying the same disaggregated cluster name |

Set `enableDefaultAffinity: false` on a component to use only its own
`affinity` rules. With no user rules this leaves scheduling to Kubernetes.
An empty `affinity: {}` by itself keeps the built-in preference. Soft
preferences cannot guarantee separate hosts. Use required anti-affinity
when separation is mandatory and capacity permits it.

For example, to leave BE placement to Kubernetes without changing FE placement,
use this fragment of a DorisCluster spec.

```yaml
spec:
  beSpec:
    enableDefaultAffinity: false
```

For DorisCluster, the field is available under `feSpec`, `beSpec`, `cnSpec`
and `brokerSpec`. The doris chart uses the same component keys at the top
level. For DorisDisaggregatedCluster configure `metaService`, `feSpec` or each
entry in `computeGroups`. Its chart uses `msSpec`, `feSpec`, `computeSpec`
and `computeGroupOverrides.<name>`. A group can override either boolean value.

Default BE placement has no preference for or against FE. The weight-80 rule of
earlier releases looked for `kubernetes.io/hostname=fe` on Pods and did not match
standard FE Pods.

An otherwise unchanged workload keeps its existing spread selector and any
old default BE term during an Operator upgrade or replica-only change. A
planned template edit such as an image update retires those defaults. Setting
`enableDefaultAffinity: false` removes generated preferences immediately from
the desired template. A template change may roll Pods. Existing Pods can
still influence the scheduler until replaced. The Operator marks adopted
templates on StatefulSet metadata with `doris.apache.org/affinity-policy-version`.
The marker identifies the preferred anti-affinity terms that the Operator
observed. If an older controller changes those terms on rollback, the next
upgrade rechecks the live template. Do not edit the marker manually.

## Deprecated colocation switches

`beSpec.enableFeAffinity` prefers hosts that run an FE for BE Pods, and
`brokerSpec.kickOffAffinityBe` prefers hosts that run a BE for Broker Pods. Both
switches are deprecated but still work as in earlier releases. Upgrading to this
release needs no change to the cluster resource and restarts no Pods because of them.

The next release removes both fields. It then rejects a manifest that still contains
one of them, even with the value `false`. A cluster that still uses a switch loses the rule
in that upgrade, which replaces the Pods of the component. BE Pods without a persistent
volume then lose their data. Before you upgrade to that release, replace the switches with
the rules that they generate:

```yaml
spec:
  beSpec:
    affinity:
      podAffinity:
        preferredDuringSchedulingIgnoredDuringExecution:
          - weight: 15
            podAffinityTerm:
              topologyKey: kubernetes.io/hostname
              labelSelector:
                matchExpressions:
                  - key: app.kubernetes.io/component
                    operator: In
                    values: [fe]
  brokerSpec:
    affinity:
      podAffinity:
        preferredDuringSchedulingIgnoredDuringExecution:
          - weight: 20
            podAffinityTerm:
              topologyKey: kubernetes.io/hostname
              labelSelector:
                matchExpressions:
                  - key: app.kubernetes.io/component
                    operator: In
                    values: [be]
```

Add the rule and remove the switch in the same change, and put the rule after your own
preferred `podAffinity` terms. The Pod template then stays the same, and no Pod restarts.

These rules match the FE or BE Pods of all clusters in the namespace. To match only the
cluster `east`, add `matchLabels` with `app.doris.ownerreference/name: east-fe` or
`app.doris.ownerreference/name: east-be` to the `labelSelector`. This replaces the Pods of
the component once.

If a switch was turned off under release 26.0.1 or earlier, the StatefulSet can still
contain its rule. The upgrade
[removes such leftovers](operator_upgrade_control.md#what-an-upgrade-of-the-operator-changes),
which replaces the Pods of the component once.
