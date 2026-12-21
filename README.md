English | [中文](README-CN.md)
# doris-operator
Doris-Operator for doris creates, configures and manages doris cluster running on kubernetes. Operator provide deploy and manage fe, be, cn，broker components.
Users custom `DorisCluster` CRD to deploy doris as demand.

[![License](https://img.shields.io/badge/license-Apache%202-4EB1BA.svg?color=f5deb3)](https://www.apache.org/licenses/LICENSE-2.0.html)
[![Operator Release](https://img.shields.io/github/v/release/apache/doris-operator?color=00FFFF)](https://github.com/apache/doris-operator/releases)
[![Tags](https://img.shields.io/github/v/tag/apache/doris-operator?label=latest%20tag&color=00FF7F)](https://github.com/apache/doris-operator/tags)
[![docker pull](https://img.shields.io/docker/pulls/apache/doris?color=1E90FF&logo=docker)](https://img.shields.io/docker/pulls/apache/doris)
[![issues](https://img.shields.io/github/issues-search?query=repo%3Aapache%2Fdoris-operator%20is%3Aopen&color=AFEEEE&label=issues)](https://github.com/apache/doris-operator/issues)
[![Go Version](https://img.shields.io/github/go-mod/go-version/apache/doris-operator?color=00FFFF)](https://img.shields.io/github/go-mod/go-version/apache/doris-operator)
[![docs](https://img.shields.io/website?url=https%3A%2F%2Fdoris.apache.org%2Fdocs%2F4.x%2Finstall%2Fdeploy-on-kubernetes%2Fintegrated-storage-compute%2Finstall-doris-operator%2F&label=docs&color=7FFF00)](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-doris-operator/)

## Features
- Realized Doris management by custom DorisCluster resource.
- Safe Doris cluster configuration & topology changes.
- Custom node configuration and attributes.
- Provide the debug ability in container when the service crashed.
- Support deploy storage-compute separation mode of Doris.

## Requirements
- Kubernetes 1.19+
- Doris's components need 8c cpu and 8G memory at least to normal start.

## Installation

Choose a [release](https://github.com/apache/doris-operator/releases) and run all three steps in the same shell. The example uses 26.0.1.

**Upgrading an existing installation?** Before updating the CRDs or Operator, [verify CRD ownership and migrate the two removed affinity fields](doc/operation/affinity.md#migrating-cross-component-preferences). Source installs use Python 3 for this check.

**1. Install both CRDs.** The standard Operator manifest starts both controllers, even if you only create a `DorisCluster`. If the Operator reports `no matches for kind "DorisDisaggregatedCluster"`, repeat this step with the version you run. You can apply the bundle over an existing `DorisCluster` CRD.

```sh
DORIS_OPERATOR_VERSION=26.0.1
BASE_URL="https://raw.githubusercontent.com/apache/doris-operator/${DORIS_OPERATOR_VERSION}"
kubectl apply --server-side -f "${BASE_URL}/config/crd/bases/crds.yaml"
kubectl wait --for=condition=Established --timeout=60s \
  crd/dorisclusters.doris.selectdb.com \
  crd/dorisdisaggregatedclusters.disaggregated.cluster.doris.com
```

**2. Deploy the Operator in the `doris` namespace.** Pin the image to the same release as the manifests. If you use another namespace, update the namespace references in the manifest before applying it.

```sh
curl -fsSL "${BASE_URL}/config/operator/operator.yaml" \
  | sed "s|apache/doris:operator-latest|apache/doris:operator-${DORIS_OPERATOR_VERSION}|g" \
  | kubectl apply -f -
kubectl -n doris rollout status deployment/doris-operator --timeout=180s
```

**3. Create the sample cluster** in your current namespace. The sample uses ephemeral storage for testing.

```sh
kubectl apply -f "${BASE_URL}/doc/examples/doriscluster-sample.yaml"
```

>[!WARNING]
>When you provide `fe.conf` in a ConfigMap, it must set `enable_fqdn_mode = true`. Kubernetes deployments support only FQDN mode, and the Operator rejects a new cluster whose `fe.conf` leaves it out, or whose BE, CN or Broker sets the environment variable `HOST_TYPE=IP`. Please refer to [the official doc](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-config-cluster) for how to use, and to [FQDN mode](doc/operation/fqdn_mode.md) for clusters that already run in IP mode.

For installations from this branch, see [Operator permissions and optional validation](doc/operation/operator_rbac.md).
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
- integration of storage and computation
  - [deploy doris operator on kubernetes](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-doris-operator/)
  - [config doris to deploy](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-config-cluster/)
  - [deploy doris on kubernetes](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-doris-cluster/)
  - [how to access doris cluster in kubernetes](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/access-cluster/)
  - [cluster operation](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/cluster-operation/)
- separation of storage and computation
  - [quick start](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/install-doris-cluster/)
  - [deploy foundationDB](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/install-fdb/)
  - [config meta service](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/config-ms/)
  - [config fe specification](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/config-fe/)
  - [config compute specification](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/config-cg/)

## Documentation

- [Runtime configuration persistence and migration](doc/operation/runtime_config_persistence.md)
- [Custom init containers and shared volumes](doc/operation/custom_init_containers.md)

## Open source support
- [CN Forum](https://ask.selectdb.com/)
- [github issues](https://github.com/apache/doris-operator/issues)
- [Slack](https://apachedoriscommunity.slack.com/archives/C02T886T5AR)
