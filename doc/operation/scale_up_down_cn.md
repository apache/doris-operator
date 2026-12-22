# Doris 扩缩容

存算一体集群（`DorisCluster`）缩容时，**先在 Doris 中完成 BE 退役，再降低 `spec.beSpec.replicas`**。直接减少副本可能在数据迁移完成前删除 Pod。具体步骤见[手动缩容](#手动缩容)。

## 获取 DorisCluster 资源

```shell
kubectl -n default get doriscluster
NAME                  FESTATUS    BESTATUS    CNSTATUS   BROKERSTATUS
doriscluster-sample   available   available
```
## 扩容

以下示例仅用于增加副本数。

### FE扩容

调整 FE 数量时请修改 `spec.feSpec.replicas`。从已有 DorisCluster 中删除整个 `spec.feSpec` 会删除受管 FE 的 StatefulSet 和内外两个 Service。移除前请先将客户端及剩余组件切换到可用的外部 FE。此清理流程会跳过 FE 的 PVC 回收。

**查看当前FE服务数量**  
```shell
kubectl -n default get pods -l "app.kubernetes.io/component=fe"
NAME                       READY   STATUS    RESTARTS       AGE
doriscluster-sample-fe-0   1/1     Running   0              10d
```
**扩容FE**  
```shell
kubectl -n default patch doriscluster doriscluster-sample --type merge --patch '{"spec":{"feSpec":{"replicas":3}}}'
```
**检测扩容结果**  
```shell
kubectl -n default get pods -l "app.kubernetes.io/component=fe"
NAME                       READY   STATUS    RESTARTS   AGE
doriscluster-sample-fe-2   1/1     Running   0          9m37s
doriscluster-sample-fe-1   1/1     Running   0          9m37s
doriscluster-sample-fe-0   1/1     Running   0          8m49s
```
### BE扩容
**查看当前BE服务数量**
```shell
kubectl -n default get pods -l "app.kubernetes.io/component=be"
NAME                       READY   STATUS    RESTARTS      AGE
doriscluster-sample-be-0   1/1     Running   0             3d2h
```
**扩容BE**
```shell
 kubectl -n default patch doriscluster doriscluster-sample --type merge --patch '{"spec":{"beSpec":{"replicas":3}}}'
```
**查看扩容结果**
```shell
 kubectl -n default get pods -l "app.kubernetes.io/component=be"
NAME                       READY   STATUS    RESTARTS      AGE
doriscluster-sample-be-0   1/1     Running   0             3d2h
doriscluster-sample-be-2   1/1     Running   0             12m
doriscluster-sample-be-1   1/1     Running   0             12m
```

## 手动缩容

本节适用于 `DorisCluster`。存算分离计算组见下一节。开始前请检查备份，暂停并行升级和其他扩缩容操作，使用有权查看和调整集群成员的账号。若由 Helm 或 GitOps 管理，请在指定步骤通过原配置源修改副本数。不要直接修改 StatefulSet 或删除 Pod。

### 每次下线一台 BE

以 `default` 命名空间中的 `doriscluster-sample` 从 4 台 BE 缩至 3 台为例。**第 4 步之前保持 4 个副本**。如需继续缩容，请对下一台 BE 重复完整步骤。

1. **核对最大序号的 Pod 和数据库成员。** 检查集群配置、StatefulSet 和 Pod。4 个副本对应的目标为 `be-3`。若选择其他序号，Kubernetes 将删除与退役目标不同的 Pod。数量不一致或有成员异常时先停止。

   ```sh
   kubectl -n default get doriscluster doriscluster-sample -o yaml
   kubectl -n default get sts doriscluster-sample-be
   kubectl -n default get pods -o wide
   ```

   连接 FE，检查成员和数据分片健康状况。

   ```sql
   SHOW FRONTENDS;
   SHOW BACKENDS;
   SHOW PROC '/statistic';
   ADMIN SHOW FRONTEND CONFIG LIKE 'drop_backend_after_decommission';
   ```

   记录目标的 `BackendId`、主机地址和 `HeartbeatPort`。确认其完整域名或当前 Pod IP 只对应一条记录。检查剩余 BE 的可用空间、分区副本数和标签分布是否满足要求。例如，剩余 2 台 BE 无法容纳同一分片的 3 个副本。

2. **发起数据迁移。** 请将示例地址替换为上一步核实的主机地址和心跳端口，保持该 BE 运行。

   ```sql
   ALTER SYSTEM DECOMMISSION BACKEND "doriscluster-sample-be-3.doriscluster-sample-be-internal.default.svc.cluster.local:9050";
   ```

3. **等待 Doris 完成退役。** 反复查看 `SHOW BACKENDS` 和 `SHOW PROC '/statistic'`。`SystemDecommissioned=true` 表示已开始退役，观察 `TabletNum` 是否下降。启用自动移除时，等待目标成员从名单消失，确认保留的 BE 和数据副本健康，且原地址没有重新注册。不能仅凭分片数为 0 继续缩容。

   如果关闭了自动移除，请停在这一步，由数据库管理员按当前 Doris 版本的流程确认迁移完成并移除成员。若迁移停滞，检查可用空间、副本分布和未完成的事务，切勿强制删除。若要取消仍在进行的退役，请先确认该 BE 仍在名单中，再用已核实的地址执行 `CANCEL DECOMMISSION BACKEND "host:heartbeat_port";` 并检查恢复结果。参见 [Doris 扩缩容说明](https://doris.apache.org/zh-CN/docs/3.x/admin-manual/cluster-management/elastic-expansion/)。

4. **将期望副本数减一。** 再次确认目标仍未注册。以下命令会先检查副本数是否仍为 4。

   ```sh
   kubectl -n default patch doriscluster doriscluster-sample --type=json -p='[{"op":"test","path":"/spec/beSpec/replicas","value":4},{"op":"replace","path":"/spec/beSpec/replicas","value":3}]'
   kubectl -n default get sts doriscluster-sample-be
   kubectl -n default get pods -o wide
   ```

   等待 `be-3` 退出、保留的 3 个 Pod 全部就绪，再检查 Doris 成员和数据副本健康状况。确认无需恢复后再考虑回收 PVC。若已经误缩容，先保留原卷，由管理员核对原节点身份和剩余副本后决定恢复方式。

### 每次下线一台 FE Observer

先执行 `SHOW FRONTENDS;`，将每个 FE Pod 与实际角色逐一对应。例如，4 台 FE 且 `electionNumber: 3` 时，仅当 `fe-3` 是唯一的 Observer，且其余 3 个投票成员都健康时，才执行以下操作。若有残留、缺失或无法唯一匹配的记录，先停止。不要调低 `electionNumber` 来移除投票成员。

```sh
kubectl -n default patch doriscluster doriscluster-sample --type=json -p='[{"op":"test","path":"/spec/feSpec/replicas","value":4},{"op":"replace","path":"/spec/feSpec/replicas","value":3}]'
```

Operator 会使用管理凭据先移除 Observer，再缩减 StatefulSet。无需再手动提交删除 SQL。确认 `fe-3` 已从 Kubernetes 和 `SHOW FRONTENDS` 中消失，其余 FE 存活且仅有一个主节点。若操作失败，先检查集群事件和管理凭据。

## 存算分离计算组退役缩容

设置 `spec.enableDecommission: true` 后，下调计算组的 `replicas` 会启动持久化缩容任务。
Operator 通过 MS `get_cluster` 返回的节点状态判断退役完成，不再仅凭
`SystemDecommissioned` 或 `TabletNum` 推断，避免不同 SelectDB Cloud 版本的字段语义差异。

对于本次缩容范围内的节点，Operator 可以接管用户手动执行的退役 SQL。
旧版内核可能已在 FE 标记 `SystemDecommissioned=true`，而 MS 仍为 `RUNNING`；
此时继续等待，不重复提交。只执行 SQL、不修改 CR 副本数，不会触发 Kubernetes Pod 缩容。

MS 返回 `DECOMMISSIONED` 后，等待两个 FE 同步周期（至少 20 秒），兼顾配置文件和 FE 当前配置。
所有已注册 FE（包含 Observer）需要可访问。DROP 前检查 FE 的退役状态，
DROP 后确认 MS 和所有 FE 均已移除目标，并在同步等待期后再次确认，再下调 StatefulSet 副本数。
MS 查询失败、未知状态、节点身份变化或 DROP 失败都会阻断缩容。

任务记录保存在 StatefulSet 注解 `doris.disaggregated.cluster/decommission-action`，无需更新 CRD。
任务停滞时检查该注解和集群 Warning 事件；完成前保持副本目标和 `enableDecommission` 不变。
SQL 提交结果不确定时不会自动重发，应核对目标的 MS/FE 状态，必要时手动完成退役；
未经核对记录中的目标节点，不要清除活动任务注解来强制重试。
Operator 需要访问 MS 管理 HTTP 端口和各 FE 查询端口，并具有查看 FE 配置的权限。
