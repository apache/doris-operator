# Maintenance and failures of Kubernetes nodes

The Operator keeps the Pods of a Doris cluster running. It does not decide when
Kubernetes, your cloud or an autoscaler takes a node away. This page shows how to keep
Doris available while nodes are replaced, and what to expect when a node fails.

The times on this page were measured on Amazon EKS with Doris 4.1.6, three FEs and
tables with three replicas. They show what a setting changes. Times in your cluster
depend on its size, its load and the time it takes to pull the images.

## Before you drain or upgrade nodes

`kubectl drain` and the upgrade of a managed node group evict all Pods of a node at
once, and then go on to the next node. They do not wait until Doris has recovered, so
two BEs or two FEs can be away at the same time. A PodDisruptionBudget prevents this.
The Operator does not create one.

Create a budget for each component that has at least two Pods. For a DorisCluster
named `warehouse`:

```yaml
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: warehouse-fe
spec:
  maxUnavailable: 1
  selector:
    matchLabels:
      app.doris.ownerreference/name: warehouse-fe
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: warehouse-be
spec:
  maxUnavailable: 1
  selector:
    matchLabels:
      app.doris.ownerreference/name: warehouse-be
```

Use `warehouse-cn` and `warehouse-broker` for the other components. For a
DorisDisaggregatedCluster named `lake`, create one budget for each compute group, here
for the group with the `uniqueId` `cg1`:

```yaml
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: lake-ms
spec:
  maxUnavailable: 1
  selector:
    matchLabels:
      app.doris.disaggregated.cluster: lake
      app.doris.disaggregated.type: ms
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: lake-fe
spec:
  maxUnavailable: 1
  selector:
    matchLabels:
      app.doris.disaggregated.cluster: lake
      app.doris.disaggregated.type: fe
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: lake-cg1
spec:
  maxUnavailable: 1
  selector:
    matchLabels:
      app.doris.disaggregated.cluster: lake
      app.doris.disaggregated.cg-uniqueid: cg1
```

FoundationDB needs a budget too. Kubernetes accepts only `minAvailable` for its Pods,
because they do not belong to a StatefulSet. Set it to the number of these Pods minus
one, and change it when this number changes. For a FoundationDBCluster named
`lake-fdb` with nine Pods:

```yaml
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: lake-fdb
spec:
  minAvailable: 8
  selector:
    matchLabels:
      foundationdb.org/fdb-cluster-name: lake-fdb
```

Before the maintenance, check that each budget allows one disruption:

```sh
kubectl get poddisruptionbudgets
```

`ALLOWED DISRUPTIONS` is 0 if a Pod is not Ready. The maintenance then waits for this
Pod. Kubernetes refuses to evict a Pod that matches two budgets, so do not let them
overlap.

| Maintenance | Without budgets | With budgets |
|---|---|---|
| Three nodes drained one after another, DorisCluster | No writes for 198 seconds. Two BEs on one node were evicted together. | No writes for 61 to 66 seconds |
| The same, DorisDisaggregatedCluster | No reads for 41 seconds. Both Pods of the Meta Service were evicted together. | No reads for 2.5 seconds |
| Upgrade of an EKS managed node group, DorisCluster | No writes for 236 seconds. At times only one of four BEs and one of three FEs were left. | No writes for 99 seconds |

The maintenance took as long with budgets as without them.

- A budget cannot protect a component with a single Pod. It stops while its node is
  replaced. Raise `replicas` before the maintenance if it has to stay available. In the
  same way, a tablet with one replica is not available while its BE is away.
- When the node of the master FE is drained, writes stop until another FE takes over.
  With budgets, the writes of the DorisCluster stopped only for this.
- The upgrade of an EKS managed node group [fails with `PodEvictionFailure`](https://docs.aws.amazon.com/eks/latest/userguide/managed-node-update-behavior.html)
  if a node still has Pods after 15 minutes. Find out which budget allows no
  disruption, correct its Pod and start the upgrade again.
- Budgets apply to evictions. They do not slow down an update of the cluster resource.
  Do not change images or settings of Doris during the maintenance.

## Karpenter and Cluster Autoscaler

Karpenter moves Pods to save nodes, and does not know that they belong to a database.
In one test it moved the only Pod of a compute group because its node was underused.
The queries of this group failed for 130 seconds. To prevent it, add an annotation to
each component that runs on nodes of Karpenter. A DorisCluster has the field for
example in `cnSpec`:

```yaml
spec:
  computeGroups:
    - uniqueId: cg1
      annotations:
        karpenter.sh/do-not-disrupt: "true"
```

Karpenter still removes nodes that have no Pods left, for example after a scale-in. If
you add or remove an annotation in the cluster resource, the Pods of the component
restart one after another. For a limited time, annotate the Pods themselves. This
restarts nothing, and lasts until a Pod is replaced:

```sh
kubectl annotate pods -l app.doris.disaggregated.cluster=lake,app.doris.disaggregated.cg-uniqueid=cg1 karpenter.sh/do-not-disrupt=true
```

A budget with `maxUnavailable: 0` holds Karpenter back as well. But it also blocks
every drain and every upgrade of the nodes, so prefer the annotation.

[The annotation does not hold back](https://karpenter.sh/docs/concepts/disruption/)
the following:

- The cloud takes back a Spot node. The queries of a compute group with one Pod failed
  for about three minutes, with and without the annotation. Run at least two Pods if
  the group has to stay available.
- A node reaches its maximum age, which is 30 days by default (`expireAfter`), or
  somebody deletes it. Karpenter then evicts the other Pods and waits for the one with
  the annotation. Delete this Pod when it suits you, or set a `terminationGracePeriod`
  in the `NodePool`.

**After an upgrade of the control plane**, Karpenter can replace all its nodes without
any action of yours. This happens if the `EC2NodeClass` asks for the newest image, for
example with `al2023@latest`, because there is another one for the new Kubernetes
version. In a test it began seven minutes after the upgrade. Select a fixed version of
the image and change it when it suits you, or add the annotation before the upgrade.

In the same test a compute group with one Pod was down for almost six minutes, because
Karpenter moved the Pod twice. The second time, the Pod was still pulling its image.
Set `consolidateAfter` of the `NodePool` to ten minutes or more.

Cluster Autoscaler has the annotation
`cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` for the same purpose. It was
not part of the tests.

## When a node fails

Kubernetes starts the Pods of a failed node on other nodes. In the tests, all Pods ran
again after about ten minutes. Reads and writes worked again much earlier:

| What the failed node had | No reads and writes for |
|---|---|
| The master FE and a BE of a DorisCluster | 92 seconds |
| The master FE and a compute node of a DorisDisaggregatedCluster | 123 seconds |
| Other Pods | 12 to 52 seconds |

### Keep FE away from BE

Only the master FE checks whether the BEs are alive. If it fails together with a BE, the
other FEs elect a new master first. This one has to find out that the BE is gone. Until
then, queries are still sent to this BE and wait. Run FE on nodes of its own, for
example on a node group with a label and a taint:

```yaml
spec:
  feSpec:
    nodeSelector:
      doris-role: fe
    tolerations:
      - key: doris-role
        operator: Equal
        value: fe
        effect: NoSchedule
```

### Use at least as many nodes as BEs

The [default anti-affinity](affinity.md#default-placement) is only a preference. With
more BEs than nodes, two BEs run on the same node and fail together. A tablet with
three replicas can then have one left, and its table refuses writes until a BE is back.

### Shorten the wait for a volume

A volume such as an EBS volume can be attached to one node only. A Pod cannot start on
another node before Kubernetes has detached its volume from the failed one. Kubernetes
waits six minutes, because nobody can confirm that the volume is unmounted. You can
shorten this if the machine is gone for good.

**Never do this while the machine could still run.** It could go on writing to the volume.

1. Find the attachments of the failed node:

   ```sh
   kubectl get volumeattachments -o custom-columns='NAME:.metadata.name,NODE:.spec.nodeName,PV:.spec.source.persistentVolumeName'
   ```

2. Check in your cloud that the machine is terminated and that the volume is not in use.
   AWS shows the state `available` for such a volume.
3. Delete the attachment:

   ```sh
   kubectl delete volumeattachment <name>
   ```

In the test, the new node had the volume 53 seconds later.
