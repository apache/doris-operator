[English](delete_cluster.md) | 中文

# 删除 Doris 集群

删除 DorisCluster 或 DorisDisaggregatedCluster 时，Pod 会优雅停止，所以需要一段时间。
删除包含 Doris 集群的命名空间可能要几分钟。这是正常现象，命名空间并没有卡住。

## 为什么要几分钟

- Doris 的每个容器都有 preStop 钩子，用来优雅地停止进程。BE 和 CN 会先等正在执行的查询结束。
- 为了不打断优雅停止，Pod 的优雅终止期设得较长：FE 为 330 秒，BE、CN 和计算组为 200 秒。
  如果组件的配置文件设置了 `grace_shutdown_wait_seconds`，则改用这个值。
- Kubernetes 删除命名空间时，先删除其中的 Pod，等它们停止后，再删除其他资源。
  这种[按序删除命名空间](https://github.com/kubernetes/enhancements/issues/5080)从 Kubernetes 1.33 起默认开启。
- 命名空间控制器按 Pod 的优雅终止期推算下一次检查的时间，而不是在 Pod 实际退出时立即检查。

因此，Pod 退出之后，命名空间里的 StatefulSet、Service 和 PersistentVolumeClaim 还会保留几分钟。
在 Kubernetes 1.37 上测试时，删除一个包含 DorisCluster 的命名空间用了 3.5～5 分钟，而 Pod 在 1 分钟内就已退出。

## 先删除集群，再删除命名空间

1. 删除集群资源：
   ```shell
   kubectl -n {namespace} delete doriscluster {name}
   # 存算分离集群
   kubectl -n {namespace} delete dorisdisaggregatedcluster {name}
   ```
   用 Helm 安装的集群，执行 `helm -n {namespace} uninstall {release}` 即可删除。
2. 等到 `kubectl -n {namespace} get pods` 不再列出该集群的 Pod。所需时间取决于 Pod 实际停止用了多久。
3. 删除命名空间。命名空间里已经没有 Doris 的 Pod，就不会再按优雅终止期等待。

不要为了省时间强制删除 Pod（`--grace-period=0 --force`）。
StatefulSet 还在时，它会立刻重建这些 Pod；强制停止也会跳过优雅停止。
