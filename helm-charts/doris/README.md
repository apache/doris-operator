# Deploy Doris Cluster by Helm
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/doris)](https://artifacthub.io/packages/search?repo=doris)

This chart for deploying doris on kubernetes use Doris-Operator. Before using this chart, please install doris-operator as [install doc](https://artifacthub.io/packages/helm/doris/doris-operator).  

## Custom init containers

Set `initContainers`, `extraVolumes` and `extraVolumeMounts` under a component
(feSpec, beSpec, cnSpec and brokerSpec). Use `env` for main-container environment variables.
See [custom init containers and the MinIO CA example](../../doc/operation/custom_init_containers.md)
for upgrade requirements, volume isolation and configuration examples.

## Install doris 

### Add helm-chart repo and install doris-operator 
this document and doris-operator installation document are duplicated. you can skip If they have already been executed completely.
1. Add the selectdb repository 
    ```Bash
    $ helm repo add selectdb https://charts.selectdb.com
    ```
2. Update the Helm Chart Repo to the latest version 
    ```Bash
    $ helm repo update selectdb
    ```
3. Check the Helm Chart Repo is the latest version 
    ```Bash
    $ helm search repo selectdb
    NAME                       CHART VERSION    APP VERSION   DESCRIPTION
    selectdb/doris-operator    1.3.1            1.3.1         Doris-operator for doris creat ...
    selectdb/doris             1.3.1            2.0.3         Apache Doris is an easy-to-use ...
    ```
4. Install doris-operator (with default config in a namespace named `doris`)
   ```Bash
   $ helm install operator selectdb/doris-operator
   ```

### Install the doris use doriscluster  
- Use default config for deploying doris 
  This deploy only deploy fe and be components using default storageClass for providing persistent volume.
  ```bash
  $ helm install doriscluster selectdb/doris
  ```
- Custom doris deploying
  when you want to specify resources or different deployment type, please custom the [`values.yaml`](./values.yaml) and use next command for deploying.  
  ```bash
  # helm pull --untar selectdb/doris
  $ helm install -f values.yaml doriscluster doris 
  ```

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
