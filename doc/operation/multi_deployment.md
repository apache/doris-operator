# Choose a Doris deployment mode

[Install the Operator and both CRDs](../../README.md#installation) once.
Choose the resource for each cluster based on where Doris stores its data.

| Deployment | Integrated storage and compute | Separate storage and compute |
| --- | --- | --- |
| Resource | `DorisCluster` | `DorisDisaggregatedCluster` |
| Data | BEs store tablets and run queries. | Compute groups access shared storage. |
| Main fields | `spec.feSpec`, `spec.beSpec` | `spec.metaService`, `spec.feSpec`, `spec.computeGroups` |
| Example | [FE and BE cluster](../examples/doriscluster-sample.yaml) | [Two compute groups](../examples/disaggregated/cluster/ddc-sample.yaml) |
| Helm chart | [doris](../../helm-charts/doris/README.md) | [doris-disaggregated](../../helm-charts/doris-disaggregated/README.md) |

## Integrated storage and compute

For a test deployment, follow the [sample installation](../../README.md#installation).
The sample uses ephemeral storage. For a persistent cluster, configure
[separate volumes](persistent_volume.md) for FE metadata and BE data before
creating the cluster. See the [StorageClass example](../examples/doriscluster-sample-storageclass.yaml).

## Separate storage and compute

Keep the FE metadata on [persistent volumes](persistent_volume.md), in test and
production environments alike. The examples and the Helm chart do so.

Prepare [FoundationDB](../../helm-charts/doris-foundationdb/README.md) for
the Meta Service. Under `spec.metaService.fdb`, supply the
[ConfigMap name and namespace](../examples/disaggregated/cluster/ddc-fdb-conf.yaml)
or the [FoundationDB connection string](../examples/disaggregated/cluster/ddc-fdb-address.yaml).
You can also leave out `fdb` and set the environment variable `FDB_ENDPOINT` to the
connection string in `spec.metaService.envVars`, for example from a Secret. If both
are set, the Meta Service uses `fdb`.
Give each compute group a unique ID and check its
[Service names](network.md#compute-group-services-in-a-disaggregated-cluster).
Follow the [deployment guide](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/install-doris-cluster/)
to configure shared storage before loading data.

For either mode, review [initial credentials](initial_password.md) and run
[preflight checks](../non-root-k8s-preflight.md) on your final manifest.
After deployment, [connect to the FE and verify membership](doris_usage.md).
