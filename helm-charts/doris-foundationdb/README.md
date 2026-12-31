# Deploy FoundationDb Cluster by Helm
This chart will deploy foundationdb operator and a foundationdb cluster. The foundationdb operator chart clone from [foundationdb operator repo](https://github.com/FoundationDB/fdb-kubernetes-operator/tree/main/charts/fdb-operator).
The foundationdb cluster is a practice for doris.

## Install foundationdb and operator
The Helm repository of Apache Doris has the charts from 27.0.0 on. Charts up to 25.8.0 came
from another repository. If you have added that one as `doris`, `--force-update` replaces it.

```bash
helm repo add doris https://doris.apache.org/charts --force-update
helm repo update doris
helm search repo doris/ --versions
CHART_VERSION=27.0.0  # or a later version from the list
helm install doris-foundationdb doris/doris-foundationdb --version "$CHART_VERSION"
```
