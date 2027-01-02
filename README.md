# doris-operator

Doris Operator creates, configures and manages Apache Doris clusters on Kubernetes.
Use a `DorisCluster` resource for integrated storage and compute, or a
`DorisDisaggregatedCluster` resource for separate storage and compute.

[![License](https://img.shields.io/badge/license-Apache%202-4EB1BA.svg?color=f5deb3)](https://www.apache.org/licenses/LICENSE-2.0.html)
[![Operator Release](https://img.shields.io/github/v/release/apache/doris-operator?color=00FFFF)](https://github.com/apache/doris-operator/releases)
[![Tags](https://img.shields.io/github/v/tag/apache/doris-operator?label=latest%20tag&color=00FF7F)](https://github.com/apache/doris-operator/tags)
[![docker pull](https://img.shields.io/docker/pulls/apache/doris?color=1E90FF&logo=docker)](https://img.shields.io/docker/pulls/apache/doris)
[![issues](https://img.shields.io/github/issues-search?query=repo%3Aapache%2Fdoris-operator%20is%3Aopen&color=AFEEEE&label=issues)](https://github.com/apache/doris-operator/issues)
[![Go Version](https://img.shields.io/github/go-mod/go-version/apache/doris-operator?color=00FFFF)](https://img.shields.io/github/go-mod/go-version/apache/doris-operator)
[![docs](https://img.shields.io/website?url=https%3A%2F%2Fdoris.apache.org%2Fdocs%2F4.x%2Finstall%2Fdeploy-on-kubernetes%2Fintegrated-storage-compute%2Finstall-doris-operator%2F&label=docs&color=7FFF00)](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-doris-operator/)

## Features

- Deploy and scale frontends (FEs), backends (BEs), compute nodes (CNs) and Brokers.
- Manage the Meta Service and compute groups in disaggregated clusters.
- Customize [persistent storage and configuration](doc/operation/persistent_volume.md) for each component.
- Mount Kerberos configuration and keytabs with `spec.kerberosInfo`.
- Coordinate [rolling image upgrades](doc/operation/upgrade_order.md) across components.
- [Debug a container](doc/operation/doris_debug_crashloopbackoff.md) when a Doris process fails to start.

## Requirements

- Kubernetes 1.23 or later. On OpenShift, 4.11 or later.
- Helm 3.11.3 or later if you install with the charts.
- At least 8 CPU cores and 8 GB of memory for FE and BE startup.

## Installation

Choose a [release](https://github.com/apache/doris-operator/releases) and run all three steps in the same shell. The example uses 26.0.1. Do not install from `master`. Its manifests name the image of the next release, which does not exist until that release is published.

**Upgrading an existing installation?** Follow [Upgrade the Operator](doc/operation/operator_upgrade_control.md) instead.

**1. Install both CRDs.** The standard Operator manifest starts both controllers, even if you only create a `DorisCluster`. If the Operator reports `no matches for kind "DorisDisaggregatedCluster"`, repeat this step with the version you run. You can apply the bundle over an existing `DorisCluster` CRD.

```sh
DORIS_OPERATOR_VERSION=26.0.1
BASE_URL="https://raw.githubusercontent.com/apache/doris-operator/${DORIS_OPERATOR_VERSION}"
kubectl apply --server-side -f "${BASE_URL}/config/crd/bases/crds.yaml"
kubectl wait --for=condition=Established --timeout=60s \
  crd/dorisclusters.doris.selectdb.com \
  crd/dorisdisaggregatedclusters.disaggregated.cluster.doris.com
```

**2. Deploy the Operator in the `doris` namespace.** The image must come from the same release as the manifest. The manifests up to 26.0.1 use the moving tag `operator-latest`, so the `sed` command pins it. Later manifests already name their release, and the command does not change them. If you use another namespace, update the namespace references in the manifest before applying it.

```sh
curl -fsSL "${BASE_URL}/config/operator/operator.yaml" \
  | sed "s|apache/doris:operator-latest|apache/doris:operator-${DORIS_OPERATOR_VERSION}|g" \
  | kubectl apply -f -
kubectl -n doris rollout status deployment/doris-operator --timeout=180s
```

**3. Create the sample cluster** in your current namespace. The samples are for new clusters. The sample of another release has the same cluster name, so applying it can change the Doris version of a cluster that you created before. The sample keeps the FE metadata, the BE data and the log files on persistent volumes, which we recommend in test and production environments alike. The Kubernetes cluster needs a default StorageClass. The other samples up to 26.0.1 have no volumes, so a replaced Pod loses its data.

```sh
kubectl apply -f "${BASE_URL}/doc/examples/doriscluster-sample-storageclass.yaml"
```

>[!WARNING]
>When you provide `fe.conf` in a ConfigMap, it must set `enable_fqdn_mode = true`. Kubernetes deployments support only FQDN mode, and the Operator rejects a new cluster whose `fe.conf` leaves it out, or whose BE, CN or Broker sets the environment variable `HOST_TYPE=IP`. Please refer to [the official doc](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-config-cluster) for how to use, and to [FQDN mode](doc/operation/fqdn_mode.md) for clusters that already run in IP mode.

The default installation from this branch runs without an admission webhook. See [Operator permissions and optional validation](doc/operation/operator_rbac.md).
When upgrading standalone YAML, check for old webhook registrations left behind by `kubectl apply`.

### Installing from source

`make install` uses server-side apply to install or update both the `DorisCluster`
and `DorisDisaggregatedCluster` definitions. `make deploy` runs this step before
deploying the controller. Both commands use the current kubectl context.

On upgrade, `make deploy` recreates the old `doris-operator-manager-rolebinding`
if it still points to `manager-role`. Kubernetes makes the role reference immutable.
The installer checks the operator label and the controller ServiceAccount first.
If they differ or the binding has extra subjects, it stops so you can review
those grants before replacing the binding.

`make undeploy` removes the controller and its namespace, including resources in
that namespace. It leaves the cluster-wide definitions in place. To remove both
definitions, use `make uninstall`. It checks all namespaces first and stops if
either kind of Doris cluster still exists or the check fails.

## Documentation

Start with the [Operator user guide](doc/how_to_use.md) for deployment examples,
cluster operations and API references. Use [`dorisctl`](doc/dorisctl_usage.md)
to check a deployment or inspect a running node.

- [Runtime configuration persistence](doc/operation/runtime_config_persistence.md)
- [Custom init containers and shared volumes](doc/operation/custom_init_containers.md)
- [Maintenance and failures of Kubernetes nodes](doc/operation/node_maintenance.md)

### Integrated storage and compute

- [Install Doris Operator](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-doris-operator/)
- [Configure the cluster](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-config-cluster/)
- [Deploy the cluster](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-doris-cluster/)
- [Connect to the cluster](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/access-cluster/)
- [Operate the cluster](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/cluster-operation/)

### Separate storage and compute

- [Deploy a disaggregated cluster](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/install-doris-cluster/)
- [Deploy FoundationDB](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/install-fdb/)
- [Configure the Meta Service](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/config-ms/)
- [Configure FEs](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/config-fe/)
- [Configure compute groups](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/config-cg/)

## Open source support

- [Community forum (Chinese)](https://ask.selectdb.com/)
- [GitHub issues](https://github.com/apache/doris-operator/issues)
- [Slack](https://apachedoriscommunity.slack.com/archives/C02T886T5AR)
