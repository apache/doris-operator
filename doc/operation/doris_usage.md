# Connect to Doris and check the cluster

The [sample installation](../../README.md#installation) creates a
`DorisCluster` named `doriscluster-sample` in your current namespace.
Run the following commands in that namespace, or add `-n <namespace>`
to each `kubectl` command.

## Check Kubernetes resources

```sh
kubectl get doriscluster doriscluster-sample
kubectl get pods -o wide
kubectl get service doriscluster-sample-fe-service
```

Check that the expected FE and BE Pods are ready. If a Pod stays pending
or restarts, inspect its events with `kubectl describe pod <pod-name>`
and its logs with `kubectl logs <pod-name> --previous` after a restart.

For a disaggregated cluster, use `kubectl get dorisdisaggregatedcluster`
and look for the FE Service named `<cluster-name>-fe`. Check the Meta Service
and compute group Pods as well.

## Connect to the FE

Forward a local port to the FE Service's MySQL query port. The default
query port is 9030. Adjust the right side of the mapping if you changed it.

```sh
kubectl port-forward service/doriscluster-sample-fe-service 19030:9030
```

Keep the forwarding session open. In another terminal, replace `monitor`
with a [Doris account](initial_password.md) that can inspect cluster membership.
The MySQL client prompts for the password.

```sh
mysql -h 127.0.0.1 -P 19030 -u monitor -p
```

## Verify membership

```sql
SHOW FRONTENDS;
SHOW BACKENDS;
```

Match the `Host` values to the expected Pods. Check that the nodes are
alive and one FE is the master. For details about one host, use
[`dorisctl get node`](../dorisctl_usage.md#get-node) with the exact `Host`
value. Stop port forwarding with Ctrl+C when finished.

For regular client access and data loads, see [Doris Services](network.md).
