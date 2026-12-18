[English](delete_cluster.md) | 中文

# 删除 Doris 集群

删除 DorisCluster 或 DorisDisaggregatedCluster 时，Pod 会优雅停止，所以需要一段时间。
删除包含 Doris 集群的命名空间可能要几分钟。这是正常现象，命名空间并没有卡住。

## 为什么要几分钟

- Pod 的优雅终止期包含执行 `preStop` 钩子的时间。进程可以提前退出。
- FE Pod 的优雅终止期默认为 330 秒。若 `fe.conf` 中的 `grace_shutdown_wait_seconds` 为正数，则使用该值。
- 对于 BE、CN 和计算组的 Pod，Operator 将 `be.conf` 中的两项等待时间相加，再为停机脚本和进程退出预留 50 秒。
  BE 先等待本机查询完成（`grace_shutdown_wait_seconds`，默认 120 秒），再等待其他 BE 上的查询片段完成（`grace_shutdown_post_delay_seconds`，默认 30 秒）。
  两项都未设置时，优雅终止期为 200 秒。若只将第二项设为 45 秒，则为 215 秒。
- Kubernetes 删除命名空间时，先删除其中的 Pod，等它们停止后，再删除其他资源。
  这种[按序删除命名空间](https://github.com/kubernetes/enhancements/issues/5080)从 Kubernetes 1.33 起默认开启。
- 命名空间控制器按 Pod 的优雅终止期推算下一次检查的时间，而不是在 Pod 实际退出时立即检查。

因此，Pod 退出之后，命名空间里的 StatefulSet、Service 和 PersistentVolumeClaim 还会保留几分钟。
在 Kubernetes 1.37 上测试时，删除一个包含 DorisCluster 的命名空间用了 3.5～5 分钟，而 Pod 在 1 分钟内就已退出。

## 升级 Operator 前检查 BE 配置

两项等待时间都接受 0 到 2147483647 之间的整数，单位为秒。显式设置 0 时，该项按 0 秒计算。
若任一配置值无效，预检和 Operator 会指出需要修正的配置项，并阻止受影响组件的更新。
如果重新计算的优雅终止期发生变化，Pod 模板也会变化，可能触发滚动更新。
现有 Pod 在被替换前仍使用原来的优雅终止期。

## 先删除集群，再删除命名空间

1. 删除集群资源：
   ```shell
   kubectl -n {namespace} delete dorisclusters.doris.apache.org {name}
   # 存算分离集群
   kubectl -n {namespace} delete dorisdisaggregatedcluster {name}
   ```
   用 Helm 安装的集群，执行 `helm -n {namespace} uninstall {release}` 即可删除。
2. 等到 `kubectl -n {namespace} get pods` 不再列出该集群的 Pod。所需时间取决于 Pod 实际停止用了多久。
3. 删除命名空间。命名空间里已经没有 Doris 的 Pod，就不会再按优雅终止期等待。

不要为了省时间强制删除 Pod（`--grace-period=0 --force`）。
StatefulSet 还在时，它会立刻重建这些 Pod；强制停止也会跳过优雅停止。
