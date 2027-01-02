# Persistent Volume and ConfigMap

Doris-Operator supports mounting PV (Persistent Volume) on pods of various Doris components.

PV is generally created by the kubernetes system administrator. Doris-Operator does not use PV directly when deploying Doris services. Instead, it declares a set of resources through PVC to apply for PV from the kubernetes cluster.
When a PVC is created, Kubernetes will attempt to bind it to an available PV that meets the requirements.
StorageClass shields administrators from the process of manually creating PVs. When there are no ready-made PVs that meet PVC requirements, PVs can be dynamically allocated based on StorageClass.
PV provides a variety of storage types, mainly divided into two categories: network storage and local storage. Based on their respective principles and implementations, the two provide users with different performance and usage experiences. Users can choose according to their own containerized service types and their own needs.

By default, the Operator uses `emptyDir` for metadata, data files and logs when no PVC is configured. These files survive a container restart but are lost when Kubernetes removes the Pod.

We recommend a PVC for the FE metadata in test and production environments alike. The metadata holds all databases, tables and users. Configure it before you create the cluster, because Kubernetes cannot add a volume to the Pods of an existing cluster. In a `DorisDisaggregatedCluster`, the Operator [does not replace FEs without one](upgrade_order.md#fes-without-a-persistent-volume).

Recommended node directory type for persistent storage:
* FE: doris-meta, log
* BE: storage, log
* CN: storage, log
* BROKER: log

Doris-Operator outputs logs to the console and the specified directory at the same time. If the user's Kubernetes system has complete log collection capabilities, log information at the Doris INFO level (default) can be collected through console output.
However, it is still recommended to configure PVC to persist log files, because in addition to INFO level logs, there are also logs such as fe.out, be.out, audit.log and garbage collection logs, which facilitates quick problem location and audit log backtracking.

ConfigMap is a resource object used to store configuration files in Kubernetes. It allows dynamically mounting configuration files and decouples configuration files from applications, making configuration management more flexible and maintainable.
Like PVCs, ConfigMap can be referenced by Pods in order to use configuration data in the application.


## Keep shared files separate from Doris data

Use `spec.sharedPersistentVolumeClaims` for an existing filesystem PVC with
shared files such as JDBC drivers. Keep FE metadata and BE data on separate
per-replica volumes. An empty `supportComponents` list selects every component.

```yaml
spec:
  sharedPersistentVolumeClaims:
    - persistentVolumeClaimName: catalog
      mountPath: /drivers
      supportComponents: [fe, be]
```

Give the claim a unique volume name and a directory outside data, configuration,
secrets, Kerberos and other component mounts. Read-only mounts can hide files
too. Both a parent and a child of a protected directory conflict. For example,
`/data` and `/data/jars` overlap, while `/data` and `/data2` can coexist.
FE uses the single `meta_dir` directory. BE uses the full path before the comma
in each `storage_root_path` entry, including dots in `/data.v1/store` and
`/data.SSD,100`. A medium suffix remains part of the directory name.

### Upgrading or correcting an existing cluster

Inspect the `Reconciled` condition, the affected StatefulSet's volume mounts
and claim templates, and the actual Pod PVCs before changing storage.

```sh
kubectl get doriscluster warehouse -o jsonpath='{.status.conditions[?(@.type=="Reconciled")]}'
kubectl get sts warehouse-be -o yaml
kubectl get pod warehouse-be-0 -o yaml
kubectl get pvc
```

| Reason | Action |
|---|---|
| WaitSharedPVC | Create the external claim in the cluster namespace. An existing Pending filesystem claim can proceed with WaitForFirstConsumer. |
| InvalidConfiguration | Make the correction that the message names. Of a shared PVC and a component volume at the same directory, only one can stay. The volumes of the StatefulSet decide which one, because Kubernetes cannot add or remove them. In other cases, restore the last working configuration and move the shared files to a dedicated directory. A shared mount alone cannot prove a conflict existed before the edit. Use a separate Filesystem PVC for shared files. If the message names a setting of a configuration file, correct [that line](#lines-that-the-operator-cannot-read). If it names the settings of a volume, see [below](#volumes-that-differ-from-the-cluster-resource). |
| SharedStorageMigrationRequired | The old workload already contains overlapping mounts. Verify which files each replica actually uses and back up the data before moving shared files. |
| StorageMigrationRequired | An older Operator truncated a dotted path. Verify the old directory and claim before migrating or explicitly retaining its mountPath. If the message names a configuration file, the [volumes followed another configuration file](#volumes-that-followed-another-configuration-file). |

The Operator holds an unsafe component without replacing its StatefulSet or
creating, resizing or deleting its claims. If a shared PVC conflicts with a directory
or volume of one component, the Operator changes no component at all. The others would
restart with a path that you still have to correct. `SharedStorageMigrationRequired`
holds only the component that it names. Submit a corrected spec and configuration
to resume. If data may already be shared, verify replica health and restore or
rebuild one replica at a time before changing its mount. Never delete the old
claim to clear a condition. Operators cannot detect filesystem symlinks or two
different PVCs backed by the same external directory.

Nested external mounts outside protected paths and existing non-RWX claims
remain warning cases. Move nested mounts to sibling directories and verify the
storage driver's multi-node access before scaling. A ReadWriteOnce claim can
still be mounted by several Pods on the same node.

For FE and BE with shared mounts, the Operator publishes the core ConfigMap
mounted at `/etc/doris` to a cluster-owned `doris-storage-config-*` copy per
mount layout. The copy includes the other files in that ConfigMap. Edit the
original. Rejected edits stay out of the copy even when a Pod is replaced.
Valid edits refresh the copy without changing the restart policy. Old copies
remain available to earlier revisions until the cluster is deleted.

An unchanged legacy template, including a replica-only edit, keeps its direct
reference until a planned template update. Kubernetes can still project in-place
edits of that original ConfigMap. Use a separate immutable ConfigMap per version
and restore unsafe edits immediately on these workloads.

### Volumes that followed another configuration file

A volume without a `mountPath` is mounted at the data directory from `fe.conf` or
`be.conf`. Release 26.0.1 and earlier can choose a directory that Doris does not
use:

- They read this file from the first ConfigMap in the list that has it, even if
  Doris reads [another one](#several-copies-of-a-configuration-file).
- If they [cannot read a line](#lines-that-the-operator-cannot-read) of the file,
  they use the default directory, even if the file names another one. This also
  affects `meta_dir` of the FE in a DorisDisaggregatedCluster.

Doris then keeps its data inside the containers while the volumes stay empty, and
every replaced Pod loses its data. If the image does not have the directory from
the file, Doris does not start at all. The official images only have the default
directories.

The Operator does not update such a component. It reports
`StorageMigrationRequired` with the ConfigMaps and the directories. The other
components continue. [Preflight](../non-root-k8s-preflight.md#existing-clusters)
shows the same message before you upgrade the Operator, and you can follow the same
steps with the earlier release.

Move the data first. The correction replaces the Pods, and a restarted container
loses its data too. Do not remove an unreadable line before that: the earlier
release would move the volumes at once.

In this example, BE keeps its data in the default directory, and the volumes are
mounted at `/data/be`. After an unreadable line, it is the other way round: copy
from the directory in the configuration file to the default directory.

1. Back up important tables and stop the writes.
2. Find the data. Compare both directories in a Pod:

   ```shell
   kubectl -n <namespace> exec <cluster>-be-0 -c be -- \
     du -sh /opt/apache-doris/be/storage /data/be
   ```

   If the data is on the volume, do not copy anything:

   - Several copies of the file: this image reads another file than the official
     images. Name the directory of that file in the environment variable
     `CONFIGMAP_MOUNT_PATH` in `envVars`, or remove the other copies from
     `configMapInfo`. The volumes stay where they are, and you can skip the other
     steps.
   - An unreadable line: it was added to a working cluster, and the earlier release
     moved the volumes at that moment. Go on with step 5. Anything that Doris has
     written into the containers since then is lost.

   If Doris has never started because the directory is missing, there is no data to
   move. Go on with step 5.
3. Stop Doris from moving tablets. Otherwise, a BE that restarts hands its tablets
   to another BE, which loses them if its data is already copied:

   ```sql
   ADMIN SET ALL FRONTENDS CONFIG ("disable_tablet_scheduler" = "true");
   ```

   FE forgets this setting when it restarts. If the volumes of FE are wrong too,
   finish the next two steps for BE and CN before you start them for FE.
4. Copy the data to the volume, one Pod after the other. BE pauses meanwhile. A
   very long pause fails the liveness probe, which restarts the container:

   ```shell
   kubectl -n <namespace> exec <cluster>-be-0 -c be -- bash -c '
     pid=$(cat /opt/apache-doris/be/bin/be.pid)
     kill -STOP $pid
     cp -a /opt/apache-doris/be/storage/. /data/be/ && echo copied
     kill -CONT $pid'
   ```

   If there is much data, run `cp -a` without the pause first, and then the whole
   command with `cp -au`. The pause then only copies what has changed.

   For CN, use the Pods and the container `cn`. For FE, use the container `fe`, the
   file `/opt/apache-doris/fe/bin/fe.pid` and the directory `meta_dir`, which is
   `/opt/apache-doris/fe/doris-meta` by default.
5. Right after the copies, change the cluster as the last sentences of the message
   say:

   - Several copies of the file: remove the ConfigMap that Doris does not read from
     `configMapInfo` of this component. If the message asks for it, also list the
     volumes in `persistentVolumes` with their current names and the right
     `mountPath`, because the names cannot change.
   - An unreadable line: set the `mountPath` of the volume to the data directory.

   The Operator then mounts the volumes at the data directories and replaces each
   Pod once. Wait until all Pods are ready again.

   The volume of an FE in a DorisDisaggregatedCluster stays at the default
   directory. Set `meta_dir` to this directory instead, or remove it from
   `fe.conf`. Then delete the FE Pods one after the other, and wait until each is
   ready again.
6. Set `disable_tablet_scheduler` to `false`, check the tables and start the writes
   again.

### Volumes that differ from the cluster resource

The settings of existing claims, such as the storage class and the access modes,
cannot change. Kubernetes also cannot add, rename or remove volumes of a
StatefulSet. The volumes in the cluster resource therefore have to describe the
claims as they are:

- If you replaced or enlarged all claims of a volume yourself, write their settings
  and size in the cluster resource. The StatefulSet still has the settings from the
  day when it was created, and the Operator accepts this difference. New members get
  claims with the settings and the size from the cluster resource.
- If the cluster resource has other settings than the claims and the StatefulSet,
  the Operator does not update this component. The other components continue.

In the second case, `Reconciled` reports `InvalidConfiguration` and names the
settings to restore:

```text
the cluster spec does not match the existing claims of StatefulSet warehouse-be:
volume data has storage class "disk-old" instead of "disk-new". Kubernetes cannot
change these settings. Restore them in the cluster spec
```

Set the storage class to `disk-old` again, and the Operator continues. Do not delete
claims to use new settings, because they have the data. To move the data to another
storage class, create a cluster or a compute group with it.
[Preflight](../non-root-k8s-preflight.md#existing-clusters) shows the same message
before you upgrade the Operator. You can also compare the settings yourself:

```shell
kubectl -n <namespace> get statefulset <cluster>-be -o yaml
kubectl -n <namespace> get pvc -o custom-columns='NAME:.metadata.name,STATUS:.status.phase,CLASS:.spec.storageClassName,MODES:.spec.accessModes,SIZE:.spec.resources.requests.storage'
```

If the claims of one volume have different storage classes, restore the one that the
message names. The Operator can then add members and change images, but it cannot
enlarge the claims with another storage class.

#### Claims that never got storage

If the storage class was wrong when the component was created, for example because of
a typing error, its claims stay `Pending` and its Pods do not start. Correct the
cluster resource first. Then delete the StatefulSet and those claims, and the
Operator creates them again:

```shell
kubectl -n <namespace> delete statefulset <cluster>-be
kubectl -n <namespace> delete pvc <pending claim> <pending claim>
```

Never delete a claim that is `Bound` for this. If a Pod still waits for a deleted
claim afterwards, delete the Pod as well.

## StorageClass

Doris-Operator provides Kubernetes default `StorageClass` mode to support FE and BE data storage, where the storage path (mountPath) uses the default configuration in the image.
If users need to specify the StorageClass themselves, they need to modify `persistentVolumeClaimSpec.storageClassName` in `spec.feSpec.persistentVolumes`, as shown below:
```yaml
apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata:
  labels:
    app.kubernetes.io/name: doriscluster
  name: doriscluster-sample-storageclass1
spec:
  feSpec:
    replicas: 3
    image: apache/doris:fe-4.1.6
    limits:
      cpu: 8
      memory: 16Gi
    requests:
      cpu: 8
      memory: 16Gi
    persistentVolumes:
    - mountPath: /opt/apache-doris/fe/doris-meta
      name: storage0
      annotations:
        "csi.storage.k8s.io/node-publish-secret-name": "fe-data"
        "csi.storage.k8s.io/node-publish-secret-namesspace": "doris"
      persistentVolumeClaimSpec:
        # when use specific storageclass, the storageClassName should reConfig, example as annotation.
        storageClassName: ${your_storageclass}
        accessModes:
        - ReadWriteOnce
        resources:
          # notice: if the storage size less 5G, fe will not start normal.
          requests:
            storage: 100Gi
    - mountPath: /opt/apache-doris/fe/log
      name: storage1
      annotations:
        "csi.storage.k8s.io/node-publish-secret-name": "fe-data"
        "csi.storage.k8s.io/node-publish-secret-namesspace": "doris"
      persistentVolumeClaimSpec:
        # when use specific storageclass, the storageClassName should reConfig, example as annotation.
        storageClassName: ${your_storageclass}
        accessModes:
        - ReadWriteOnce
        resources:
          requests:
            storage: 100Gi
  beSpec:
    replicas: 3
    image: apache/doris:be-4.1.6
    limits:
      cpu: 8
      memory: 16Gi
    requests:
      cpu: 8
      memory: 16Gi
    persistentVolumes:
    - mountPath: /opt/apache-doris/be/storage
      name: storage2
      annotations:
        "csi.storage.k8s.io/node-publish-secret-name": "be-data"
        "csi.storage.k8s.io/node-publish-secret-namesspace": "doris"
      persistentVolumeClaimSpec:
        # when use specific storageclass, the storageClassName should reConfig, example as annotation.
        storageClassName: ${your_storageclass}
        accessModes:
        - ReadWriteOnce
        resources:
          requests:
            storage: 100Gi
    - mountPath: /opt/apache-doris/be/log
      name: storage3
      annotations:
        "csi.storage.k8s.io/node-publish-secret-name": "be-data"
        "csi.storage.k8s.io/node-publish-secret-namesspace": "doris"
      persistentVolumeClaimSpec:
        # when use specific storageclass, the storageClassName should reConfig, example as annotation.
        storageClassName: ${your_storageclass}
        accessModes:
        - ReadWriteOnce
        resources:
          requests:
            storage: 100Gi
```

## Customized ConfigMap

### Several copies of a configuration file

`configMapInfo.configMaps` can mount several ConfigMaps in different directories.
Keep `fe.conf`, `be.conf` or `apache_hdfs_broker.conf` in only one of them. If
more ConfigMaps of a component have this file, the Operator takes the ports and
data directories from the one that Doris reads:

1. The ConfigMap on the `conf` directory of the component, such as
   `/opt/apache-doris/be/conf`.
2. The ConfigMap at `/etc/doris`, which is the default `mountPath`. The environment
   variable `CONFIGMAP_MOUNT_PATH` in `envVars` can name another directory instead.
3. The first ConfigMap in the list that has the file. The official images do not
   read it. This is for images with another startup script.

If no ConfigMap has this file, for example because you only mount `hdfs-site.xml`,
the Operator uses the default ports and directories.

Release 26.0.1 and earlier always used the first ConfigMap in the list. After an
upgrade, the Operator corrects the ports of the Services and Pods, which replaces
each Pod once. If the data directories differ, the
[volumes followed another configuration file](#volumes-that-followed-another-configuration-file).

### Lines that the Operator cannot read

The Operator reads the ports and directories of Doris from `fe.conf`, `be.conf`,
`apache_hdfs_broker.conf` and `doris_cloud.conf`. Some lines need attention:

| Line | What the Operator does |
|---|---|
| Refers to itself, such as `LD_LIBRARY_PATH=${LD_LIBRARY_PATH}:/opt/lib` | Reads it like a shell. `${LD_LIBRARY_PATH}` is the value from an earlier line, or empty. |
| Is broken: `${` without `}`, settings that refer to each other in a circle, a wrong `\uXXXX`, or no name before `=` | Leaves out this setting only and names it in the Warning event `ConfigSettingsSkipped`. |
| Is broken or refers to itself, and sets a port, a directory or another setting that the Operator needs | Does not update the components that depend on it. `Reconciled` is `False` with the reason `InvalidConfiguration` and names the setting. The Pods keep running. |

The messages do not contain values. While a setting is left out, a change of the
file does not [restart the Pods](runtime_config_persistence.md#roll-out-changes-to-startup-configuration),
because new Pods may not start with it. The correction does.

Release 26.0.1 and earlier left out the whole file because of such a line, and
used the default ports and directories. After an upgrade, the Operator reads the
other lines and corrects this:

- If the file changes ports or the path of `krb5.conf`, it corrects the Services and
  Pods, which replaces each Pod once. If only `arrow_flight_sql_port` is missing, it
  adds this port to the Services. The Pods work without the declaration and get it
  with their next change.
- If the file changes the file cache directory of a compute node, it moves the volume
  there, which also replaces each Pod once. The cache starts empty.
- If the file names another data directory, the
  [volumes followed another configuration file](#volumes-that-followed-another-configuration-file).
  Remove the line only after you have moved the data.
- The names of the volumes in a DorisDisaggregatedCluster can depend on the
  directories, and Kubernetes cannot change them. Such volumes stay at the default
  directories. The Warning event `VolumesNotMoved` tells if the file cache is not on
  them. To use them, set `file_cache_path` to one of their directories.

### Example

Doris uses `ConfigMap` in Kubernetes to decouple configuration files and services. Before deploying `doriscluster`, you need to deploy the `ConfigMap` you want to use under the same `namespace` in advance. The following example shows that FE uses `ConfigMap` named fe-configmap and BE uses `ConfigMap` named be-configmap. Cluster related yaml:

ConfigMap sample for FE
```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: fe-configmap
  labels:
    app.kubernetes.io/component: fe
data:
  fe.conf: |
    CUR_DATE=`date +%Y%m%d-%H%M%S`

    # the output dir of stderr and stdout
    LOG_DIR = ${DORIS_HOME}/log

    # Doris 2.1 images have jdk 8, which uses this JAVA_OPTS
    JAVA_OPTS="-Dfile.encoding=UTF-8 -Djavax.security.auth.useSubjectCredsOnly=false -Xss4m -Xmx8192m -XX:+UnlockExperimentalVMOptions -XX:+UseG1GC -XX:MaxGCPauseMillis=200 -XX:+PrintGCDateStamps -XX:+PrintGCDetails -Xloggc:$LOG_DIR/fe.gc.log.$CUR_DATE -Dlog4j2.formatMsgNoLookups=true"

    # For jdk 17, this JAVA_OPTS will be used as default JVM options
    JAVA_OPTS_FOR_JDK_17="-Dfile.encoding=UTF-8 -Djavax.security.auth.useSubjectCredsOnly=false -Xmx8192m -Xms8192m -XX:+HeapDumpOnOutOfMemoryError -XX:HeapDumpPath=$LOG_DIR -Xlog:gc*:$LOG_DIR/fe.gc.log.$CUR_DATE:time,uptime:filecount=10,filesize=50M -Darrow.enable_null_check_for_get=false --add-opens=java.base/java.lang=ALL-UNNAMED --add-opens=java.base/java.lang.invoke=ALL-UNNAMED --add-opens=java.base/java.lang.reflect=ALL-UNNAMED --add-opens=java.base/java.io=ALL-UNNAMED --add-opens=java.base/java.net=ALL-UNNAMED --add-opens=java.base/java.nio=org.apache.arrow.memory.core,ALL-UNNAMED --add-opens=java.base/java.util=ALL-UNNAMED --add-opens=java.base/java.util.concurrent=ALL-UNNAMED --add-opens=java.base/java.util.concurrent.atomic=ALL-UNNAMED --add-opens=java.base/sun.nio.ch=ALL-UNNAMED --add-opens=java.base/sun.nio.cs=ALL-UNNAMED --add-opens=java.base/sun.security.action=ALL-UNNAMED --add-opens=java.base/sun.util.calendar=ALL-UNNAMED --add-opens=java.security.jgss/sun.security.krb5=ALL-UNNAMED --add-opens=java.management/sun.management=ALL-UNNAMED --add-opens=java.base/jdk.internal.ref=ALL-UNNAMED --add-opens=java.xml/com.sun.org.apache.xerces.internal.jaxp=ALL-UNNAMED"

    # INFO, WARN, ERROR, FATAL
    sys_log_level = INFO

    # NORMAL, BRIEF, ASYNC
    sys_log_mode = NORMAL

    # Default dirs to put jdbc drivers,default value is ${DORIS_HOME}/jdbc_drivers
    # jdbc_drivers_dir = ${DORIS_HOME}/jdbc_drivers

    http_port = 8030
    rpc_port = 9020
    query_port = 9030
    edit_log_port = 9010
    
    enable_fqdn_mode = true
```

Note that when using FE's ConfigMap, you must add `enable_fqdn_mode = true` to `fe.conf`. For specific reasons, please refer to [document here](https://doris.apache.org/docs/dev/admin-manual/cluster-management/fqdn)

BE's ConfigMap sample
```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: be-configmap
  labels:
    app.kubernetes.io/component: be
data:
  be.conf: |
    CUR_DATE=`date +%Y%m%d-%H%M%S`

    PPROF_TMPDIR="$DORIS_HOME/log/"

    # For jdk 17, this JAVA_OPTS will be used as default JVM options
    JAVA_OPTS_FOR_JDK_17="-Dfile.encoding=UTF-8 -Djol.skipHotspotSAAttach=true -Xmx2048m -DlogPath=$LOG_DIR/jni.log -Xlog:gc*:$LOG_DIR/be.gc.log.$CUR_DATE:time,uptime:filecount=10,filesize=50M -Djavax.security.auth.useSubjectCredsOnly=false -Dsun.security.krb5.debug=true -Dsun.java.command=DorisBE -XX:-CriticalJNINatives -XX:+IgnoreUnrecognizedVMOptions -Darrow.enable_null_check_for_get=false --add-opens=java.base/java.lang=ALL-UNNAMED --add-opens=java.base/java.lang.invoke=ALL-UNNAMED --add-opens=java.base/java.lang.reflect=ALL-UNNAMED --add-opens=java.base/java.io=ALL-UNNAMED --add-opens=java.base/java.net=ALL-UNNAMED --add-opens=java.base/java.nio=org.apache.arrow.memory.core,ALL-UNNAMED --add-opens=java.base/java.util=ALL-UNNAMED --add-opens=java.base/java.util.concurrent=ALL-UNNAMED --add-opens=java.base/java.util.concurrent.atomic=ALL-UNNAMED --add-opens=java.base/sun.nio.ch=ALL-UNNAMED --add-opens=java.base/sun.nio.cs=ALL-UNNAMED --add-opens=java.base/sun.security.action=ALL-UNNAMED --add-opens=java.base/sun.util.calendar=ALL-UNNAMED --add-opens=java.security.jgss/sun.security.krb5=ALL-UNNAMED --add-opens=java.management/sun.management=ALL-UNNAMED --add-opens=java.base/jdk.internal.ref=ALL-UNNAMED --add-opens=java.xml/com.sun.org.apache.xerces.internal.jaxp=ALL-UNNAMED"

    # since 1.2, the JAVA_HOME need to be set to run BE process.
    # JAVA_HOME=/path/to/jdk/

    # https://doris.apache.org/community/developer-guide/debug-tool/#jemalloc-heap-profile
    # https://jemalloc.net/jemalloc.3.html
    JEMALLOC_CONF="percpu_arena:percpu,background_thread:true,metadata_thp:auto,muzzy_decay_ms:15000,dirty_decay_ms:15000,oversize_threshold:0,lg_tcache_max:20,prof:false,lg_prof_interval:32,lg_prof_sample:19,prof_gdump:false,prof_accum:false,prof_leak:false,prof_final:false"
    JEMALLOC_PROF_PRFIX=""

    # INFO, WARNING, ERROR, FATAL
    sys_log_level = INFO

    # ports for admin, web, heartbeat service
    be_port = 9060
    webserver_port = 8040
    heartbeat_service_port = 9050
    brpc_port = 8060
```
`doriscluster` deployment example using the above two `ConfigMap`:
```yaml
apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata:
  labels:
    app.kubernetes.io/name: doriscluster
  name: doriscluster-sample-configmap
spec:
  feSpec:
    replicas: 3
    image: apache/doris:fe-4.1.6
    limits:
      cpu: 8
      memory: 16Gi
    requests:
      cpu: 8
      memory: 16Gi
    configMapInfo:
      # use kubectl create configmap fe-configmap --from-file=fe.conf
      configMapName: fe-configmap
      resolveKey: fe.conf
  beSpec:
    replicas: 3
    image: apache/doris:be-4.1.6
    limits:
      cpu: 8
      memory: 16Gi
    requests:
      cpu: 8
      memory: 16Gi
    configMapInfo:
      # use kubectl create configmap be-configmap --from-file=be.conf
      configMapName: be-configmap
      resolveKey: be.conf
  brokerSpec:
    replicas: 3
    image: apache/doris:broker-4.1.2
    limits:
      cpu: 2
      memory: 4Gi
    requests:
      cpu: 2
      memory: 4Gi
    configMapInfo:
      # use kubectl create configmap broker-configmap --from-file=apache_hdfs_broker.conf
      configMapName: broker-configmap
      resolveKey: apache_hdfs_broker.conf

```
The `resolveKey` here is the name of the incoming configuration file (must be `fe.conf`, `be.conf` or `apache_hdfs_broker.conf`, the cn node is also `be.conf`) used to parse the incoming Doris cluster configuration file, doris-operator will parse the file to guide the customized deployment of doriscluster.

## Add special configuration files to the conf directory

A ConfigMap can supply additional files in a component's `conf` directory.
For example, to configure HDFS access for a [Hive catalog](https://doris.apache.org/docs/4.x/lakehouse/catalogs/hive-catalog/),
add `core-site.xml` to the BE ConfigMap.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: be-configmap
  labels:
    app.kubernetes.io/component: be
data:
  be.conf: |
    be_port = 9060
    webserver_port = 8040
    heartbeat_service_port = 9050
    brpc_port = 8060
  core-site.xml: |
    <?xml version="1.0" encoding="UTF-8"?>
    <?xml-stylesheet type="text/xsl" href="configuration.xsl"?>
    <configuration>
      <property>
      <name>hadoop.security.authentication</name>
        <value>kerberos</value>
      </property>
    </configuration>
    ...
```
Note that the data structure in `data` is as follows: key-value pair mapping:
```yaml
data:
  file_name_1:
    file_content_1
  file_name_2:
    file_content_2
  file_name_3:
    file_content_3
```

## BE multi-disk configuration
Doris' BE service supports multi-disk mounting, which can well solve the problem of mismatch between computing resources and storage resources in the server era. At the same time, using multiple disks can also greatly improve the storage efficiency of doris. On Kubernetes, Doris can also mount multiple disks to maximize storage efficiency. Using multiple disks on Kubernetes requires using configuration files.
In order to achieve decoupling of service and configuration, doris uses `ConfigMap` as the bearer of configuration to dynamically mount configuration files for service use.
The following is the doriscluster configuration in which the BE service uses `ConfigMap` to host the configuration file and mount two disks for BE use:
```yaml
apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata:
  labels:
    app.kubernetes.io/name: doriscluster
  name: doriscluster-sample-storageclass1
spec:
  feSpec:
    replicas: 3
    image: apache/doris:fe-4.1.6
    limits:
      cpu: 8
      memory: 16Gi
    requests:
      cpu: 8
      memory: 16Gi
    persistentVolumes:
    - mountPath: /opt/apache-doris/fe/doris-meta
      name: storage0
      persistentVolumeClaimSpec:
        # when use specific storageclass, the storageClassName should reConfig, example as annotation.
        #storageClassName: openebs-jiva-csi-default
        accessModes:
        - ReadWriteOnce
        resources:
          # notice: if the storage size less 5G, fe will not start normal.
          requests:
            storage: 100Gi
    - mountPath: /opt/apache-doris/fe/log
      name: storage1
      persistentVolumeClaimSpec:
        # when use specific storageclass, the storageClassName should reConfig, example as annotation.
        #storageClassName: openebs-jiva-csi-default
        accessModes:
        - ReadWriteOnce
        resources:
          requests:
            storage: 100Gi
  beSpec:
    replicas: 3
    image: apache/doris:be-4.1.6
    limits:
      cpu: 8
      memory: 16Gi
    requests:
      cpu: 8
      memory: 16Gi
    configMapInfo:
      configMapName: be-configmap
      resolveKey: be.conf
    persistentVolumes:
    - mountPath: /opt/apache-doris/be/storage
      name: storage2
      persistentVolumeClaimSpec:
        # when use specific storageclass, the storageClassName should reConfig, example as annotation.
        #storageClassName: openebs-jiva-csi-default
        accessModes:
        - ReadWriteOnce
        resources:
          requests:
            storage: 100Gi
    - mountPath: /opt/apache-doris/be/storage1
      name: storage3
      persistentVolumeClaimSpec:
        # when use specific storageclass, the storageClassName should reConfig, example as annotation.
        #storageClassName: openebs-jiva-csi-default
        accessModes:
        - ReadWriteOnce
        resources:
          requests:
            storage: 100Gi
    - mountPath: /opt/apache-doris/be/log
      name: storage4
      persistentVolumeClaimSpec:
        # when use specific storageclass, the storageClassName should reConfig, example as annotation.
        #storageClassName: openebs-jiva-csi-default
        accessModes:
        - ReadWriteOnce
        resources:
          requests:
            storage: 100Gi
```
Compared with the default example, the configuration of `configMapInfo` is added, and a configuration of `persistentVolumeClaimSpec` is also added, [`persistentVolumeClaimSpec`](https://kubernetes.io/docs/reference/kubernetes-api/config-and-storage-resources/persistent-volume-claim-v1/#PersistentVolumeClaimSpec) fully follows the definition format of the Kubernetes native resource PVC spec.
In the example, `configMapInfo` identifies which ConfigMap under the same `namespace` and which key corresponding content will be used as the configuration file after BE is deployed, where the key must be be.conf. The following is an example of the above `doriscluster` ConfigMap that needs to be pre-deployed:
```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: be-configmap
  labels:
    app.kubernetes.io/component: be
data:
  be.conf: |
    CUR_DATE=`date +%Y%m%d-%H%M%S`

    PPROF_TMPDIR="$DORIS_HOME/log/"

    # For jdk 17, this JAVA_OPTS will be used as default JVM options
    JAVA_OPTS_FOR_JDK_17="-Dfile.encoding=UTF-8 -Djol.skipHotspotSAAttach=true -Xmx2048m -DlogPath=$LOG_DIR/jni.log -Xlog:gc*:$LOG_DIR/be.gc.log.$CUR_DATE:time,uptime:filecount=10,filesize=50M -Djavax.security.auth.useSubjectCredsOnly=false -Dsun.security.krb5.debug=true -Dsun.java.command=DorisBE -XX:-CriticalJNINatives -XX:+IgnoreUnrecognizedVMOptions -Darrow.enable_null_check_for_get=false --add-opens=java.base/java.lang=ALL-UNNAMED --add-opens=java.base/java.lang.invoke=ALL-UNNAMED --add-opens=java.base/java.lang.reflect=ALL-UNNAMED --add-opens=java.base/java.io=ALL-UNNAMED --add-opens=java.base/java.net=ALL-UNNAMED --add-opens=java.base/java.nio=org.apache.arrow.memory.core,ALL-UNNAMED --add-opens=java.base/java.util=ALL-UNNAMED --add-opens=java.base/java.util.concurrent=ALL-UNNAMED --add-opens=java.base/java.util.concurrent.atomic=ALL-UNNAMED --add-opens=java.base/sun.nio.ch=ALL-UNNAMED --add-opens=java.base/sun.nio.cs=ALL-UNNAMED --add-opens=java.base/sun.security.action=ALL-UNNAMED --add-opens=java.base/sun.util.calendar=ALL-UNNAMED --add-opens=java.security.jgss/sun.security.krb5=ALL-UNNAMED --add-opens=java.management/sun.management=ALL-UNNAMED --add-opens=java.base/jdk.internal.ref=ALL-UNNAMED --add-opens=java.xml/com.sun.org.apache.xerces.internal.jaxp=ALL-UNNAMED"

    # since 1.2, the JAVA_HOME need to be set to run BE process.
    # JAVA_HOME=/path/to/jdk/

    # https://doris.apache.org/community/developer-guide/debug-tool/#jemalloc-heap-profile
    # https://jemalloc.net/jemalloc.3.html
    JEMALLOC_CONF="percpu_arena:percpu,background_thread:true,metadata_thp:auto,muzzy_decay_ms:15000,dirty_decay_ms:15000,oversize_threshold:0,lg_tcache_max:20,prof:false,lg_prof_interval:32,lg_prof_sample:19,prof_gdump:false,prof_accum:false,prof_leak:false,prof_final:false"
    JEMALLOC_PROF_PRFIX=""

    # INFO, WARNING, ERROR, FATAL
    sys_log_level = INFO

    # ports for admin, web, heartbeat service
    be_port = 9060
    webserver_port = 8040
    heartbeat_service_port = 9050
    brpc_port = 8060
    
    storage_root_path = /opt/apache-doris/be/storage,medium:ssd;/opt/apache-doris/be/storage1,medium:ssd
```
When using multiple disks, the path in the corresponding value of `storage_root_path` in `ConfigMap` should correspond to each mounting path of `persistentVolume` in `doriscluster`. [`storage_root_path`](https://doris.apache.org/docs/dev/admin-manual/config/be-config/#storage_root_path) For the corresponding writing rules, please refer to the document in the link.
When using cloud disks, the media is uniformly `SSD`.

## Increase the size of a persistent volume

Increase `persistentVolumeClaimSpec.resources.requests.storage` on the existing volume in the cluster resource. Keep its name, mount path, provisioner, StorageClass and access modes unchanged. Confirm the storage class has `allowVolumeExpansion: true` and the CSI driver supports [volume expansion](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#expanding-persistent-volumes-claims). Check quota and cost for all replicas first. An increase can incur charges and cannot be undone by requesting a smaller size.

For example, to grow the first BE volume of a DorisCluster called warehouse from 40Gi to 80Gi, verify its name and current request before applying the change.

```sh
kubectl patch doriscluster warehouse --type=json -p='[
  {"op":"test","path":"/spec/beSpec/persistentVolumes/0/name","value":"data"},
  {"op":"test","path":"/spec/beSpec/persistentVolumes/0/persistentVolumeClaimSpec/resources/requests/storage","value":"40Gi"},
  {"op":"replace","path":"/spec/beSpec/persistentVolumes/0/persistentVolumeClaimSpec/resources/requests/storage","value":"80Gi"}
]'
```

Volumes that the Operator provisions support this directly, and so do the volumes of a StatefulSet that a release after 26.0.1 created. Releases up to 26.0.1 ignored a new size of the other volumes. If the StatefulSet is from such a release, review **all** outstanding volume requests on the cluster. To authorize those and subsequent increases, keep this annotation on the cluster resource. For a DorisDisaggregatedCluster, replace `doriscluster` with `dorisdisaggregatedcluster` and use the appropriate resource name.

```sh
kubectl annotate doriscluster warehouse doris.apache.org/allow-volume-expansion=true
```

A larger existing request is never reduced. If you enlarged the claims of all members by hand, set the same size in the cluster resource. This needs no annotation. An unapproved size edit or a larger existing claim is reported separately and does not prevent an independent image update. Scale-out remains blocked until you correct the size; an elasticity pool of that workload does not start a scale-out meanwhile (see [elasticity](elasticity.md)). Reordering named volumes does not change their identity. Nonzero StatefulSet start ordinals are unsupported. A nonzero start ordinal, or a volume name, annotation, StorageClass or access mode that [differs from the existing volumes](#volumes-that-differ-from-the-cluster-resource), is a configuration problem: `Reconciled` reports `InvalidConfiguration`, and `VolumeExpansion` reports `ExpansionBlocked`.

A retained claim of a member that is absent keeps its size until the member returns; the Operator then expands it in place. `Expanded` lists such claims in its message, so that their size is not mistaken for the target.

The Operator verifies the workload and individual claims. It enlarges a claim that a StatefulSet created only while a Pod of this StatefulSet references it. Shared claims are excluded, and so are claims that belong to another object. Avoid editing a PV directly or changing the provisioner to trigger expansion.

The StatefulSet's immutable claim templates retain the original size. The Operator updates each PVC in place and prepares claims for new replicas at the requested size before scaling out. It does not delete Pods to force a remount. Successful requests cannot be rolled back if another request later fails. Correct the underlying problem and the Operator will retry the outstanding work.

```sh
kubectl get doriscluster warehouse -o jsonpath='{.status.conditions[?(@.type=="VolumeExpansion")]}'
kubectl get pvc -o custom-columns='NAME:.metadata.name,REQUEST:.spec.resources.requests.storage,CAPACITY:.status.capacity.storage'
```

Check the condition's observed generation against the current resource generation. Pod availability and successful submission of a storage request do not establish that the filesystem has grown.

On AWS, choose a size that lasts. To expand an EBS volume again, first wait until AWS reports the state `completed` for its last modification, which took about five minutes for volumes of 10 to 50 GiB. If you are too early, AWS refuses the change, and Kubernetes waits longer after each attempt, up to 30 minutes. In our tests, the second expansion took up to 11 minutes without this wait, and 74 seconds with it.

```sh
aws ec2 describe-volumes-modifications --volume-ids <volume-id> --query 'VolumesModifications[].ModificationState'
```

| VolumeExpansion reason | What to check |
|---|---|
| Expanding | Wait for the PVC capacity to reach the target. If the message says that the last attempt failed, Kubernetes tries again by itself. For example, AWS refuses another change of an EBS volume with `in OPTIMIZING state, cannot currently modify` for some minutes after an expansion, and longer for a large volume. If another error stays, correct its cause. |
| FileSystemResizePending | Check driver instructions. If a remount is necessary, plan a safe rolling restart with sufficient healthy replicas. |
| ExpansionBlocked | Read the message for an ownership, opt-in, shrink, immutable field or admission problem. |
| ExpansionFailed | The storage driver refuses this size. Read the error in the message, the PVC events and the log of the driver. |
| ObservationIncomplete | A component was skipped. Check Reconciled before relying on the result. |
| Expanded | The claims of the current members reached their targets with no pending resize conditions. Retained claims of absent members are listed and grow when their member returns. |

## When a PVC is deleted, and when it stays

| What you do | PVCs |
|---|---|
| Delete the cluster | Stay |
| Reduce `replicas` of FE | The Operator deletes the PVCs of an FE as soon as it has removed this FE from Doris |
| Reduce `replicas` of BE, CN or Broker in a DorisCluster | Stay |
| Reduce `replicas` of a compute group | The Operator deletes the PVCs that it provisioned (`provisioner: operator`) after their Pods are gone, except a PVC that keeps the [runtime configuration](runtime_config_persistence.md). The others stay. |
| Remove a compute group | The Operator deletes the PVCs that it provisioned after the Pods of the group are gone. The others stay. |
| Remove `feSpec`, `beSpec`, `cnSpec` or `brokerSpec` | Stay |

This lists the PVCs of one component with the Pod that uses each of them:

```sh
kubectl -n <namespace> describe pvc -l app.doris.ownerreference/name=<cluster>-be | grep -E '^(Name|Used By):'
```

For a DorisDisaggregatedCluster, `-l app.doris.disaggregated.cluster=<cluster>` lists those of all components. A PVC with `<none>` still holds its volume and costs storage. Delete it when you are sure that you do not need its data: a BE that returns with its PVC also returns with its data.

### Create a cluster again on its PVCs

A cluster uses the PVCs of an earlier one with the same name in the same namespace, if its volumes also have the same names. Apply the same definition:

- **Number of FEs.** Keep `replicas` and `electionNumber` of `feSpec`. FE starts only while more than half of the voting FEs in its metadata run. With too few FEs, Doris does not start, and nothing is deleted. The `Reconciled` condition then says for how many FEs there are PVCs. Set both numbers back, and the cluster starts with its data.
- **Size.** A larger size in the definition also enlarges the existing PVCs. This needs no annotation.
- **Image.** An image with another user can meet files that this user cannot use. See [PVCs from an earlier cluster or a scale-in](../non-root-runtime.md#pvcs-from-an-earlier-cluster-or-a-scale-in).

When all Pods are ready, FE can need up to two more minutes until it reaches the backends at their new addresses.

### Replace the volume of a Pod

To give a Pod a new, empty volume, for example after a disk failure, delete the PVC and then the Pod. Check in Doris first that other replicas hold the data. For an FE, check that another FE is the master.

If you delete only the PVC, Kubernetes keeps it, and the Pod runs on. **As soon as this Pod stops for any reason, the data on the volume are lost.** The `Reconciled` condition is then `False` with the reason `PVCDeleted`, and the Operator makes no other change to this component until you have deleted the Pod. Releases up to 26.0.1 did not report this. A deleted PVC shows the status `Terminating` in `kubectl get pvc`.

A deleted PVC cannot be restored, but its volume can be kept. Set the reclaim policy before the Pod stops:

```sh
kubectl -n <namespace> get pvc <pvc> -o jsonpath='{.spec.volumeName}'
kubectl patch pv <volume> -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'
kubectl -n <namespace> delete pod <pod>
```

The Pod starts again with a new volume, and the old one stays as `Released`. To read its data, remove its `spec.claimRef` and create a PVC of another name with `spec.volumeName`:

```sh
kubectl patch pv <volume> --type=json -p '[{"op":"remove","path":"/spec/claimRef"}]'
```

## Share a directory of JDBC drivers

Create a ReadWriteMany PVC in the DorisCluster namespace and populate it
before deployment. A mount hides any files already in the image directory.
Use a separate writer to publish versioned files. To let only FE and BE read
the files, add the following to the DorisCluster spec.

```yaml
spec:
  sharedPersistentVolumeClaims:
    - persistentVolumeClaimName: catalog-jars
      supportComponents: [fe, be]
      mountPath: "${DORIS_HOME}/jdbc_drivers"
      readOnly: true
```

In the doris Helm chart, set `dorisCluster.sharedPersistentVolumeClaims` to
the same list. Upgrade the CRD before using `readOnly`. It defaults to false.
An empty component list selects all components. Both `$DORIS_HOME` and
`${DORIS_HOME}` expand to the component directory. Updating the PVC contents
does not trigger a restart.

Keep the driver directory outside configuration, data and other component
mounts. Even a read-only mount can hide the underlying files. On a conflict with
one component, the Operator leaves all components as they are, and the message says
whether the shared PVC or the volume of the component has to go. It does not
provision, resize or remove the shared claim.
