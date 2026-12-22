# Configuring the Username and Password for the Management Cluster
The management of Doris nodes requires connecting to the live FE nodes via the MySQL protocol using a username and password for operations. Doris implements [a permission management mechanism similar to RBAC](https://doris.apache.org/zh-CN/docs/admin-manual/auth/authentication-and-authorization?_highlight=rbac#doris-%E5%86%85%E7%BD%AE%E7%9A%84%E9%89%B4%E6%9D%83%E6%96%B9%E6%A1%88), and the management of nodes requires the user to have the [Node_priv](https://doris.apache.org/zh-CN/docs/admin-manual/auth/authentication-and-authorization#%E6%9D%83%E9%99%90%E7%B1%BB%E5%9E%8B) permission. By default, Doris Operator deploys and manages the cluster configured with DorisCluster resources using the root user with all permissions in passwordless mode. After adding a password to the root user, it is necessary to explicitly configure the username and password with Node_Priv permission in the DorisCluster resource, so that Doris Operator can perform automated management operations on the cluster.  
Choose one management source for a cluster. Use Secrets Store CSI, a Kubernetes Secret (`spec.authSecret`) or the deprecated `spec.adminUser` fields. Root initialization is a separate choice.

For `spec.authSecret`, include the password key. A missing username selects root for management SQL. In an older mixed configuration, a node can still use USER from adminUser or envVars when the Secret lacks username. **Before upgrading or removing overrides**, put the intended username and password in the Secret, verify the account against the running FE and confirm a node can join. Only then remove duplicate sources. Changing a reference does not change the database password.

**Elasticity needs more than NODE_PRIV.** If you enable automatic scaling of CN or compute groups (`elasticity`), the management account also needs ADMIN_PRIV: before it takes over a pool, the Operator reads FE configuration with `ADMIN SHOW FRONTEND CONFIG`. An account that has only NODE_PRIV, including one created automatically as described below, leaves the pool `Blocked` before any step. See [elasticity](elasticity.md).

Check events for ManagementCredentialConflict and ManagementSecretUnavailable. A successful resource reconciliation does not verify the login. The Operator reads the Secret again before management SQL. FE login rejection (MySQL 1045) can block a rollout with ManagementLoginFailed. Fix the credentials before continuing.

## Management credentials with Secrets Store CSI

Use this option for a `DorisCluster` or `DorisDisaggregatedCluster` when both the nodes and the Operator need to log in without syncing credentials to a Kubernetes Secret. Upgrade the CRDs and Operator first. Install the [Secrets Store CSI Driver](https://secrets-store-csi-driver.sigs.k8s.io/getting-started/usage) and your provider.

### Prepare the account and files

Use an existing user with `NODE_PRIV` or root. For a dedicated account, follow the CREATE USER and GRANT steps below before switching. For a new database initialized with a root password, bootstrap with the matching root login, provision the dedicated account and then switch both consumers. The Operator does not issue CREATE USER, GRANT or password changes. Some Doris images try passwordless root first and can provision an account if root has no password. Set the database root password to prevent passwordless access.

Create a [SecretProviderClass in each consuming namespace](https://secrets-store-csi-driver.sigs.k8s.io/concepts#secretproviderclass). Grant the respective Pod service accounts access to the same external login. Omit `secretObjects` on both classes to avoid Secret sync. Each volume must expose two readable files at its root.

| File | Required content |
| --- | --- |
| `username` | The login name. Do not use `admin` or a name containing a colon. |
| `password` | The plaintext login password. Omit `passwordHash`, which is only for root initialization. |

Each value must be nonempty with no ASCII whitespace or NUL bytes. One final LF is allowed. The image scripts use shell arguments, so whitespace can change the login. Use images with Bash and entrypoints that read `/etc/basic_auth`. The check runs before each container start. The Operator does not put credential values into Pod specs, ConfigMaps or events. Restrict access to the Pods and use trusted images because the entrypoints can pass credentials to client processes.

### Bind the Operator first

For a cluster named `warehouse` in namespace `analytics`, an administrator installs these **Operator chart** values. The class `warehouse-login` belongs to the Operator namespace. Only the administrator controls the Operator mount.

```yaml
dorisOperator:
  managementBindings:
    - kind: DorisCluster
      namespace: analytics
      name: warehouse
      authSecretProviderClass: node-login
      operatorSecretProviderClass: warehouse-login
```

For a manifest installation, add the following to the Operator Deployment Pod spec, keeping its existing mounts and volumes. The path segments after `management` are the exact cluster kind, namespace, resource name and node class name. Use `DorisDisaggregatedCluster` for a disaggregated cluster.

```yaml
volumes:
  - name: management-0
    csi:
      driver: secrets-store.csi.k8s.io
      readOnly: true
      volumeAttributes:
        secretProviderClass: warehouse-login
containers:
  - name: dorisoperator  # match the existing container
    volumeMounts:
      - name: management-0
        mountPath: /var/run/doris-operator/management/DorisCluster/analytics/warehouse/node-login
        readOnly: true
```

Wait for the Operator rollout. A CSI mount failure can prevent the entire Operator Pod from starting. Remove stale bindings before reusing a cluster name or namespace. Bindings follow names across deletion and recreation.

### Configure the cluster

Set the following field on the cluster in `analytics`. Remove `authSecret` and `adminUser` in the same update. No root initialization reference is required.

```yaml
spec:
  authSecretProviderClass: node-login
```

The Operator mounts `node-login` read-only at `/etc/basic_auth` in the main FE, BE, CN and Broker containers, or in the disaggregated FE and compute containers. Avoid overlapping mounts and `USER` or `PASSWD` environment overrides. A missing or invalid Operator binding blocks reconciliation with `InvalidConfiguration`. Check the cluster conditions, Operator Pod events and node container startup logs. The Operator cannot verify that the two classes map to the same login or that the database grants the required privileges.

### Rotate credentials

The Operator rereads its files for each management SQL operation. Node entrypoints read the files at startup. Changing a mounted file neither changes the database password nor triggers a Pod rollout. For a staged switch, create a second account with `NODE_PRIV`, publish its login on both sides, wait for [CSI rotation](https://secrets-store-csi-driver.sigs.k8s.io/topics/secret-auto-rotation) or roll the Operator Pod, then roll the nodes and verify registration and Operator SQL before retiring the old account. When changing class names, add the new binding before updating the cluster. Changing the cluster reference updates the Pod template and may restart nodes.

## Configuring the Root User Password during Cluster Deployment

Choose one source for the initial root password. Both options require separate management credentials for node registration and Operator SQL operations.

### Use an existing SecretProviderClass

Upgrade the DorisCluster CRD and Operator before setting this field. Install the [Secrets Store CSI Driver](https://secrets-store-csi-driver.sigs.k8s.io/getting-started/usage) and a provider. In the DorisCluster namespace, configure a SecretProviderClass that the FE service account can use. At the root of the volume, expose a `username` file containing exactly `root` and one of the following files. Both files must be readable by the FE user.

| Password file | Contents | What the initializer does |
| --- | --- | --- |
| `passwordHash` | Precomputed two-stage SHA-1 hash in Doris format, `*` followed by 40 hexadecimal digits | Validates the format, converts letters to uppercase and uses the hash directly |
| `password` | Single-line plaintext password with at least one non-whitespace character | Computes the two-stage SHA-1 hash using OpenSSL |

To keep the plaintext root password out of the CSI mount, compute the hash outside the cluster using the Java or Go example below. Store the result in your external secret store and expose only `username` and `passwordHash`. Treat the hash as sensitive.

The file name determines the format. The initializer always hashes the contents of `password` as plaintext. It fails if both password files are present, neither is present or the hash is malformed.

One trailing LF or CRLF is optional. Other spaces are preserved. Embedded line breaks and NUL bytes are invalid.

Both options use the same DorisCluster settings. In this example, `doris-management` is a separate basic-auth Secret for node registration and Operator login.

```yaml
spec:
  authSecret: doris-management
  feSpec:
    initialRootPasswordSecretProviderClass: doris-root
```

Only the `prepare-initial-root-password` init container mounts the CSI volume, read-only. It uses the FE image, validates both files and adds the two-stage SHA-1 hash to a private copy of `fe.conf` after heap and runtime configuration preparation. The Operator does not read the mounted credentials or create a Secret from them. Keep `secretObjects` unset on the class if you do not want CSI Secret sync.

Use the standard FE paths and an image with Bash and standard Unix utilities. Only the `password` option requires OpenSSL. Direct configuration mounts under the FE home and external `custom_config_dir` paths are unsupported. Do not set `initial_root_password` in `fe.conf` or `fe_custom.conf`. A conflict, a failed mount or invalid input blocks startup. Check the DorisCluster conditions, Pod events and init container logs.

The first FE initializes root only when it creates a database. Every new FE Pod still needs the class while configured. Changing the mounted password or restarting Pods does not rotate an existing database password.

When upgrading an existing cluster, omit the field to keep the current Pod template and avoid a CSI dependency. Adding, changing or removing the class reference changes the FE Pod template and can trigger a rolling restart.

**Configure management credentials separately.** The `passwordHash` file is for initialization only. Management via `spec.authSecret` or `spec.authSecretProviderClass` requires the plaintext login password. If using a dedicated account, ensure it already exists with `NODE_PRIV`. This option does not provision that account.

### Set the hash in fe.conf

Doris supports configuring the root user's password in encrypted form in fe.conf. To configure the root user's password during the first deployment of Doris, follow these steps so that Doris Operator can automatically manage the cluster nodes:  
**1. Generate the Root Encrypted Password**  
Doris supports [setting the root user's password in the fe.conf](https://doris.apache.org/zh-CN/docs/admin-manual/config/fe-config?_highlight=initial_#initial_root_password) in encrypted form. The password encryption is implemented using two-stage SHA-1 encryption. The code implementation is as follows:  
Java code for two-stage SHA-1 hashing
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
Golang Code for Two-Stage SHA-1 Encryption:  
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
Configure the encrypted password into fe.conf according to the requirements of the configuration file format. Then, distribute the configuration file to the k8s cluster in the form of a configmap according to the introduction in [the Cluster Parameter Configuration Section](https://doris.apache.org/zh-CN/docs/install/cluster-deployment/k8s-deploy/install-config-cluster#%E9%9B%86%E7%BE%A4%E5%8F%82%E6%95%B0%E9%85%8D%E7%BD%AE).  
**2. Configure the DorisCluster Resource**  
After setting the root initialization password in the configuration file, the root password will take effect immediately after the first Doris FE node starts. When other nodes join the cluster, Doris Operator needs to operate using the root username + password. It is necessary to specify the username + password in the deployed DorisCluster resource so that Doris Operator can automatically manage the cluster nodes.  
- Using Environment Variables  
    Configure the username root and password into the ".spec.adminUser.name" and ".spec.adminUser.password" fields in the DorisCluster resource. Doris Operator will automatically convert the following configuration into environment variables for the container to use. The auxiliary services inside the container will use the username and password configured by the environment variables to add themselves to the specified cluster. The configuration format is as follows:  
    ```yaml
    spec:
      adminUser:
        name: root
        password: ${password}
    ```
    Here, ${password} is the unencrypted password of root.  
- Using Secret:  
    Doris Operator provides the use of [Basic authentication Secret](https://kubernetes.io/docs/concepts/configuration/secret/#basic-authentication-secret) to specify the username and password of the management node. After the DorisCluster resource is configured to use the required Secret, Doris Operator will automatically mount the Secret to the specified location of the container in the form of a file. The auxiliary services of the container will parse the username and password from the file to automatically add themselves to the specified cluster. The stringData of basic-authentication-secret only contains two fields: username and password. The process of using Secret to configure the management username and password is as follows:  
    a. Configure the Required Secret  
    Configure the required Basic authentication Secret according to the following format:  
    ```yaml
    stringData:
      username: root
      password: ${password}
    ```
    Here, ${password} is the unencrypted password set for root.
b. Configure the DorisCluster Resource to be Deployed  
    Configure the DorisCluster to specify the required Secret in the following format:  
    ```yaml
    spec:
      authSecret: ${secretName}
    ```
    Here, ${secretName} is the name of the Secret containing the root username and password.  
## Automatically Creating Non-Root Management Users and Passwords during Deployment (Recommended)
During the first deployment, do not set the initialization password of root. Instead, set the non-root user and login password through the environment variable or using Secret. The auxiliary services of the Doris container will automatically create the configured user in the database, set the password, and grant the Node_priv permission. Doris Operator will manage the cluster nodes using the automatically created username and password.  
- Using Environment Variables:  
    Configure the DorisCluster resource to be deployed according to the following format:
    ```yaml
    spec:
      adminUser:
        name: ${DB_ADMIN_USER}
        password: ${DB_ADMIN_PASSWD}
    ```
    Here, ${DB_ADMIN_USER} is the newly created username, and ${DB_ADMIN_PASSWD} is the password set for the newly created username.  
- Using Secret:  
a. Configure the Required Secret  
    Configure the required Basic authentication Secret according to the following format:  
    ```yaml
    stringData:
      username: ${DB_ADMIN_USER}
      password: ${DB_ADMIN_PASSWD}
    ```
    Here, ${DB_ADMIN_USER} is the newly created username, and ${DB_ADMIN_PASSWD} is the password set for the newly created username.  
    Deploy the updated Secret to the k8s cluster by running `kubectl -n ${namespace} apply -f ${secretFileName}.yaml`. Here, ${namespace} is the namespace where the DorisCluster resource needs to be deployed, and ${secretFileName} is the file name of the Secret to be deployed.  
b. Configure the DorisCluster Resource Requiring Secret    
    Update the DorisCluster resource according to the following format:  
    ```yaml
    spec:
      authSecret: ${secretName}
    ```
    Here, ${secretName} is the name of the deployed Basic authentication Secret.  

:::tip Tip  
After deployment, please set the root password. Doris Operator will switch to using the automatically newly created username and password to manage the nodes. Please avoid deleting the automatically created user.  
:::
## Setting the Root User Password after Cluster Deployment
After the Doris cluster is deployed and the root user's password is set, it is necessary to configure a user with [Node_priv](https://doris.apache.org/zh-CN/docs/admin-manual/auth/authentication-and-authorization/#%E6%9D%83%E9%99%90%E7%B1%BB%E5%9E%8B) permission into the DorisCluster resource so that Doris Operator can automatically manage the cluster nodes. It is not recommended to use root as this username. Please refer to [the User Creation and Permission Assignment Section](https://doris.apache.org/zh-CN/docs/sql-manual/sql-statements/Account-Management-Statements/CREATE-USER) to create a new user and grant Node_priv permission. After creating the user, specify the new management user and password through the environment variable or Secret method, and configure the corresponding DorisCluster resource.  
**1. Create a User with Node_priv Permission**  
After connecting to the database using the MySQL protocol, use the following command to create a simple user with only Node_priv permission and set the password.  
```shell
CREATE USER '${DB_ADMIN_USER}' IDENTIFIED BY '${DB_ADMIN_PASSWD}';
```
Here, ${DB_ADMIN_USER} is the username you hope to create, and ${DB_ADMIN_PASSWD} is the password you hope to set for the newly created user.  
**2. Grant Node_priv Permission to the Newly Created User**  
After connecting to the database using the MySQL protocol, use the following command to grant Node_priv permission to the newly created user.  
```shell
GRANT NODE_PRIV ON *.*.* TO ${DB_ADMIN_USER};
```
Here, ${DB_ADMIN_USER} is the newly created username.  
For detailed usage of creating users, setting passwords, and granting permissions, please refer to the official document [CREATE-USER](https://doris.apache.org/zh-CN/docs/sql-manual/sql-statements/Account-Management-Statements/CREATE-USER/) section.  
**3. Configure DorisCluster**  
- Using Environment Variables  
    Configure the newly created username and password into the ".spec.adminUser.name" and ".spec.adminUser.password" fields in the DorisCluster resource. Doris Operator will automatically convert the following configuration into environment variables. The auxiliary services inside the container will use the username and password configured by the environment variables to add themselves to the specified cluster. The configuration format is as follows:  
    ```yaml
    spec:
      adminUser:
        name: ${DB_ADMIN_USER}
        password: ${DB_ADMIN_PASSWD}
    ```
    Here, ${DB_ADMIN_USER} is the newly created username, and ${DB_ADIC_PASSWD} is the password set for the newly created user.  
- Using Secret  
    a. Configure the Required Secret  
    Configure the required Basic authentication Secret according to the following format:  
    ```yaml
    stringData:
      username: ${DB_ADMIN_USER}
      password: ${DB_ADMIN_PASSWD}
    ```
    Here, ${DB_ADMIN_USER} is the newly created username, and ${DB_ADMIN_PASSWD} is the password set for the newly created username.  
    Deploy the configured Secret to the k8s cluster by running kubectl -n ${namespace} apply -f ${secretFileName}.yaml. Here, ${namespace} is the namespace where the DorisCluster resource needs to be deployed, and ${secretFileName} is the file name of the Secret to be deployed.  
b. Update the DorisCluster Resource Requiring Secret  
    Update the DorisCluster resource according to the following format:  
    ```yaml
    spec:
      authSecret: ${secretName}
    ```
    Here, ${secretName} is the name of the deployed Basic authentication Secret.  

:::tip Tip  
After setting the root password and configuring the new username and password for managing nodes after deployment, the existing services will be restarted once in a rolling manner.  
:::
