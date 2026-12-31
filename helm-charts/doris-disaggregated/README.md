# Deploy Doris Storage-Compute Decoupled Cluster
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/doris)](https://artifacthub.io/packages/search?repo=doris)

## Prepare
1. install doris operator
    Deploy the doris operator in your kubernetes cluster. deploy doris operator have two methods: [directly yaml](https://github.com/apache/doris-operator); [doris operator helm chart](../doris-operator/README.md).
2. install foundationDB
    Doris storage-compute decoupled cluster use the FoundationDB as meta storage component, please prepare a foundationdb cluster before deploy doris storage-compute decoupled cluster. please refer the [foundationdb official doc site](https://apple.github.io/foundationdb/administration.html#starting-and-stopping) to deploy on machine, or you can use the [fdb-kubernetes-operator](https://github.com/FoundationDB/fdb-kubernetes-operator) to deploy on kubernetes. doris operator provide a sample [helm chart](../doris-foundationdb/README.md) that integrate the official fdb-kubernetes-operator chart to deploy foundationdb on kubernetes.

## Install
The chart needs Kubernetes 1.23 or later and Helm 3.11.3 or later.
The Helm repository of Apache Doris has the charts from 27.0.0 on. Charts up to 25.8.0 came
from another repository. If you have added that one as `doris`, `--force-update` replaces it.

```bash
helm repo add doris https://doris.apache.org/charts --force-update
helm repo update doris
helm search repo doris/ --versions
CHART_VERSION=27.0.0  # or a later version from the list
```

If a cluster was installed with a chart up to 25.8.0 and runs Doris 4.0, first see
[Compute nodes of Doris 4.0 that crash after a restart](../../doc/operation/operator_upgrade_control.md#compute-nodes-of-doris-40-that-crash-after-a-restart).

### Install the doris storage-compute decoupled cluster
The commands install Doris 4.1.6. Without the image tags, the chart installs Doris 3.0.5. This
default stays, so that an upgrade of the chart does not change the version of a running cluster.

#### Use default config
- fdb deployed on kubernetes
    ```Bash
    helm install doris-disaggregated doris/doris-disaggregated --version "$CHART_VERSION" \
      --set msSpec.image.tag=ms-4.1.6 --set feSpec.image.tag=fe-4.1.6 --set computeSpec.image.tag=be-4.1.6 \
      --set msSpec.fdb.namespace={namespace} --set msSpec.fdb.fdbClusterName={fdbClusterName}
    ```
    please use the real namespace replace the {namespace} as the foundationdb deployed namespace, if you use the [fdb-kubernetes-operator](https://github.com/FoundationDB/fdb-kubernetes-operator) or [doris-foundationdb](../doris-foundationdb/README.md) deploy foundationdb.
    {fdbClusterName} is the `FoundationDBCluster` resource's name. 
- fdb deployed on machine
    ```Bash
    helm install doris-disaggregated doris/doris-disaggregated --version "$CHART_VERSION" \
      --set msSpec.image.tag=ms-4.1.6 --set feSpec.image.tag=fe-4.1.6 --set computeSpec.image.tag=be-4.1.6 \
      --set msSpec.fdb.address={address}
    ```
  {address} is the address of fdb accessed, it is content of [fdb.cluster file](https://apple.github.io/foundationdb/administration.html#cluster-files).

#### Custom deploying
1. use the follow command to download and unpack the chart
    ```Bash
    helm pull --untar doris/doris-disaggregated --version "$CHART_VERSION"
    ```

2. helm install doris storage-compute decoupled cluster
    when you want to specify resources or different deployment type, please custom the [`values.yaml`](./values.yaml) and use next command for deploying. Set `image.tag` of `msSpec`, `feSpec` and `computeSpec` there as well.
    ```Bash
    helm install doris-disaggregated -f values.yaml ./doris-disaggregated
    ```

## FE heap size

Upgrade the CRD and Operator first. To use a fixed initial and maximum heap
on JDK 8 or 17, set `feSpec.heapMemory` to a whole number of MiB below the
container limit. It replaces a heap size in your `fe.conf`. Omit the field to use
the default heap policy, 80% of the container limit in a new cluster.

```yaml
feSpec:
  heapMemory: 4Gi
  resources:
    requests: {memory: 8Gi}
    limits: {memory: 8Gi}
```

With a memory limit and no fixed heap, this chart now sets the JDK 17 heap
to 80% of container memory. Review this change before upgrading. It takes
effect at FE startup, including for clusters with the legacy heap policy.

See [FE heap configuration](../../doc/operation/fe_heap.md) for upgrade
behavior and custom JVM settings.

## Manage nodes with Secrets Store CSI

[Bind the Operator](../../doc/operation/initial_password.md#bind-the-operator-first) with
`kind: DorisDisaggregatedCluster` and the cluster namespace and name. Leave `adminUser` empty.
The FE and compute groups mount the class from their own namespace.

```yaml
clusterName: warehouse
authSecretProviderClass: node-login
```

## Configure BE startup settings

Set `computeSpec.beConf` to add or replace individual settings in `be.conf`.
Each compute group inherits those settings. Use
`computeGroupOverrides.<name>.beConf` to override keys for one group.

```yaml
computeGroupNames: [batch, interactive]
computeSpec:
  beConf:
    mem_limit: "70%"
    enable_file_cache: true
computeGroupOverrides:
  batch:
    beConf:
      mem_limit: "80%"
```

Both groups enable the file cache. The memory limit is 80% for `batch` and
70% for `interactive`. The chart preserves the default JVM options, cache path
and storage path unless you override those keys. A group with a nonempty
`beConf` override gets its own ConfigMap. Other groups share `be-configmap`.

Use single-line values. Quote JSON and large integers as YAML strings to
preserve their exact text. For `JAVA_OPTS_FOR_JDK_17`, the chart adds the
surrounding quotes in `be.conf`. The BE entrypoint sets `deploy_mode` to
`cloud`. Keep credentials out of ConfigMaps. Check persistent volume mounts
before changing storage or cache paths on existing groups.

Upgrade the Operator to a version that supports [managed Pod labels](#label-pods)
before using `beConf`. The chart reserves the Pod label
`doris.apache.com/be-conf-hash` for a digest of the effective file. Changing
the file or switching ConfigMaps can roll the affected group. Remove a group
override to inherit the shared configuration again. Restoring the chart
defaults removes the digest label.

## Custom init containers

Set `initContainers`, `extraVolumes` and `extraVolumeMounts` under a component
(feSpec, msSpec and computeSpec). Use `env` for main-container environment variables.
See [custom init containers and the MinIO CA example](../../doc/operation/custom_init_containers.md)
for upgrade requirements, volume isolation and configuration examples.

## Label Pods

Set `labels` in `msSpec`, `feSpec` or `computeSpec` to label Pods. Quote numeric
and boolean values so Kubernetes receives strings. Each compute group inherits
the labels in `computeSpec`. A group override replaces the whole map. Use
`labels: {}` to clear the inherited labels for that group.

```yaml
msSpec:
  labels: {team: platform}
feSpec:
  labels: {team: frontend}
computeSpec:
  labels: {team: analytics, example.com/cost: "123"}
computeGroupNames: [batch, interactive, shared]
computeGroupOverrides:
  batch:
    labels: {team: offline}
  interactive:
    labels: {}
```

Here `batch` gets only the `offline` team label, `interactive` has no custom
labels and `shared` inherits both labels. The Operator keeps the identity labels
used by each component’s selector. Changes to Pod template labels can roll Pods.

Upgrade the Operator before changing labels. Older Operators included custom
MS and compute group labels in the immutable StatefulSet selector. The Operator
retains those labels even when omitted and reports a conflict if a new value
would violate the selector. Other labels managed by this chart can be added,
changed or removed without disturbing labels supplied by other controllers.

## Schedule Pods on specific nodes

Set `nodeSelector`, `tolerations`, and `affinity` in `msSpec`, `feSpec`, or
`computeSpec` using the corresponding Kubernetes Pod fields. A toleration
allows a Pod onto a matching tainted node. Use a node selector or required
node affinity to restrict the Pod to a particular set of nodes.

Each compute group inherits these fields from `computeSpec`. An entry in
`computeGroupOverrides` replaces each specified field in full. Omitted fields
are inherited independently. To clear an inherited field, use
`nodeSelector: {}`, `affinity: {}`, or `tolerations: []`. The chart omits
cleared fields from the cluster manifest. Operator defaults still apply.

```yaml
computeGroupNames: [batch, interactive, shared]
computeSpec:
  nodeSelector: {pool: batch, disk: ssd}
  tolerations:
    - key: dedicated
      operator: Equal
      value: doris
      effect: NoSchedule
computeGroupOverrides:
  interactive:
    nodeSelector: {pool: fast}
  shared:
    nodeSelector: {}
    tolerations: []
```

Here, `batch` inherits both node labels and the toleration. `interactive`
requires only `pool: fast` and inherits the toleration. `shared` clears both
fields.

## Uninstall cluster
Please confirm the Doris storage-compute decoupled cluster is not used, when using next command to uninstall `doris-disaggregated`.
```Bash
helm uninstall doris-disaggregated
```
The Pods stop gracefully after the uninstall, which can take a few minutes. Wait until they are gone before you delete the namespace, otherwise the namespace deletion waits for their termination grace periods. See [Delete a Doris Cluster](https://github.com/apache/doris-operator/blob/master/doc/operation/delete_cluster.md).
