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
