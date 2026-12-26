# Controlling DorisCluster reconciliation during an operator upgrade

The operator supports pausing reconciliation for an individual `DorisCluster`.
Deletion cleanup is not paused, and removing the annotation triggers reconciliation again.

```shell
kubectl -n <namespace> annotate doriscluster <name> \
  apache.org.doris/reconcile-paused=true --overwrite

kubectl -n <namespace> annotate doriscluster <name> \
  apache.org.doris/reconcile-paused-
```

The legacy `selectdb.com.doris/reconcile-paused` annotation is also accepted.
This allows existing clusters to be resumed one at a time after an operator
upgrade while newly created, unannotated clusters continue to reconcile.

## What an upgrade of the Operator leaves in place

Upgrading only the Operator does not replace the Pods of clusters that an
earlier release created. The Operator keeps the Pod template of each
StatefulSet until you change it, for example with another image. That change
replaces each Pod once and includes everything that was kept until then.

There are two exceptions. The Operator applies changes of the cluster resource
that the earlier release left pending. It also reverts environment variables and
resources that were edited in a StatefulSet by hand.

A `PodSettingsKept` Warning event names the settings that differ from the
cluster resource in the meantime:

```shell
kubectl -n <namespace> get events --field-selector reason=PodSettingsKept
```

- Earlier releases left settings in the StatefulSet that were removed from the
  cluster resource, such as a `nodeSelector` or `tolerations`.
- Earlier releases computed another
  [grace period for BE, CN and compute groups](delete_cluster.md#check-be-settings-before-upgrading-the-operator).

The Operator remembers these differences in the StatefulSet annotation
`doris.apache.org/template-record`. Do not edit the Pod template of a StatefulSet
by hand. The Operator reverts such changes, which replaces the Pods again.

### Updates that were halted by hand

If somebody halted an update before the upgrade by setting `OnDelete` or a
`partition` in the update strategy of a StatefulSet, it stays halted. The Pods
keep their images, and a `RolloutPaused` Warning event counts the Pods that run
the new template. You can continue in one of these ways:

- Finish the update. This replaces the remaining Pods:

  ```shell
  kubectl -n <namespace> patch statefulset <name> --type=merge \
    -p '{"spec":{"updateStrategy":{"type":"RollingUpdate","rollingUpdate":{"partition":0}}}}'
  ```

- Skip it by setting the next image in the cluster resource. The Operator
  restores the update strategy and replaces all Pods.
- Return to the previous image in the cluster resource. This is a change too. It
  can replace Pods that already run that image, because it brings in what else
  this release of the Operator changes in the Pod template.

An FE image change [waits for BE](upgrade_order.md), and so for a halted update
of BE. The Operator does not keep a strategy that you change by hand after the
upgrade.

## Leader election ID

The leader election lease name can be configured with
`--leader-election-id`. Its default remains `e1370669.selectdb.com`. When two
operators run in the same operator namespace, give them different IDs only if
their `--namespace` watch scopes do not overlap:

```shell
/dorisoperator --leader-elect \
  --leader-election-id=doris-operator-team-a \
  --namespace=team-a
```

Overlapping watch scopes with different leader election IDs are unsafe because
both operators can reconcile the same resources.

This also applies when you change the ID of a running operator. During the rolling
update, the new Pod takes the new lease at once, while the old Pod keeps leading
under the old lease until it stops. For several seconds, both reconcile the same
clusters. Stop the operator before you change its ID:

```shell
kubectl -n <namespace> scale deployment doris-operator --replicas=0
kubectl -n <namespace> wait --for=delete pod -l control-plane=doris-operator --timeout=60s
# Change --leader-election-id in the Deployment, then start the operator again.
kubectl -n <namespace> scale deployment doris-operator --replicas=1
```

For the lease timing, and for removing or reinstalling the operator, see
[Operator leader election](operator_leader_election.md).
