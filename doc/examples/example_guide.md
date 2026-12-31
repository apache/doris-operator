# Example manifests

[Choose a deployment mode](../operation/multi_deployment.md) and start with
one example. The examples are for new clusters. Several manifests use the same
cluster name, and it stays the same from release to release. Applying another
one changes the existing cluster, including its Doris version. Doris does not
support every version change, for example not directly from 2.1 to 4.1. To
upgrade Doris, [change the images](../operation/upgrade_order.md) in the manifest
of your cluster.

Review image tags, namespaces, credentials, storage and placeholders before
running [`dorisctl preflight`](../dorisctl_usage.md#preflight).

## DorisCluster

All of these manifests keep the FE metadata and the BE data on persistent volumes, which
we recommend in test and production environments alike. Set `storageClassName` if your
Kubernetes cluster has no default StorageClass. Compute nodes and Brokers have no volume,
because they store no data.

- [FE and BE cluster](doriscluster-sample.yaml)
- [Persistent volumes also for the log files](doriscluster-sample-storageclass.yaml)
- [ConfigMaps](doriscluster-sample-configmap.yaml) with [fe.conf](fe.conf) and [be.conf](be.conf)
- [BE node initialization](doriscluster-sample-system-params.yaml)
- [FE Observers](doriscluster-sample-fe-observer.yaml) and [Brokers](doriscluster-sample-broker.yaml)
- [Compute nodes](doriscluster-sample-cn.yaml) and [legacy CN autoscaling](doriscluster-sample-cn-autoscaler.yaml)

See the [API reference](../api.md) and [DorisCluster types](../../api/doris/v1/types.go)
for field definitions.

## DorisDisaggregatedCluster

All of these manifests keep the FE metadata on persistent volumes, which we recommend in
test and production environments alike. Set `storageClassName` if your Kubernetes cluster
has no default StorageClass.

- [Two compute groups](disaggregated/cluster/ddc-sample.yaml) or [a single FE](disaggregated/cluster/ddc-single-fe.yaml)
- [FoundationDB ConfigMap](disaggregated/cluster/ddc-fdb-conf.yaml) or [connection string](disaggregated/cluster/ddc-fdb-address.yaml)
- [Persistent volumes also for the compute groups](disaggregated/cluster/ddc-pvc.yaml) and [ConfigMaps](disaggregated/cluster/ddc-configmap.yaml)
- [Affinity](disaggregated/cluster/ddc-affinity.yaml), [host aliases and environment variables](disaggregated/cluster/ddc-hosts-and-env.yaml)
- [ClusterIP](disaggregated/cluster/ddc-service-clusterip.yaml), [NodePort](disaggregated/cluster/ddc-service-nodeport.yaml) and [LoadBalancer](disaggregated/cluster/ddc-service-loadbalancer.yaml) Services

See the [API reference](../disaggregated_api.md) and
[DorisDisaggregatedCluster types](../../api/disaggregated/v1/types.go).
Before reducing replicas or removing a group, review the
[scale-in procedure](../operation/scale_up_down.md#disaggregated-compute-group-decommission).
