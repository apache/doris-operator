# Delete a Doris Cluster

Deleting a DorisCluster or a DorisDisaggregatedCluster stops its Pods gracefully, so it takes a while.
Deleting the namespace that holds a Doris cluster can take several minutes. This is expected: the namespace is not stuck.

## Why it takes minutes

- The Pod termination grace period includes the time spent in the `preStop` hook. A process can exit early.
- FE Pods get 330 seconds by default. A positive `grace_shutdown_wait_seconds` in `fe.conf` overrides that value.
- For BE, CN and compute group Pods, the Operator adds two settings from `be.conf` and 50 seconds for the hook and process exit.
  `grace_shutdown_wait_seconds` (default 120) lets local queries finish. The BE then waits `grace_shutdown_post_delay_seconds` (default 30) for fragments on other BEs.
  The default total is 200 seconds, and shorter waits do not lower it. Setting only the post-delay to 45 seconds gives the Pod 215 seconds.
- Kubernetes deletes the Pods of a namespace first, waits for them to stop, and only then deletes the other resources.
  This [ordered namespace deletion](https://github.com/kubernetes/enhancements/issues/5080) is on by default since Kubernetes 1.33.
- The namespace controller checks the namespace again after a delay derived from the Pods' termination grace periods, not when the Pods actually exit.

So the StatefulSets, Services and PersistentVolumeClaims of the namespace stay for minutes after the Pods have exited.
In tests on Kubernetes 1.37, deleting a namespace that held a DorisCluster took 3.5 to 5 minutes, although its Pods exited within a minute.

## Check BE settings before upgrading the Operator

Each setting accepts an integer from 0 to 2147483647 seconds. An explicit zero contributes zero seconds to the total.
A negative `grace_shutdown_wait_seconds` counts as zero, because BE does not wait either.
If either value is invalid, preflight and the Operator report the setting to correct and block the affected component update.

The Operator cannot read a value that `be.conf` takes from an environment variable. It assumes the default and records a `ShutdownWaitUnknown` Warning event.
If BE waits longer than the default, write the number of seconds in `be.conf`.

Release 26.0.1 used `grace_shutdown_wait_seconds` alone as the grace period. With a value of 120, Kubernetes could stop BE before its queries had finished.
Upgrading the Operator keeps the grace period of such Pods, so that it does not restart them. A `PodSettingsKept` Warning event names `spec.terminationGracePeriodSeconds` until the next change of the Pod template, for example another image, brings in the calculated value.
Later changes of the two settings change the Pod template and trigger a rolling update.
Existing Pods keep their previous grace period until replaced.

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

## The PVCs stay

Deleting a cluster does not delete its PersistentVolumeClaims. A new cluster with the same name in this namespace uses them again, see
[Create a cluster again on its PVCs](persistent_volume.md#create-a-cluster-again-on-its-pvcs). To start with an empty cluster instead, delete them when the Pods are gone:

```shell
kubectl -n {namespace} get pvc
kubectl -n {namespace} delete pvc -l 'app.doris.ownerreference/name in ({name}-fe,{name}-be,{name}-cn,{name}-broker)'
# for a storage-compute decoupled cluster
kubectl -n {namespace} delete pvc -l app.doris.disaggregated.cluster={name}
```

This deletes the data for good, unless the reclaim policy of the volumes is `Retain`.

## Delete only the cluster resource

With `--cascade=orphan`, kubectl deletes the cluster resource and keeps everything that runs:

```shell
kubectl -n {namespace} delete doriscluster {name} --cascade=orphan
```

The Pods, Services and PersistentVolumeClaims stay, and Doris keeps serving. The Operator does not manage them any more.
To manage them again, create a cluster resource of the same kind with the same name in this namespace.
The Operator then becomes the owner of the existing objects, without replacing Pods, and records an `OwnerRestored` event.
From then on the new resource applies: a component or compute group that it does not contain is deleted.

Release 26.0.1 deletes the FE in spite of `--cascade=orphan`, and also the meta service of a storage-compute decoupled cluster.
Upgrade the Operator first, or stop it with `kubectl scale --replicas=0` while you delete the resource.
