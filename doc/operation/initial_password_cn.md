# 配置管理集群的用户名密码
Doris 节点的管理需要通过用户名、密码以 mysql 协议连接活着的 fe 节点进行操作。Doris 实现[类似 RBAC 的权限管理机制](https://doris.apache.org/zh-CN/docs/admin-manual/auth/authentication-and-authorization?_highlight=rbac#doris-%E5%86%85%E7%BD%AE%E7%9A%84%E9%89%B4%E6%9D%83%E6%96%B9%E6%A1%88)，节点的管理需要用户拥有 [Node_priv](https://doris.apache.org/zh-CN/docs/admin-manual/auth/authentication-and-authorization#%E6%9D%83%E9%99%90%E7%B1%BB%E5%9E%8B) 权限。Doris Operator 默认使用拥有所有权限的 root 用户无密码模式对 DorisCluster 资源配置的集群进行部署和管理。 root 用户添加密码后，需要在 DorisCluster 资源中显示配置拥有 Node_Priv 权限的用户名和密码，以便 Doris Operator 对集群进行自动化管理操作。   
管理凭据可以使用 Secrets Store CSI、Kubernetes Secret（`spec.authSecret`）或已弃用的 `spec.adminUser`。请只选择一种方式。root 初始密码单独配置。

使用 `spec.authSecret` 时必须提供 password 键。若省略 username，Operator 执行管理 SQL 时默认使用 root。旧集群同时设置了 adminUser 或组件环境变量时，节点仍可能使用原来的 USER。**升级或删除覆盖配置前**，请先在 Secret 中写明目标账号和密码，确认可以登录当前 FE 并验证新节点能加入，然后再移除重复来源。修改凭据引用不会修改数据库中的密码。

**弹性伸缩需要的权限多于 NODE_PRIV。** 如果为 CN 或计算组启用自动伸缩（`elasticity`），管理账号还需要 ADMIN_PRIV：接管伸缩池之前，Operator 要用 `ADMIN SHOW FRONTEND CONFIG` 读取 FE 配置。只有 NODE_PRIV 的账号（包括按下文自动创建的账号）会让伸缩池在任何一步之前就进入 `Blocked`。详见 [elasticity](elasticity.md)。

查看事件中的 ManagementCredentialConflict 和 ManagementSecretUnavailable。资源协调完成不代表凭据已验证。执行管理 SQL 前会重新读取 Secret。若 FE 拒绝登录（MySQL 1045），滚动更新可能报告 ManagementLoginFailed，此时请先修正凭据。

## 通过 Secrets Store CSI 提供管理凭据

`DorisCluster` 和 `DorisDisaggregatedCluster` 均可让节点与 Operator 分别只读挂载外部凭据，无需同步到 Kubernetes Secret。请先升级 CRD 和 Operator，安装 [Secrets Store CSI Driver](https://secrets-store-csi-driver.sigs.k8s.io/getting-started/usage) 和对应的 Provider。

### 准备账号和文件

使用已有的 root 或具备 `NODE_PRIV` 权限的专用账号。专用账号的创建和授权步骤见下文。若新集群初始化时设置了 root 密码，可先用匹配的 root 登录凭据启动，创建并授权专用账号后，再切换两端的凭据。Operator 不执行创建账号、授权或修改密码的 SQL。部分 Doris 镜像会先尝试无密码 root 登录，并可能在 root 无密码时创建账号。请设置数据库 root 密码以关闭无密码访问。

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

部署时只能选择一种 root 初始密码来源。无论选择哪种方式，节点加入集群和 Operator 执行 SQL 时使用的管理凭据都需要单独配置。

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

Doris 支持将 root 的用户以密文的形式配置在 fe.conf 中，在 Doris 首次部署时配置 root 用户的密码，请按照如下步骤操作，以便让 Doris Operator 能够自动管理集群节点：  
**1. 构建 root 加密密码**  
Doris 支持密文的方式在 [fe 的配置文件](https://doris.apache.org/zh-CN/docs/admin-manual/config/fe-config?_highlight=initial_#initial_root_password)中设置 root 用户的密码，密码的加密方式是采用 2 阶段 SHA-1 加密实现。代码实现如下:  
Java 代码实现两阶段 SHA-1 哈希
```java
import org.apache.commons.codec.digest.DigestUtils;

public static void main( String[] args ) {
      //the original password
      String a = "123456";
      String b = DigestUtils.sha1Hex(DigestUtils.sha1(a.getBytes())).toUpperCase();
      //output the 2 stage encrypted password.
      System.out.println("*"+b);
  }
```
golang 代码实现 2 阶段 SHA-1 加密：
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
	//the first stage encryption.
	h := sha1.New()
	h.Write([]byte(plan))
	eb := h.Sum(nil)

	//the two stage encryption.
	h.Reset()
	h.Write(eb)
	teb := h.Sum(nil)
	dst := hex.EncodeToString(teb)
	tes := strings.ToUpper(fmt.Sprintf("%s", dst))
	//output the 2 stage encrypted password. 
	fmt.Println("*"+tes)
}
```
将加密后的密码按照配置文件格式要求配置到 fe.conf 中， 根据[集群参数配置章节](https://doris.apache.org/zh-CN/docs/install/cluster-deployment/k8s-deploy/install-config-cluster#%E9%9B%86%E7%BE%A4%E5%8F%82%E6%95%B0%E9%85%8D%E7%BD%AE)的介绍将配置文件以 configmap 的形式下发到 k8s 集中。  
**2. 构建 DorisCluster 资源**  
配置文件设置了 root 初始化密码，Doris fe 第一个节点启动后 root 的密码会立即生效，其他节点加入集群需要 Doris Operator 使用 root 用户名 + 密码的方式来操作。需要在部署的 DorisCluster 资源中指定用户名 + 密码，以便 Doris Operator 自动管理集群节点。
- 环境变量方式  
    将用户名 root 和密码配置到 DorisCluster 资源中的 ".spec.adminUser.name" 和 ".spec.adminUser.password" 字段，Doris Operator 会自动将下列配置转为容器的环境变量使用，容器内的辅助服务会使用环境变量配置的用户名和密码来添加自身到指定的集群。配置格式如下：
    ```yaml
    spec:
      adminUser:
        name: root
        password: ${password}
    ```
    其中，${password} 为 root 的非加密密码。
- Secret 方式  
    Doris Operator 提供使用 [Basic authentication Secret](https://kubernetes.io/docs/concepts/configuration/secret/#basic-authentication-secret) 来指定管理节点的用户名和密码，DorisCluster 资源配置需要使用的 Secret 后，Doris Operator 会自动将 Secret 以文件形式挂载到容器指定位置，容器的辅助服务会解析出文件的用户名和密码来自动添加自身到指定集群。basic-authentication-secret 的 stringData 只包含 2 个字段： username 和 password 。使用 Secret 配置管理用户名和密码流程如下：  
    a. 配置需要使用的 Secret  
    按照如下格式配置需要使用的 Basic authentication Secret ：
    ```yaml
    stringData:
      username: root
      password: ${password}
    ```
    其中 ${password} 为 root 设置的非加密密码。  
    将 Secret 通过 `kubectl -n ${namespace} apply -f ${secretFileName}.yaml` 将更新后的 Secret 部署到 k8s 集群中。其中 ${namespace} 为 DorisCluster 资源需要部署的命名空间，${secretFileName} 为需要部署的 Secret 的文件名称。  
    b. 配置需要部署的 DorisCluster 资源  
    配置 DorisCluster 指定需要使用的 Secret 格式如下：
    ```yaml
    spec:
      authSecret: ${secretName}
    ```
    其中，${secretName} 为包含 root 用户名和密码的 Secret 名称。
## 部署时自动创建非 root 管理用户和密码（推荐）
在首次部署时不设置 root 的初始化密码，通过环境变量或者 Secret 的方式设置非 root 用户和登录密码。 Doris 容器的辅助服务会自动在数据库中创建配置的用户，设置密码和赋予 Node_priv 权限, Doris Operator 会以自动创建的用户名和密码管理集群节点。
- 环境变量模式  
    按照如下格式配置需要部署的 DorisCluster 资源：
    ```yaml
    spec:
      adminUser:
        name: ${DB_ADMIN_USER}
        password: ${DB_ADMIN_PASSWD}
    ```
    其中，${DB_ADMIN_USER} 为需要新建拥有管理权限的用户名，${DB_ADMIN_PASSWD} 为新建用户的密码。
- Secret 方式  
    a. 配置需要使用的 Secret  
    按照如下格式配置需要使用的 Basic authentication Secret ：  
    ```yaml
    stringData:
      username: ${DB_ADMIN_USER}
      password: ${DB_ADMIN_PASSWD}
    ```
    其中 ${DB_ADMIN_USER} 为新创建的用户名，${DB_ADMIN_PASSWD} 为新建用户名设置的密码。
    将 Secret 通过 `kubectl -n ${namespace} apply -f ${secretFileName}.yaml` 将更新后的 Secret 部署到 k8s 集群中。其中 ${namespace} 为 DorisCluster 资源需要部署的命名空间，${secretFileName} 为需要部署的 Secret 的文件名称。
    b. 配置需要使用 Secret 的 DorisCluster 资源  
    按照如下格式更新 DorisCluster 资源：
    ```yaml
    spec:
      authSecret: ${secretName}
    ```
    其中，${secretName} 为部署的 Basic authentication Secret 的名称。  

:::tip 提示
- 部署后请设置 root 的密码，Doris Operator 会转为使用自动新建的用户名和密码管理节点，请避免删除自动化创建的用户。  
:::
## 集群部署后设置 root 用户密码
Doris 集群在部署后设置了 root 用户的密码，需要配置一个拥有 [Node_priv](https://doris.apache.org/zh-CN/docs/admin-manual/auth/authentication-and-authorization/#%E6%9D%83%E9%99%90%E7%B1%BB%E5%9E%8B) 权限的用户到 DorisCluster 资源中，以便 Doris Operator 自动化的管理集群节点。此用户名不建议使用 root ， 请参考[用户新建和权限赋值章节](https://doris.apache.org/zh-CN/docs/sql-manual/sql-statements/Account-Management-Statements/CREATE-USER)来创建新用户并赋予 Node_priv 权限。创建用户后，通过环境变量或者 Secret 的方式指定新的管理用户和密码，并配置对应的 DorisCluster 资源。
1. 新建拥有 Node_priv 权限用户
使用 mysql 协议连接数据库后，使用如下命令可以创建一个简易的仅拥有 Node_priv 权限的用户并设置密码。
```shell
CREATE USER '${DB_ADMIN_USER}' IDENTIFIED BY '${DB_ADMIN_PASSWD}';
```
其中 ${DB_ADMIN_USER} 为希望创建的用户名，${DB_ADMIN_PASSWD} 为希望为新建用户设置的密码。
2. 给新建用户赋予 Node_priv 权限  
使用 mysql 协议连接数据库后，使用如下命令赋予新建用户 Node_priv 权限。
```shell
GRANT NODE_PRIV ON *.*.* TO ${DB_ADMIN_USER};
```
其中，${DB_ADMIN_USER} 为新创建的用户名。  
新建用户，设置密码，以及赋予权限详细使用，请参考官方文档 [CREATE-USER](https://doris.apache.org/zh-CN/docs/sql-manual/sql-statements/Account-Management-Statements/CREATE-USER/) 部分。  
3. 配置 DorisCluster 资源  
- 环境变量方式  
    将新创建的用户名和密码配置到 DorisCluster 资源中的 ".spec.adminUser.name" 和 ".spec.adminUser.password" 字段，Doris Operator 会自动将下列配置转为容器的环境变量。容器内的辅助服务会使用环境变量配置的用户名和密码来添加自身到指定的集群。配置格式如下：
    ```yaml
    spec:
      adminUser:
        name: ${DB_ADMIN_USER}
        password: ${DB_ADMIN_PASSWD}
    ```
    其中，${DB_ADMIN_USER} 为新建的用户名，${DB_ADMIN_PASSWD} 为新建用户设置的密码。
- Secret 方式  
a. 配置需要使用的 Secret  
    按照如下格式配置需要使用的 Basic authentication Secret ：
    ```yaml
    stringData:
      username: ${DB_ADMIN_USER}
      password: ${DB_ADMIN_PASSWD}
    ```
    其中 ${DB_ADMIN_USER} 为新创建的用户名，${DB_ADMIN_PASSWD} 为新建用户名设置的密码。  
    将 Secret 通过 `kubectl -n ${namespace} apply -f ${secretFileName}.yaml` 将配置好的 Secret 部署到 k8s 集群中。其中 ${namespace} 为 DorisCluster 资源需要部署的命名空间，${secretFileName} 为需要部署的 Secret 的文件名称。
b. 更新需要使用 Secret 的 DorisCluster 资源  
    按照如下格式更新 DorisCluster 资源：
    ```yaml
    spec:
      authSecret: ${secretName}
    ```
    其中，${secretName} 为部署的 Basic authentication Secret 的名称。  

:::tip 提示  
- 部署后设置 root 密码，并配置新的拥有管理节点的用户名和密码后，会引起存量服务滚动重启一次。    
:::
