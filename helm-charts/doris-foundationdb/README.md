# Deploy FoundationDb Cluster by Helm
This chart will deploy foundationdb operator and a foundationdb cluster. The foundationdb operator chart clone from [foundationdb operator repo](https://github.com/FoundationDB/fdb-kubernetes-operator/tree/main/charts/fdb-operator).
The foundationdb cluster is a practice for doris.

## Install foundationdb and operator
Use the Helm repository URL and chart version from the Apache Doris release
instructions. Set `DORIS_HELM_REPO` to the directory serving `index.yaml` and
`CHART_VERSION` to the published version.

```bash
helm repo add doris "$DORIS_HELM_REPO"
helm repo update doris
helm search repo doris/ --versions
helm install doris-foundationdb doris/doris-foundationdb --version "$CHART_VERSION"
```
