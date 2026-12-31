# Deploy Doris Cluster by Helm
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/doris)](https://artifacthub.io/packages/search?repo=doris)

This chart for deploying doris on kubernetes use Doris-Operator. Before using this chart, install the Operator with [its chart](../doris-operator/README.md).

## Custom init containers

Set `initContainers`, `extraVolumes` and `extraVolumeMounts` under a component
(feSpec, beSpec, cnSpec and brokerSpec). Use `env` for main-container environment variables.
See [custom init containers and the MinIO CA example](../../doc/operation/custom_init_containers.md)
for upgrade requirements, volume isolation and configuration examples.

## Install doris 

The chart needs Kubernetes 1.23 or later and Helm 3.11.3 or later.
The Helm repository of Apache Doris has the charts from 27.0.0 on. Charts up to 25.8.0 came
from another repository. If you have added that one as `doris`, `--force-update` replaces it.

```bash
helm repo add doris https://doris.apache.org/charts --force-update
helm repo update doris
helm search repo doris/ --versions
CHART_VERSION=27.0.0  # or a later version from the list
helm install operator doris/doris-operator --version "$CHART_VERSION" -n doris --create-namespace
helm install doriscluster doris/doris --version "$CHART_VERSION" -n doris
```

Skip the first install if the Operator already runs in this cluster. Pass
`-f values.yaml` to customize the cluster. When switching repositories, retain
the existing FE and BE image versions unless you intend to upgrade Doris.

### Validate installation status
After executing the installation command, deployment and distribution, service deployment scheduling and startup will take a certain amount of time. Check the deployment status of Pods through the kubectl get pods command.  
Observe that the Pod of `doriscluster` is in the `Running` state and all containers in the Pod are ready, that means, the deployment is successful.

   ```Bash
    $ kubectl get pod --namespace doris
    NAME                     READY   STATUS    RESTARTS   AGE
    doriscluster-helm-fe-0   1/1     Running   0          1m39s
    doriscluster-helm-fe-1   1/1     Running   0          1m39s
    doriscluster-helm-fe-2   1/1     Running   0          1m39s
    doriscluster-helm-be-0   1/1     Running   0          16s
    doriscluster-helm-be-1   1/1     Running   0          16s
    doriscluster-helm-be-2   1/1     Running   0          16s
   ```

## FE heap size

Upgrade the CRD and Operator first. To use a fixed initial and maximum heap
on JDK 8 or 17, set `feSpec.heapMemory` to a whole number of MiB below the
container limit. It replaces a heap size in your `fe.conf`. Omit the field to use
the default heap policy, 80% of the container limit in a new cluster.

```yaml
feSpec:
  heapMemory: 4Gi
  resource:
    requests: {memory: 8Gi}
    limits: {memory: 8Gi}
```

See [FE heap configuration](../../doc/operation/fe_heap.md) for upgrade
behavior and custom JVM settings.

## Authentication Options

Choose a single management credential source under `dorisCluster`.
1. `adminUser` - Plain text credentials (not recommended)
2. `authSecret` - Helm creates a secret from base64 values
3. `authSecretName` - Reference an existing secret (recommended)
4. `authSecretProviderClass` - Mount an existing Secrets Store CSI class in the cluster namespace

### Manage nodes with Secrets Store CSI

First [bind the Operator](../../doc/operation/initial_password.md#bind-the-operator-first) to the same login.
Then deploy these values in the matching namespace. The management class works with or without root initialization.

```yaml
dorisCluster:
  name: warehouse
  authSecretProviderClass: node-login
```

### Using External Secret (Recommended)
```bash
# Create secret
kubectl create secret generic doris-auth \
  --type=kubernetes.io/basic-auth \
  --from-literal=username=root \
  --from-literal=password='your-password'

# Reference in values.yaml
dorisCluster:
  authSecretName: "doris-auth"
```

### Initialize root with Secrets Store CSI

For a new database, reference an existing SecretProviderClass in the release namespace.
The class must expose `username` (root) and exactly one of these files.

- `passwordHash` supplies the precomputed Doris hash (`*` followed by 40 hexadecimal digits). The initializer uses it directly.
- `password` supplies plaintext for the initializer to hash with OpenSSL.

Upgrade the CRD and Operator first. Omit `initial_root_password` from FE configuration.

```yaml
feSpec:
  initialRootPasswordSecretProviderClass: doris-root
dorisCluster:
  authSecretName: doris-auth
```

You can replace `authSecretName` with `authSecretProviderClass` for management. Changing the mounted file does not rotate an existing root password.
See [initial root password configuration](../../doc/operation/initial_password.md#use-an-existing-secretproviderclass) for prerequisites and troubleshooting.

## Uninstall doriscluster
Please confirm the Doris is not used, when using next command to uninstall `doriscluster`.
```bash
$ helm uninstall doriscluster
```
The Pods stop gracefully after the uninstall, which can take a few minutes. Wait until they are gone before you delete the namespace, otherwise the namespace deletion waits for their termination grace periods. See [Delete a Doris Cluster](https://github.com/apache/doris-operator/blob/master/doc/operation/delete_cluster.md).
