中文 | [English](persistent_volume.md)

# 持久化存储 与 ConfigMap

Doris-Operator 支持 Doris 各个组件的 pod 挂载 PV（Persistent Volume）。

PV 一般由 kubernetes 系统管理员创建，Doris-Operator 部署 Doris 服务的时候不直接使用 PV，而是通过 PVC 声明一组资源来向 kubernetes 集群申请 PV。
当 PVC 被创建时，Kubernetes 将尝试将其与符合要求的可用 PV 进行绑定。
StorageClass 屏蔽了管理员手动创建 PV 的过程，对于没有现成的 PV 满足 PVC 需求时，可以根据 StorageClass 动态分配 PV。
PV 提供多种存储类型，主要分为两大类：网络存储、本地存储。两者基于各自原理和实现，为用户提供不同的性能和使用方式的体验，用户可以依据自己的容器化的服务类型和自身需求选择。

如果部署时未对 PVC 进行配置，Doris-Operator 默认 使用 `emptyDir` 模式来存储 元数据 数据文件 和 运行日志。当 pod 重新启动时，相关数据将会丢失。

建议持久化存储的节点目录类型：
* FE：doris-meta、log
* BE：storage、log
* CN：storage、log
* BROKER：log

Doris-Operator 同时将日志输出到 console 和 指定目录下。如果用户的 Kubernetes 系统有完整的日志收集能力，可通过 console 输出来收集 Doris INFO 级别（默认）的日志信息。
但是这里仍然推荐配置 PVC 来持久化日志文件，因为除了 INFO 级别日志还会有诸如 fe.out、be.out、audit.log 以及 垃圾回收日志，便于快速定位问题和审计日志回溯。


ConfigMap 是 Kubernetes 中用于存储配置文件的资源对象，它允许动态挂载配置文件，并将配置文件与应用程序解耦，使得配置的管理更加灵活和可维护。
像 PVC 一样 ConfigMap 可以被 Pod 引用，以便在应用程序中使用配置数据。


## 将共享文件与 Doris 数据分开

用 `spec.sharedPersistentVolumeClaims` 挂载已有的文件系统 PVC，存放 JDBC 驱动等共享文件。FE 元数据和 BE 数据应使用各副本独立的存储。空的 `supportComponents` 会选中全部组件。

```yaml
spec:
  sharedPersistentVolumeClaims:
    - persistentVolumeClaimName: catalog
      mountPath: /drivers
      supportComponents: [fe, be]
```

共享卷名不能与组件卷名或独立卷模板名冲突。挂载点要避开数据、配置、Secret、Kerberos 及其他组件挂载目录，包括这些目录的父目录和子目录。只读挂载也会遮住文件。比如 `/data` 和 `/data/jars` 冲突，但 `/data` 和 `/data2` 可以共存。FE 使用 `meta_dir` 指定的单个目录。BE 取 `storage_root_path` 每项中逗号前的完整路径。`/data.v1/store` 和 `/data.SSD,100` 对应的目录分别是 `/data.v1/store` 和 `/data.SSD`。

### 升级和纠正配置

先检查 `Reconciled` 状态、StatefulSet 的挂载点和卷模板，再核对实际 Pod 使用的 PVC。

```sh
kubectl get doriscluster warehouse -o jsonpath='{.status.conditions[?(@.type=="Reconciled")]}'
kubectl get sts warehouse-be -o yaml
kubectl get pod warehouse-be-0 -o yaml
kubectl get pvc
```

| 原因 | 处理方式 |
|---|---|
| WaitSharedPVC | 在同一命名空间创建外部 PVC。已有的 Pending 文件系统卷可以先调度 Pod，再按 WaitForFirstConsumer 绑定。 |
| InvalidConfiguration | 恢复上一次可用的配置，把共享文件移到独立目录。仅有历史共享挂载无法证明冲突早已存在。共享文件需要单独的 Filesystem 卷。 |
| SharedStorageMigrationRequired | 旧工作负载已有重叠挂载。先核实每个副本实际使用的文件并备份，再迁移共享文件。 |
| StorageMigrationRequired | 旧版本截断了带点路径。先检查原目录和数据卷，再迁移或显式保留原 mountPath。 |

Operator 会保留冲突组件的 StatefulSet，暂停该组件的卷创建、扩容和清理。提交正确的配置后自动恢复。如果多个副本可能已共用数据，先核对副本健康情况，再逐个恢复或重建。不要通过删除旧卷消除告警。Operator 无法识别容器内的软链接，也无法判断两个不同 PVC 是否指向同一外部目录。

保护范围以外的共享卷之间存在嵌套、既有 PVC 缺少 RWX 权限时，仍以告警为主。建议将嵌套挂载移到同级目录，扩容前确认存储驱动支持多节点挂载。同一节点的多个 Pod 可能同时挂载 ReadWriteOnce 卷。

对于使用共享卷的 FE 和 BE，Operator 会按挂载布局为 `/etc/doris` 的核心 ConfigMap 建立归集群所有的 `doris-storage-config-*` 副本，其中包含该 ConfigMap 的其他文件。请编辑原对象。未通过校验的内容不会写入副本，重建 Pod 时仍能读取上一次通过校验的内容。正常编辑会更新副本，沿用原有重启策略。旧布局的副本保留到集群删除，供旧版本 Pod 使用。

升级时，模板未变或仅调整副本数的存量集群继续直接引用原 ConfigMap，直到下一次计划内模板更新。此时 Kubernetes 仍可能将原地编辑的内容投射给 Pod。建议为每个版本创建独立且不可变的 ConfigMap，发现错误后立即恢复原配置。

## StorageClass

Doris-Operator 提供了使用 Kubernetes 默认 `StorageClass` 模式来支持 FE 和 BE 数据存储，其中存储路径（mountPath）使用镜像里的默认配置。
如果用户需要自己指定 StorageClass 则需要在 `spec.feSpec.persistentVolumes` 内修改 `persistentVolumeClaimSpec.storageClassName`，参考如下：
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
    image: selectdb/doris.fe-ubuntu:2.0.2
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
    image: selectdb/doris.be-ubuntu:2.0.2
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

## 定制化 ConfigMap
Doris 在 Kubernetes 使用 `ConfigMap` 实现配置文件和服务解耦。 在部署 `doriscluster` 之前需要提前在同 `namespace` 下部署想要使用的 `ConfigMap`，以下样例展示了 FE 使用名称为 fe-configmap 的 `ConfigMap`， BE 使用名称为 be-configmap 的 `ConfigMap` 的集群相关 yaml:

FE 的 ConfigMap 样例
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

    JAVA_OPTS="-Djavax.security.auth.useSubjectCredsOnly=false -Xss4m -Xmx8192m -XX:+UseMembar -XX:SurvivorRatio=8 -XX:MaxTenuringThreshold=7 -XX:+PrintGCDateStamps -XX:+PrintGCDetails -XX:+UseConcMarkSweepGC -XX:+UseParNewGC -XX:+CMSClassUnloadingEnabled -XX:-CMSParallelRemarkEnabled -XX:CMSInitiatingOccupancyFraction=80 -XX:SoftRefLRUPolicyMSPerMB=0 -Xloggc:$DORIS_HOME/log/fe.gc.log.$CUR_DATE"

    # For jdk 9+, this JAVA_OPTS will be used as default JVM options
    JAVA_OPTS_FOR_JDK_9="-Djavax.security.auth.useSubjectCredsOnly=false -Xss4m -Xmx8192m -XX:SurvivorRatio=8 -XX:MaxTenuringThreshold=7 -XX:+CMSClassUnloadingEnabled -XX:-CMSParallelRemarkEnabled -XX:CMSInitiatingOccupancyFraction=80 -XX:SoftRefLRUPolicyMSPerMB=0 -Xlog:gc*:$DORIS_HOME/log/fe.gc.log.$CUR_DATE:time"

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

注意，使用 FE 的 ConfigMap ，必须为 `fe.conf` 添加 `enable_fqdn_mode = true`，具体原因可参考 [此处文档](https://doris.apache.org/zh-CN/docs/dev/admin-manual/cluster-management/fqdn)

BE 的 ConfigMap 样例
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

    JAVA_OPTS="-Xmx1024m -DlogPath=$DORIS_HOME/log/jni.log -Xloggc:$DORIS_HOME/log/be.gc.log.$CUR_DATE -Djavax.security.auth.useSubjectCredsOnly=false -Dsun.java.command=DorisBE -XX:-CriticalJNINatives -DJDBC_MIN_POOL=1 -DJDBC_MAX_POOL=100 -DJDBC_MAX_IDLE_TIME=300000 -DJDBC_MAX_WAIT_TIME=5000"

    # For jdk 9+, this JAVA_OPTS will be used as default JVM options
    JAVA_OPTS_FOR_JDK_9="-Xmx1024m -DlogPath=$DORIS_HOME/log/jni.log -Xlog:gc:$DORIS_HOME/log/be.gc.log.$CUR_DATE -Djavax.security.auth.useSubjectCredsOnly=false -Dsun.java.command=DorisBE -XX:-CriticalJNINatives -DJDBC_MIN_POOL=1 -DJDBC_MAX_POOL=100 -DJDBC_MAX_IDLE_TIME=300000 -DJDBC_MAX_WAIT_TIME=5000"

    # since 1.2, the JAVA_HOME need to be set to run BE process.
    # JAVA_HOME=/path/to/jdk/

    # https://github.com/apache/doris/blob/master/docs/zh-CN/community/developer-guide/debug-tool.md#jemalloc-heap-profile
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
使用以上两个 `ConfigMap` 的 `doriscluster` 部署样例:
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
    image: selectdb/doris.fe-ubuntu:2.0.2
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
    image: selectdb/doris.be-ubuntu:2.0.2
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
    image: selectdb/doris.broker-ubuntu:2.0.2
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
这里的 `resolveKey` 是传入配置文件名（必须是`fe.conf`，`be.conf` 或 `apache_hdfs_broker.conf`，cn 节点也是 `be.conf`） 用以解析传入的 Doris 集群配置的文件，doris-operator 会去解析该文件去指导 doriscluster 的定制化部署。

## 为 conf 目录添加特殊配置文件
本段落用来供参考 需要在 Doris 节点的 conf 目录放置配置其他文件的容器化部署方案。比如常见的 [数据湖联邦查询](https://doris.apache.org/zh-CN/docs/dev/lakehouse/multi-catalog/hive) 的 hdfs 配置文件映射。

这里以 BE 的 ConfigMap 和 需要添加的 core-site.xml 文件为例：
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
注意，`data` 内数据结构如下键值对映射：
 ```yaml
data:
  文件名_1:
    文件文本内容_1
  文件名_2:
    文件文本内容_2
  文件名_3:
    文件文本内容_3
 ```

## BE 多盘配置
Doris 的 BE 服务支持多盘挂载，在服务器时代能够很好满足一个计算资源和存储资源不匹配的问题，同时使用多盘也能够很好提高 Doris 的存储效率。在 Kubernetes 上 Doris 同样可以挂载多盘来实现存储效益最大化。在 Kubernetes 上使用多盘需要配合配置文件一起使用。
为实现服务和配置解耦，Doris 采用 `ConfigMap` 来作为配置的承载，实现配置文件动态挂载给服务使用。
以下为 BE 服务使用 `ConfigMap` 来承载配置文件，挂载两块盘供BE使用的 doriscluster 配置：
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
    image: selectdb/doris.fe-ubuntu:2.0.2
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
    image: selectdb/doris.be-ubuntu:2.0.2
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
与默认样例相比增加了 `configMapInfo` 的配置，同时也增加了一个 `persistentVolumeClaimSpec` 的配置，[`persistentVolumeClaimSpec`](https://kubernetes.io/docs/reference/kubernetes-api/config-and-storage-resources/persistent-volume-claim-v1/#PersistentVolumeClaimSpec) 完全遵循 Kubernetes 原生资源 PVC spec 的定义格式。
样例中 `configMapInfo` 标识 BE 部署后使用同 `namespace` 下哪一个 ConfigMap 以及 哪一个 key 对应的内容作为配置文件启动，其中 key 为必须为 be.conf。以下为需要预先部署的配合上述 `doriscluster` ConfigMap 样例：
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

    JAVA_OPTS="-Xmx1024m -DlogPath=$DORIS_HOME/log/jni.log -Xloggc:$DORIS_HOME/log/be.gc.log.$CUR_DATE -Djavax.security.auth.useSubjectCredsOnly=false -Dsun.java.command=DorisBE -XX:-CriticalJNINatives -DJDBC_MIN_POOL=1 -DJDBC_MAX_POOL=100 -DJDBC_MAX_IDLE_TIME=300000 -DJDBC_MAX_WAIT_TIME=5000"

    # For jdk 9+, this JAVA_OPTS will be used as default JVM options
    JAVA_OPTS_FOR_JDK_9="-Xmx1024m -DlogPath=$DORIS_HOME/log/jni.log -Xlog:gc:$DORIS_HOME/log/be.gc.log.$CUR_DATE -Djavax.security.auth.useSubjectCredsOnly=false -Dsun.java.command=DorisBE -XX:-CriticalJNINatives -DJDBC_MIN_POOL=1 -DJDBC_MAX_POOL=100 -DJDBC_MAX_IDLE_TIME=300000 -DJDBC_MAX_WAIT_TIME=5000"

    # since 1.2, the JAVA_HOME need to be set to run BE process.
    # JAVA_HOME=/path/to/jdk/

    # https://github.com/apache/doris/blob/master/docs/zh-CN/community/developer-guide/debug-tool.md#jemalloc-heap-profile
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
在使用多盘时，`ConfigMap` 中 `storage_root_path` 对应值中的路径要与 `doriscluster` 中 `persistentVolume` 各个挂载路径对应。[`storage_root_path`](https://doris.apache.org/zh-CN/docs/dev/admin-manual/config/be-config/#storage_root_path) 对应的书写规则请参考链接中文档。
在使用云盘的情形下，介质统一使用 `SSD`。

## 扩大已有卷的容量

在集群资源中调大原卷的 `persistentVolumeClaimSpec.resources.requests.storage`。保留卷名、挂载路径、provisioner、StorageClass 和访问模式。先确认 StorageClass 设置了 `allowVolumeExpansion: true`，CSI 驱动支持[卷扩容](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#expanding-persistent-volumes-claims)，并核算所有副本的配额和费用。扩容后不能通过调低容量撤销操作。

例如，要将 warehouse 集群的第一个 BE 数据卷从 40Gi 扩到 80Gi，可以先校验原卷名和容量，再提交变更。

```sh
kubectl patch doriscluster warehouse --type=json -p='[
  {"op":"test","path":"/spec/beSpec/persistentVolumes/0/name","value":"data"},
  {"op":"test","path":"/spec/beSpec/persistentVolumes/0/persistentVolumeClaimSpec/resources/requests/storage","value":"40Gi"},
  {"op":"replace","path":"/spec/beSpec/persistentVolumes/0/persistentVolumeClaimSpec/resources/requests/storage","value":"80Gi"}
]'
```

新建的 StatefulSet 和由 Operator 创建的卷直接支持扩容。对于旧版 StatefulSet 创建的原生卷，先核对整个集群的容量申请。旧版本可能忽略了先前的扩容请求。确认要执行这些请求后，在集群上添加并保留以下注解。存算分离集群使用 `dorisdisaggregatedcluster` 和对应的资源名。

```sh
kubectl annotate doriscluster warehouse doris.apache.org/allow-volume-expansion=true
```

若已有卷的申请值较大，Operator 不会缩小该卷。未授权的扩容请求和容量偏差单独报告，不影响独立的镜像升级。若增加副本需要使用被拒绝的容量，该操作仍会暂停；此期间该工作负载的弹性伸缩池不会开始扩容（见 [elasticity](elasticity.md)）。按名称识别卷，调整列表顺序不会改变对应关系。不支持非零的 StatefulSet 起始序号。修改卷名、注解、StorageClass 或访问模式，或使用非零起始序号，属于配置问题：`Reconciled` 报告 `InvalidConfiguration`，`VolumeExpansion` 报告 `ExpansionBlocked`。

成员缺席时，其保留的卷保持原容量，成员回来后 Operator 再原地扩容。`Expanded` 的消息会列出这些卷，以免把它们的容量误认为目标值。

缩容后保留的原生卷若没有集群标记，允许先按原容量恢复缺失的 Pod，核实挂载关系后再扩容。存算一体 FE 缩容时会保留未标记、共享、仍被引用或序号不连续的卷。手工回收前请核对归属和数据。

Operator 会核对工作负载和每张 PVC 的归属。旧的原生 PVC 没有集群标记时，必须能验证当前 StatefulSet 的对应 Pod 引用了该卷。共享卷不参与扩容。不要直接修改 PV，也不要切换 provisioner 来触发扩容。

StatefulSet 中不可变的卷模板保留原大小。Operator 直接更新已有 PVC，后续增加副本前按新容量准备对应卷。Operator 不会为了扩容自动删除 Pod。部分卷申请成功后，其他卷若失败，请处理失败原因，Operator 会重试未完成的操作。已扩容的卷不会回滚。

```sh
kubectl get doriscluster warehouse -o jsonpath='{.status.conditions[?(@.type=="VolumeExpansion")]}'
kubectl get pvc -o custom-columns='NAME:.metadata.name,REQUEST:.spec.resources.requests.storage,CAPACITY:.status.capacity.storage'
```

请核对条件中的 observedGeneration 与当前资源 generation 是否一致。Pod 可用、PVC 申请已更新时，文件系统可能还在扩容。

| VolumeExpansion 原因 | 处理方式 |
|---|---|
| Expanding | 等待 PVC 报告的容量达到目标值。 |
| FileSystemResizePending | 查看驱动是否要求重新挂载。确有需要时，确保健康副本充足再安排安全的滚动重启。 |
| ExpansionBlocked | 根据提示处理归属、旧卷授权、缩容、不可变字段或准入校验问题。 |
| ExpansionFailed | 检查 PVC 事件和存储驱动报告的错误。 |
| ObservationIncomplete | 本轮有组件未检查，请查看 Reconciled 条件。 |
| Expanded | 当前成员的卷容量已达到目标，且没有待完成的扩容条件。缺席成员保留的卷会单独列出，成员回来后扩容。 |

从 DorisDisaggregatedCluster 中删除计算组后，Operator 会在该组的 StatefulSet 已删除、且没有 Pod 引用时，删除它为该组创建的卷（`provisioner: operator`）。原生 StatefulSet 模板创建的卷沿用 Kubernetes 的保留行为。
