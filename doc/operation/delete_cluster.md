English | [中文](delete_cluster_cn.md)

# Delete a Doris Cluster

Deleting a DorisCluster or a DorisDisaggregatedCluster stops its Pods gracefully, so it takes a while.
Deleting the namespace that holds a Doris cluster can take several minutes. This is expected: the namespace is not stuck.

## Why it takes minutes

- Every Doris container has a preStop hook that stops the process gracefully. A BE or CN first waits for its running queries.
- The Pods have long termination grace periods, so that this stop is not cut short: 330 seconds for FE Pods, and 200 seconds for BE, CN and compute group Pods.
  When the component's configuration file sets `grace_shutdown_wait_seconds`, that value is used instead.
- Kubernetes deletes the Pods of a namespace first, waits for them to stop, and only then deletes the other resources.
  This [ordered namespace deletion](https://github.com/kubernetes/enhancements/issues/5080) is on by default since Kubernetes 1.33.
- The namespace controller checks the namespace again after a delay derived from the Pods' termination grace periods, not when the Pods actually exit.

So the StatefulSets, Services and PersistentVolumeClaims of the namespace stay for minutes after the Pods have exited.
In tests on Kubernetes 1.37, deleting a namespace that held a DorisCluster took 3.5 to 5 minutes, although its Pods exited within a minute.

## Delete the cluster before the namespace

1. Delete the cluster resource:
   ```shell
   kubectl -n {namespace} delete doriscluster {name}
   # for a storage-compute decoupled cluster
   kubectl -n {namespace} delete dorisdisaggregatedcluster {name}
   ```
   If the cluster was installed with Helm, `helm -n {namespace} uninstall {release}` deletes it.
2. Wait until `kubectl -n {namespace} get pods` no longer lists the Pods of the cluster. This takes as long as the Pods need to stop.
3. Delete the namespace. With no Doris Pods left, it does not wait for their grace periods.

Do not force-delete the Pods (`--grace-period=0 --force`) to save time.
While the StatefulSet exists, it recreates them at once, and a forced stop skips the graceful shutdown.
