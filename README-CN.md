中文 | [English](README.md)
# doris-operator
Doris-Operator 用于在 Kubernetes 上创建、配置和管理 Doris 集群，能够部署和管理 fe、be、cn、broker 所有组件。  

[![License](https://img.shields.io/badge/license-Apache%202-4EB1BA.svg?color=f5deb3)](https://www.apache.org/licenses/LICENSE-2.0.html)
[![Operator Release](https://img.shields.io/github/v/release/apache/doris-operator?color=00FFFF)](https://github.com/apache/doris-operator/releases)
[![Tags](https://img.shields.io/github/v/tag/apache/doris-operator?label=latest%20tag&color=00FF7F)](https://github.com/apache/doris-operator/tags)
[![docker pull](https://img.shields.io/docker/pulls/apache/doris?color=1E90FF&logo=docker)](https://img.shields.io/docker/pulls/apache/doris)
[![issues](https://img.shields.io/github/issues-search?query=repo%3Aapache%2Fdoris-operator%20is%3Aopen&color=AFEEEE&label=issues)](https://github.com/apache/doris-operator/issues)
[![Go Version](https://img.shields.io/github/go-mod/go-version/apache/doris-operator?color=00FFFF)](https://img.shields.io/github/go-mod/go-version/apache/doris-operator)
[![docs](https://img.shields.io/website?url=https%3A%2F%2Fdoris.apache.org%2Fzh-CN%2Fdocs%2F4.x%2Finstall%2Fdeploy-on-kubernetes%2Fintegrated-storage-compute%2Finstall-doris-operator%2F&label=docs&color=7FFF00)](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-doris-operator/)

## 特点
- 通过自定义 DorisCluster 资源管控 Doris 集群。
- 提供定制化存储。
- 实现 Doris 在 Kubernetes 上无感升级。
- 提供服务在 crash 情况下，容器内 Debug 能力。
- 支持使用 kerberos 认证服务。
- 支持部署 Doris 存算分离模式。

## 环境要求  
- Kubernetes 1.19+  
- Doris 的 FE 和 BE 组件正常启动至少需要8c和8G资源

## 安装

选择一个[发布版本](https://github.com/apache/doris-operator/releases)，在同一个终端会话中执行以下三步。示例使用 26.0.1。

**升级已有集群时**，请在更新 CRD 或 Operator 前，先[检查 CRD 字段管理者并迁移两个已删除的亲和性字段](doc/operation/affinity.md#migrating-cross-component-preferences)。源码安装使用 Python 3 执行检查。

**1. 安装两种资源定义（CRD）。** 默认的 Operator 部署清单会启动两个控制器，即使只创建 `DorisCluster`，也需要安装两种 CRD。如果 Operator 报错 `no matches for kind "DorisDisaggregatedCluster"`，可使用当前运行的版本重新执行这一步，保留已有的 `DorisCluster` 定义并补齐缺失的定义。

```sh
DORIS_OPERATOR_VERSION=26.0.1
BASE_URL="https://raw.githubusercontent.com/apache/doris-operator/${DORIS_OPERATOR_VERSION}"
kubectl apply --server-side -f "${BASE_URL}/config/crd/bases/crds.yaml"
kubectl wait --for=condition=Established --timeout=60s \
  crd/dorisclusters.doris.selectdb.com \
  crd/dorisdisaggregatedclusters.disaggregated.cluster.doris.com
```

**2. 在 `doris` 命名空间部署 Operator。** 将镜像固定为与部署清单相同的版本。如果使用其他命名空间，请先修改清单中对应的命名空间引用。

```sh
curl -fsSL "${BASE_URL}/config/operator/operator.yaml" \
  | sed "s|apache/doris:operator-latest|apache/doris:operator-${DORIS_OPERATOR_VERSION}|g" \
  | kubectl apply -f -
kubectl -n doris rollout status deployment/doris-operator --timeout=180s
```

**3. 在当前命名空间创建示例集群。** 示例使用临时存储，仅供测试。

```sh
kubectl apply -f "${BASE_URL}/doc/examples/doriscluster-sample.yaml"
```

>[!WARNING]
>1. 通过 ConfigMap 提供 `fe.conf` 时，必须设置 `enable_fqdn_mode = true`。Kubernetes 部署只支持 FQDN 模式：新集群的 `fe.conf` 没有这一项，或者 BE、CN、Broker 设置了环境变量 `HOST_TYPE=IP` 时，Operator 会拒绝部署。请参考[官方文档](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-config-cluster/)了解更详细的使用介绍；已经运行在 IP 模式下的集群，见 [FQDN 模式](doc/operation/fqdn_mode.md)。

从当前分支安装时，默认无需准入 Webhook。使用独立 YAML 升级后，请检查旧版遗留的 Webhook 注册对象。
参见 [Operator 权限、升级清理和可选校验](doc/operation/operator_rbac.md)。

### 从源码安装

`make install` 通过服务端应用安装或更新 `DorisCluster` 和 `DorisDisaggregatedCluster` 两种资源定义。
`make deploy` 会先完成这一步，再部署控制器。两个命令都使用 kubectl 当前选中的集群。

升级时，如果旧的 `doris-operator-manager-rolebinding` 仍指向 `manager-role`，`make deploy` 会重建该绑定，因为 Kubernetes 不允许直接修改角色引用。
重建前会检查 Operator 标签和控制器的 ServiceAccount。如果标签或账号不匹配，或绑定中还有其他授权对象，部署会停止，请先核对这些授权。

`make undeploy` 删除控制器及其命名空间，包括该命名空间内的资源，保留两种集群级资源定义。
如需删除这两种定义，请使用 `make uninstall`。它会先检查所有命名空间。只要仍有任意一种 Doris 集群，或检查失败，命令就会停止。

## 文档
- 存算一体
    - [deploy doris operator on kubernetes](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-doris-operator/)
    - [config doris to deploy](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-config-cluster/)
    - [deploy doris on kubernetes](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-doris-cluster/)
    - [how to access doris cluster in kubernetes](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/access-cluster/)
    - [cluster operation](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/cluster-operation/)
- 存算分离
    - [quick start](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/install-doris-cluster/)
    - [deploy foundationDB](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/install-fdb/)
    - [config meta service](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/config-ms/)
    - [config fe specification](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/config-fe/)
    - [config compute specification](https://doris.apache.org/zh-CN/docs/4.x/install/deploy-on-kubernetes/separating-storage-compute/config-cg/)

## 文档

- [动态配置持久化与旧集群迁移](doc/operation/runtime_config_persistence.md)
- [自定义初始化容器与共享卷](doc/operation/custom_init_containers.md)

## 开源支持
- [CN Forum](https://ask.selectdb.com/)
- [github issues](https://github.com/apache/doris-operator/issues)
- [Slack](https://apachedoriscommunity.slack.com/archives/C02T886T5AR)
