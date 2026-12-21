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

Priority applies to component Pods. Temporary image-identity probes and CLI preflight Pods keep the namespace's normal scheduling policy. Leave at least 10m CPU and 16Mi memory available on an eligible node for the identity probe when the image UID or GID needs discovery.

The Operator dry-runs Pod admission when a nonempty class changes. If admission rejects the new class, correct or remove the field. During a disaggregated FE rollout, keep the class available until replacements are Ready. If a class disappears before a selected Pod can be recreated, restore the class or correct the field to let that ordinal rejoin.

## Default placement

The Operator prefers separate hosts for replicas of a component in the
same DorisCluster (weight 20). It matches the component together with the
existing StatefulSet owner label, which contains the cluster name. For
example, BE Pods of cluster `east` use `app.doris.ownerreference/name=east-be`.
This also works with a custom `app.doris.cluster` label. The Operator keeps
the existing cross-component preferences and user rules.

Compute groups match both the disaggregated cluster name and the group ID.
FE and MetaService keep their cluster-wide preferences. These are soft
preferences. Use required anti-affinity if separation is mandatory and
capacity permits it.

Upgrading the Operator or changing only the replica count preserves the
previous spread rule. A planned template change, such as an image update,
adopts the scoped rule. Until then, existing Pods with old preferences
can still affect the scheduling of Pods from another cluster.
