# 管理账号与首次部署密码

**配置管理凭据只告诉 Operator 和节点如何登录 FE。** Operator 不执行建用户、授权或改密的 SQL。设置前先确认 Doris 镜像支持的初始化方式。

| 场景 | 操作 |
| --- | --- |
| 首次部署 | 先配置非空的 root 初始密码，并提供匹配的 root 管理凭据。 |
| 使用专用管理账号 | 在 Doris 中创建并授权，验证新账号后再切换凭据。 |
| 接管或升级已有集群 | 使用已存在且可登录的账号。更新 Secret 或重建 Pod 不会修改数据库密码。 |

一些旧镜像的启动脚本会尝试用空密码 root 远程创建非 root 账号并授予 `NODE_PRIV`。这个流程依赖镜像与数据库的登录策略。启用[安全初始化](https://github.com/apache/doris/pull/70495)的新数据库默认只允许空密码 root 在本机初始化。不要为自动建号而开放远程空密码登录。

管理凭据可以使用 Secrets Store CSI、Kubernetes Secret（`spec.authSecret`）或已弃用的 `spec.adminUser`。请只选择一种方式。root 初始密码单独配置。

使用 `spec.authSecret` 时必须提供 password 键。若省略 username，Operator 执行管理 SQL 时默认使用 root。旧集群同时设置了 adminUser 或组件环境变量时，节点仍可能使用原来的 USER。**升级或删除覆盖配置前**，请先在 Secret 中写明目标账号和密码，确认可以登录当前 FE 并验证新节点能加入，然后再移除重复来源。修改凭据引用不会修改数据库中的密码。

**弹性伸缩需要额外权限。** 启用 CN 或计算组的自动伸缩（`elasticity`）时，Operator 会执行 `ADMIN SHOW FRONTEND CONFIG` 读取 FE 配置。除 `NODE_PRIV` 外还需 `ADMIN_PRIV`，否则伸缩池会进入 `Blocked`。参见[弹性伸缩](elasticity.md)。

查看事件中的 ManagementCredentialConflict 和 ManagementSecretUnavailable。资源协调完成不代表凭据已验证。执行管理 SQL 前会重新读取 Secret。若 FE 拒绝登录（MySQL 1045），滚动更新可能报告 ManagementLoginFailed，此时请先修正凭据。

## 通过 Secrets Store CSI 提供管理凭据

`DorisCluster` 和 `DorisDisaggregatedCluster` 均可让节点与 Operator 分别只读挂载外部凭据，无需同步到 Kubernetes Secret。请先升级 CRD 和 Operator，安装 [Secrets Store CSI Driver](https://secrets-store-csi-driver.sigs.k8s.io/getting-started/usage) 和对应的 Provider。

### 准备账号和文件

请使用已有的 root 或具备 `NODE_PRIV` 权限的专用账号。配置 CSI 前先验证账号可以登录 Doris。专用账号的创建和授权步骤见下文。

分别在[节点 Pod 和 Operator Pod 所在的命名空间](https://secrets-store-csi-driver.sigs.k8s.io/concepts#secretproviderclass)创建 SecretProviderClass，授权各自的服务账号读取同一份外部登录凭据。如需避免同步 Kubernetes Secret，两端都不要配置 `secretObjects`。卷根目录需提供两个可读文件。

| 文件 | 内容 |
| --- | --- |
| `username` | 登录用户名。禁止使用 `admin` 或包含冒号的名称。 |
| `password` | 登录明文密码。请勿同时提供仅用于 root 初始化的 `passwordHash`。 |

两个值均不能为空，允许末尾有一个 LF。由于镜像脚本会把凭据作为 Shell 参数传递，值中不能包含 ASCII 空白字符或 NUL。请使用包含 Bash 且启动脚本支持读取 `/etc/basic_auth` 的镜像。主容器每次启动前都会校验文件。Operator 不将凭据内容写入 Pod 配置、ConfigMap 或事件。镜像脚本可能通过命令行参数向客户端传递凭据，请使用可信镜像并限制 Pod 访问权限。

### 先配置 Operator 绑定

假设集群位于 `analytics` 命名空间，名称为 `warehouse`。管理员在 **Operator Helm Chart** 中配置以下内容。`warehouse-login` 必须位于 Operator 所在的命名空间。集群资源无法指定 Operator 的挂载路径或选择 Operator 端的类。

```yaml
dorisOperator:
  managementBindings:
    - kind: DorisCluster
      namespace: analytics
      name: warehouse
      authSecretProviderClass: node-login
      operatorSecretProviderClass: warehouse-login
```

使用 YAML 部署时，在 Operator Deployment 的 Pod 配置中追加以下卷和挂载，保留已有配置。`management` 后的四段路径依次为集群类型、命名空间、集群资源名称和节点端类名。存算分离集群请将类型改为 `DorisDisaggregatedCluster`。

```yaml
volumes:
  - name: management-0
    csi:
      driver: secrets-store.csi.k8s.io
      readOnly: true
      volumeAttributes:
        secretProviderClass: warehouse-login
containers:
  - name: dorisoperator  # 与现有容器名一致
    volumeMounts:
      - name: management-0
        mountPath: /var/run/doris-operator/management/DorisCluster/analytics/warehouse/node-login
        readOnly: true
```

先等 Operator 完成滚动更新。任一 CSI 卷挂载失败都可能影响整个 Operator Pod 启动。绑定按名称匹配，同名资源重建后仍会生效。复用集群名或命名空间前请移除旧绑定。

### 配置集群

在 `analytics` 下的集群中设置以下字段，同时移除 `authSecret` 和 `adminUser`。无需设置 root 初始化引用。

```yaml
spec:
  authSecretProviderClass: node-login
```

Operator 将 `node-login` 只读挂载到 FE、BE、CN 和 Broker 主容器的 `/etc/basic_auth`，存算分离集群则挂载到 FE 和计算组主容器。请勿让其他挂载覆盖该路径，也不要设置 `USER` 或 `PASSWD` 环境变量。Operator 端绑定缺失或文件无效时，调谐会暂停，集群条件会显示 `InvalidConfiguration`。排查时请检查集群条件、Operator Pod 事件和节点容器启动日志。Operator 无法验证两个类是否映射到同一份凭据，也无法预先验证账号权限。

### 轮换凭据

Operator 每次执行管理 SQL 前都会重新读取挂载文件，节点在启动时读取。文件内容更新不会修改数据库密码或自动触发 Pod 滚动更新。建议先创建第二个具备管理权限的账号，更新两端外部凭据，等待 [CSI 轮换](https://secrets-store-csi-driver.sigs.k8s.io/topics/secret-auto-rotation) 或滚动更新 Operator Pod，然后逐步重启节点。验证节点注册和 Operator 管理 SQL 均成功后，再停用旧账号。如需修改类名，先添加新绑定，再更新集群引用。修改集群引用会改变 Pod 模板，可能触发节点滚动重启。

## 集群部署配置 root 用户密码

显式初始化时，请从以下两种来源中选择一种。`spec.feSpec.initialRootPasswordSecretProviderClass` 仅适用于 `DorisCluster`。两种方式都需要为节点和 Operator 配置匹配的登录凭据。

**镜像版本很重要。** 包含 [Doris #72147](https://github.com/apache/doris/pull/72147) 的 Kubernetes 启动脚本在 FE-0 没有本地元数据、未发现现有集群且未显式设置 `initial_root_password` 时，可用 root 登录凭据中的非空密码初始化 root。显式初始密码优先。非 root 凭据不会用于初始化 root。使用这一能力前请核对实际部署的 FE 镜像，单独升级 Operator 不会改变镜像脚本。

### 引用已有的 SecretProviderClass

先升级 DorisCluster CRD 和 Operator，安装 [Secrets Store CSI Driver](https://secrets-store-csi-driver.sigs.k8s.io/getting-started/usage) 和对应的 Provider。在 DorisCluster 所在的命名空间中准备一个允许 FE 服务账号访问的 SecretProviderClass。卷根目录必须提供内容为 `root` 的 `username` 文件，并从下表中选择一个密码文件。FE 运行用户需要有权读取这两个文件。

| 密码文件 | 内容 | 初始化容器的处理方式 |
| --- | --- | --- |
| `passwordHash` | 预先计算的 Doris 两阶段 SHA-1 哈希，以 `*` 开头，后接 40 位十六进制字符 | 校验格式，将字母转为大写，直接使用 |
| `password` | 单行明文密码，至少包含一个非空白字符 | 使用 OpenSSL 计算两阶段 SHA-1 哈希 |

如需避免通过 CSI 挂载 root 明文密码，请参照下文的 Java 或 Go 示例在集群外计算哈希，将结果存入外部密钥管理系统，让 Provider 仅提供 `username` 和 `passwordHash`。哈希也应作为敏感数据保管。

初始化容器按文件名识别格式，放在 `password` 中的内容始终按明文计算哈希。两个密码文件同时存在、都不存在或哈希格式错误时，初始化会失败。

两个文件末尾均可有一个 LF 或 CRLF。密码中的其他空格会保留。文件内容不能包含内嵌换行或 NUL 字节。

两种方式使用相同的 DorisCluster 配置。示例中的 `doris-management` 是单独提供的 basic-auth Secret，用于节点注册和 Operator 登录。

```yaml
spec:
  authSecret: doris-management
  feSpec:
    initialRootPasswordSecretProviderClass: doris-root
```

只有 `prepare-initial-root-password` 初始化容器会以只读方式挂载 CSI 卷。它使用 FE 镜像，校验两个文件，在堆内存和运行时配置准备完成后，将哈希写入 Pod 内的私有 `fe.conf` 副本。Operator 不读取挂载的凭据，也不会将其复制为 Kubernetes Secret。如无需 CSI 同步 Secret，请勿在类中设置 `secretObjects`。

请使用 FE 默认路径和包含 Bash 及常用 Unix 工具的镜像。选择 `password` 时还需 OpenSSL。该功能不支持直接挂载 FE 安装目录下的配置文件，也不支持外部 `custom_config_dir` 路径。请勿同时在 `fe.conf` 或 `fe_custom.conf` 中设置 `initial_root_password`。配置冲突、挂载失败或文件无效都会阻止 FE 启动，可查看 DorisCluster 的 conditions、Pod 事件和初始化容器日志排查。

首个 FE 仅在创建数据库时初始化 root 密码。保留此字段期间，每个新建的 FE Pod 仍需成功挂载该类。更换挂载的密码或重建 Pod 不会修改已有数据库的密码。

升级已有集群时，省略该字段即可保持原有 Pod 模板，无需安装 CSI 驱动。新增、修改或删除该引用会改变 FE Pod 模板，可能触发滚动重启。

**管理凭据独立配置。** `passwordHash` 仅用于初始化，通过 `spec.authSecret` 或 `spec.authSecretProviderClass` 管理集群时仍需提供登录明文密码。若使用专用账号，请先确保账号已存在并拥有 `NODE_PRIV` 权限，此功能不会自动创建该账号。

### 在 fe.conf 中设置哈希

`initial_root_password` 使用 MySQL 原生密码格式的两阶段 SHA-1 哈希。以下输入仅供演示，请勿将真实密码写入源码。

Java 代码实现两阶段 SHA-1 哈希
```java
import org.apache.commons.codec.digest.DigestUtils;

public static void main( String[] args ) {
      //the original password
      String a = "123456";
      String b = DigestUtils.sha1Hex(DigestUtils.sha1(a.getBytes(java.nio.charset.StandardCharsets.UTF_8))).toUpperCase();
      // Print the formatted hash.
      System.out.println("*"+b);
  }
```
Go 示例
```go
import (
"crypto/sha1"
"encoding/hex"
"fmt"
"strings"
)

func main() {
	//original password
	plan := "123456"
	//the first stage hash.
	h := sha1.New()
	h.Write([]byte(plan))
	eb := h.Sum(nil)

	//the two stage hash.
	h.Reset()
	h.Write(eb)
	teb := h.Sum(nil)
	dst := hex.EncodeToString(teb)
	tes := strings.ToUpper(fmt.Sprintf("%s", dst))
	// Print the formatted hash.
	fmt.Println("*"+tes)
}
```
将结果设为首个 FE 的 `initial_root_password`。哈希同样是敏感信息，请限制配置文件的读取权限。节点注册和 Operator 登录需要与哈希匹配的原始密码，不能使用哈希登录。

### 提供首次登录凭据

先确认节点镜像支持读取 `/etc/basic_auth`。在集群命名空间中准备名为 `doris-root-login` 的 `kubernetes.io/basic-auth` Secret，显式提供 `username`（`root`）和 `password`（与初始密码一致）。在集群资源中引用它。

```yaml
spec:
  authSecret: doris-root-login
```

使用 `doris` Helm Chart 时，对应的 values 字段为 `dorisCluster.authSecretName`。若使用 CSI，按上文绑定两个挂载端。确认 FE 可接受登录，检查 `SHOW FRONTENDS;` 和 `SHOW BACKENDS;` 中预期节点是否已加入。

## 切换到专用管理账号

1. 使用有权建用户和授权的账号连接 FE。确认用户名未被占用，再将下面的示例密码替换为独立生成的密码。请使用受保护的 SQL 客户端并避免在历史记录中保存密码。根据部署环境限制允许登录的来源。

   ```sql
   CREATE USER 'node_manager' IDENTIFIED BY '<generated-password>';
   GRANT NODE_PRIV ON *.*.* TO 'node_manager';
   ```

2. 从节点和 Operator 可用的网络路径，用新账号另开连接，检查授权和成员信息。启用自动伸缩时还要核实 `ADMIN_PRIV`。如果身份、权限或成员信息不符合预期，先不要切换。

   ```sql
   SHOW GRANTS;
   SHOW FRONTENDS;
   SHOW BACKENDS;
   ```

3. 新建名为 `doris-node-login` 的 basic-auth Secret，写入 `username`（`node_manager`）和匹配的 `password`。只修改集群的管理凭据引用。保留独立的 root 初始化配置。使用 CSI 时同时更新节点端和 Operator 端的凭据。

   ```yaml
   spec:
     authSecret: doris-node-login
   ```

4. 修改引用可能触发滚动更新。确认新节点成功注册、Operator 管理 SQL 成功后再停用旧管理凭据。若出现 `ManagementLoginFailed` 或 MySQL 1045，先恢复已验证的引用，再核对用户名、密码和权限。切勿删除仍供初始化容器或其他组件挂载的凭据。

详情请参阅 [CREATE USER](https://doris.apache.org/docs/dev/sql-manual/sql-statements/account-management/CREATE-USER/) 和 [GRANT](https://doris.apache.org/docs/dev/sql-manual/sql-statements/account-management/GRANT-TO/)。
