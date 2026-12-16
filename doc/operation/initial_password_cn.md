# 配置管理集群的用户名密码
Doris 节点的管理需要通过用户名、密码以 mysql 协议连接活着的 fe 节点进行操作。Doris 实现[类似 RBAC 的权限管理机制](https://doris.apache.org/zh-CN/docs/admin-manual/auth/authentication-and-authorization?_highlight=rbac#doris-%E5%86%85%E7%BD%AE%E7%9A%84%E9%89%B4%E6%9D%83%E6%96%B9%E6%A1%88)，节点的管理需要用户拥有 [Node_priv](https://doris.apache.org/zh-CN/docs/admin-manual/auth/authentication-and-authorization#%E6%9D%83%E9%99%90%E7%B1%BB%E5%9E%8B) 权限。Doris Operator 默认使用拥有所有权限的 root 用户无密码模式对 DorisCluster 资源配置的集群进行部署和管理。 root 用户添加密码后，需要在 DorisCluster 资源中显示配置拥有 Node_Priv 权限的用户名和密码，以便 Doris Operator 对集群进行自动化管理操作。   
DorisCluster 资源提供两种方式来配置管理集群节点所需的用户名、密码，包括：环境变量配置的方式，以及使用 [Secret](https://kubernetes.io/docs/concepts/configuration/secret/) 配置的方式。配置集群管理的用户名和密码分为 3 种情况：  
- 集群部署需初始化 root 用户密码；  
- root 无密码部署下，自动化设置拥有管理权限的非 root 用户；  
- 集群 root 无密码模式部署后，设置 root 用户密码。  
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

**管理凭据独立配置。** `passwordHash` 仅用于初始化，不能用作 `spec.authSecret` 中的登录密码。如果使用 root 管理集群，该 Secret 仍需保存 root 的明文密码。若使用专用账号，请先确保账号已存在并拥有 `NODE_PRIV` 权限，此功能不会自动创建该账号。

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
