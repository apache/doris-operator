# Management accounts and initial passwords

**Management credentials tell the Operator and nodes how to log in to an FE.**
The Operator does not issue SQL to create users, grant privileges or change
passwords. Check which initialization options your Doris image supports.

| Scenario | What to do |
| --- | --- |
| New database | Set a nonempty initial root password and supply the matching root login. |
| Dedicated management account | Create and grant the account in Doris, then verify the login before switching. |
| Existing database or upgrade | Supply a working login. Updating a Secret or recreating a Pod does not rotate a stored password. |

Some older image entrypoints try to create a non-root account and grant
`NODE_PRIV` using a remote passwordless root login. This depends on the image
and database authentication policy. New databases with [secure initialization](https://github.com/apache/doris/pull/70495)
restrict empty-password root to local setup by default. Keep that restriction
in place.

Choose one management source for a cluster. Use Secrets Store CSI, a Kubernetes Secret (`spec.authSecret`) or the deprecated `spec.adminUser` fields. Root initialization is a separate choice.

For `spec.authSecret`, include the password key. A missing username selects root for management SQL. In an older mixed configuration, a node can still use USER from adminUser or envVars when the Secret lacks username. **Before upgrading or removing overrides**, put the intended username and password in the Secret, verify the account against the running FE and confirm a node can join. Only then remove duplicate sources. Changing a reference does not change the database password.

**Elasticity requires additional privileges.** For CN or compute group autoscaling, the Operator runs `ADMIN SHOW FRONTEND CONFIG` to read FE settings before taking over a pool. This requires `ADMIN_PRIV` in addition to `NODE_PRIV`, or the pool enters `Blocked`. See [elasticity](elasticity.md).

Check events for ManagementCredentialConflict and ManagementSecretUnavailable. A successful resource reconciliation does not verify the login. The Operator reads the Secret again before management SQL. FE login rejection (MySQL 1045) can block a rollout with ManagementLoginFailed. Fix the credentials before continuing.

## Management credentials with Secrets Store CSI

Use this option for a `DorisCluster` or `DorisDisaggregatedCluster` when both the nodes and the Operator need to log in without syncing credentials to a Kubernetes Secret. Upgrade the CRDs and Operator first. Install the [Secrets Store CSI Driver](https://secrets-store-csi-driver.sigs.k8s.io/getting-started/usage) and your provider.

### Prepare the account and files

Use an existing account with `NODE_PRIV` or root. Verify the account in Doris before configuring CSI. Follow the steps below to create a dedicated management account.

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

For explicit initialization, choose one of the two sources below. Only
`DorisCluster` supports `spec.feSpec.initialRootPasswordSecretProviderClass`.
Supply matching login credentials for node registration and Operator SQL.

**Check the FE image version.** Kubernetes entrypoints that include
[Doris #72147](https://github.com/apache/doris/pull/72147) can initialize root
from a nonempty root login password when FE-0 has no local metadata, finds
no existing cluster and has no explicit `initial_root_password`. An explicit
initial password takes precedence. A non-root login never initializes root.
Upgrading the Operator alone does not change the image entrypoint.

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

Only the `prepare-initial-root-password` init container mounts the CSI volume, read-only. It uses the FE image, validates both files and leaves only the two-stage SHA-1 hash in a memory-backed volume. At each start, the FE container adds this hash to a private copy of `fe.conf`, after heap and runtime configuration preparation. The Operator does not read the mounted credentials or create a Secret from them. Keep `secretObjects` unset on the class if you do not want CSI Secret sync.

Use the standard FE paths and an image with Bash and standard Unix utilities. Only the `password` option requires OpenSSL. Direct configuration mounts under the FE home and external `custom_config_dir` paths are unsupported. Do not set `initial_root_password` in `fe.conf` or `fe_custom.conf`. A conflict, a failed mount or invalid input blocks startup. Check the DorisCluster conditions, Pod events, and the logs of the init container and the `fe` container. After a correction of `fe.conf`, FE starts by itself.

The first FE initializes root only when it creates a database. Every new FE Pod still needs the class while configured. Changing the mounted password or restarting Pods does not rotate an existing database password.

When upgrading an existing cluster, omit the field to keep the current Pod template and avoid a CSI dependency. Adding, changing or removing the class reference changes the FE Pod template and can trigger a rolling restart.

**Configure management credentials separately.** The `passwordHash` file is for initialization only. Management via `spec.authSecret` or `spec.authSecretProviderClass` requires the plaintext login password. If using a dedicated account, ensure it already exists with `NODE_PRIV`. This option does not provision that account.

### Set the hash in fe.conf

For `initial_root_password`, use the two-stage SHA-1 hash in MySQL native password format. The sample input below is for illustration only. Never put real passwords in source code.

Java code for two-stage SHA-1 hashing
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
Go example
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
Put the result into the `fe.conf` of the new cluster. Your file replaces the one of the
image, so it also needs `enable_fqdn_mode = true`. The Operator rejects a new cluster
without it. This example has the hash of `123456`:

```shell
cat > fe.conf <<'EOF'
enable_fqdn_mode = true
initial_root_password = *6BB4837EB74329105EE4568DDA7DC67ED2CA2AD9
EOF
kubectl -n <namespace> create configmap fe-configmap --from-file=fe.conf
```

Reference the ConfigMap in the cluster resource, and supply the matching login as the
[next section](#supply-the-first-login) shows. For a `DorisCluster`:

```yaml
spec:
  authSecret: doris-root-login
  feSpec:
    limits:
      memory: 8Gi
    configMapInfo:
      configMapName: fe-configmap
      resolveKey: fe.conf
```

For a `DorisDisaggregatedCluster`:

```yaml
spec:
  authSecret: doris-root-login
  feSpec:
    limits:
      memory: 8Gi
    configMaps:
    - name: fe-configmap
      mountPath: /etc/doris
```

**Keep the memory limit.** With it, the Operator adds the
[Java options](fe_heap.md) that your `fe.conf` leaves out. Without it, FE stops with
`JAVA_OPTS_FOR_JDK_17 is not set in fe.conf`. Copy this option from the `fe.conf` of the
image in that case.

The setting works only while the first FE creates the database. It does not change the
password of an existing cluster. Protect access to the ConfigMap because the hash is
sensitive. Nodes and the Operator need the original password that matches the hash.

### Supply the first login

Confirm that your node images support reading `/etc/basic_auth`.
Create a `kubernetes.io/basic-auth` Secret named `doris-root-login` in the
cluster namespace. Set `username` to `root` and `password` to the matching
initial password. Reference the Secret in the cluster resource.

```yaml
spec:
  authSecret: doris-root-login
```

For the `doris` Helm chart, use `dorisCluster.authSecretName` in values.
For CSI, bind both mounts as described above. Verify the FE accepts the
login and the expected nodes appear in `SHOW FRONTENDS;` and `SHOW BACKENDS;`.

**Set a password for `admin` too.** Doris creates this account with all permissions and
without a password, also when you give `root` an initial password. Anyone who can reach the
FE can use it.

```sql
SET PASSWORD FOR 'admin' = PASSWORD('<generated-password>');
```

## Switch to a dedicated management account

1. Connect to the FE with permission to create users and grant privileges.
   Check that the name is unused. Replace the placeholder with a separately
   generated password. Use a protected SQL client, keep the password out of
   history and restrict the login source as appropriate for your deployment.

   ```sql
   CREATE USER 'node_manager' IDENTIFIED BY '<generated-password>';
   GRANT NODE_PRIV ON *.*.* TO 'node_manager';
   ```

2. Open a separate connection using the new account from the network paths
   used by the nodes and Operator. Verify the grants and membership. Check for
   `ADMIN_PRIV` as well if you use elasticity. Stop before switching if the
   identity, privileges or membership do not match your expectations.

   ```sql
   SHOW GRANTS;
   SHOW FRONTENDS;
   SHOW BACKENDS;
   ```

3. Create a new basic-auth Secret named `doris-node-login` with `username`
   set to `node_manager` and the matching `password`. Change only the
   management login reference. Leave any separate root initialization
   settings in place. For CSI, update both the node and Operator credentials.

   ```yaml
   spec:
     authSecret: doris-node-login
   ```

4. Changing the reference can roll Pods. Verify registration of new nodes
   and successful Operator SQL before retiring the previous management
   credentials. If you see `ManagementLoginFailed` or MySQL 1045, restore
   the last verified reference and check the username, password and grants.
   Keep credentials still mounted by initializers or other components.

5. **Set passwords for `root` and `admin`** if they have none. Doris creates both accounts
   without a password, unless the cluster started with an initial root password. That one
   does not apply to `admin`.

   Before you change the password of the previous login, make sure that every FE, BE, CN and
   Broker Pod mounts the new Secret. A Pod with the previous login does not become ready
   again after a restart.

   ```shell
   kubectl -n <namespace> get pods -o custom-columns='NAME:.metadata.name,SECRETS:.spec.volumes[*].secret.secretName'
   ```

   ```sql
   SET PASSWORD FOR 'root' = PASSWORD('<generated-password>');
   SET PASSWORD FOR 'admin' = PASSWORD('<generated-password>');
   ```

See [CREATE USER](https://doris.apache.org/docs/dev/sql-manual/sql-statements/account-management/CREATE-USER/)
and [GRANT](https://doris.apache.org/docs/dev/sql-manual/sql-statements/account-management/GRANT-TO/).
