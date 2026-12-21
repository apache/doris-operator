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

## Migrating cross-component preferences

**Breaking change.** The DorisCluster fields `beSpec.enableFeAffinity` and
`brokerSpec.kickOffAffinityBe` were removed. Strict validation rejects them
and the API server may prune them. Before upgrading the CRD, check the source
manifests and export any live configuration that uses the old fields.

```sh
kubectl get dorisclusters.doris.selectdb.com -A -o json | jq -r '
  .items[] | select((.spec.beSpec | has("enableFeAffinity")) or
                    (.spec.brokerSpec | has("kickOffAffinityBe"))) |
  [.metadata.namespace, .metadata.name] | @tsv'
```

Remove both keys, including explicit false values. If a key was true, add
the corresponding native preference below to retain co-location. Replace
`east` with the cluster name and merge these terms with any existing rules.
Apply the migrated manifest before upgrading the CRD and Operator. Schedule
a maintenance window for any Pod template changes. Running an old Operator
against the new CRD can drop old preferences before migration.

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
                matchLabels:
                  app.doris.ownerreference/name: east-fe
                  app.kubernetes.io/component: fe
  brokerSpec:
    affinity:
      podAffinity:
        preferredDuringSchedulingIgnoredDuringExecution:
          - weight: 20
            podAffinityTerm:
              topologyKey: kubernetes.io/hostname
              labelSelector:
                matchLabels:
                  app.doris.ownerreference/name: east-be
                  app.kubernetes.io/component: be
```

These examples match only the intended cluster. Default BE placement has
no preference for or against FE. The previous weight-80 rule looked for
`kubernetes.io/hostname=fe` on Pods and did not match standard FE Pods.

An otherwise unchanged workload keeps its existing spread selector and any
old default BE term during an Operator upgrade or replica-only change. A
planned template edit such as an image update retires those defaults. Setting
`enableDefaultAffinity: false` removes generated preferences immediately from
the desired template. A template change may roll Pods. Existing Pods can
still influence the scheduler until replaced.
