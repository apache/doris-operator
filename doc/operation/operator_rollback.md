# Return to Operator 26.0.1

After an upgrade, you can return to Operator 26.0.1. Only the Operator goes back.
**Keep the CRDs.** The CRDs of 26.0.1 would remove the new settings from your clusters
for good.

`helm rollback` or the old manifest alone are not enough. 26.0.1 does not know everything
that this release writes into a StatefulSet. It keeps an init container, for example, but
removes the volume that this container mounts, and Kubernetes then refuses to create the
Pods. In the steps below you therefore delete the StatefulSets, **but not their Pods**.
26.0.1 creates the StatefulSets again from the cluster resources. The Pods keep running, and
Kubernetes then replaces those that differ, one after another. The volumes stay.

The steps also work if this release of the Operator does not run any more, or if you have
already installed 26.0.1 and Pods are missing.

| Cluster | Pods that are replaced |
| --- | --- |
| Created by 26.0.1 and not changed since the upgrade | None |
| All others | Each Pod once |

**Plan a maintenance window.** All components are replaced at the same time, and the Pods of
one component one after another. In our small test clusters, this took about 80 seconds for
each FE and 40 seconds for each BE or compute node:

- With one FE, the database stopped for one to two minutes.
- With three FEs, writes failed for up to three minutes, because the next master FE can be
  replaced right after the first one. Reads stopped for up to 80 seconds.
- In a `DorisCluster`, a table with `replication_num` 1 cannot be used while a BE that holds a
  part of it is replaced.

## Before you start

- **Let running changes finish**, such as an image update, a scale-in or a migration to a
  non-root image. Every cluster should report `True`:

  ```shell
  kubectl get dorisclusters,dorisdisaggregatedclusters -A \
    -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,RECONCILED:.status.conditions[?(@.type=="Reconciled")].status,COMPLETE:.status.conditions[?(@.type=="RolloutComplete")].status,MESSAGE:.status.conditions[?(@.type=="Reconciled")].message'
  ```

  `COMPLETE` is `<none>` for a `DorisCluster`. If a cluster reports `False`, the Operator may
  hold a change back, for example because it would remove a voting FE. **26.0.1 makes such a
  change at once and without a check.** Undo it in step 2, or complete it as the message says.
  A return in the middle of an image update has not been tested.

- **FE and BE need persistent volumes.** An FE without one loses its metadata when its Pod
  is replaced, and a BE its data. Do not use the steps for such a cluster. Copy the data to
  a cluster with volumes first.

- **Save the cluster resources**, and list the settings that behave differently with 26.0.1:

  ```shell
  kubectl get dorisclusters,dorisdisaggregatedclusters -A -o yaml > clusters-before-return.yaml
  grep -nE -e '^    (name|namespace):' \
    -e '(authSecretProviderClass|elasticity|autoScalingPolicy|systemInitMode):' \
    -e '(heapMemory|runtimeConfigPersistence|initContainers|extraVolumes|readOnly):' \
    -e 'mountPath:.*[{]DORIS_HOME' clusters-before-return.yaml
  ```

## Steps

### 1. Stop the Operator

Suspend GitOps tools first. Doris runs on without the Operator. If the second command reports
an error, an Operator may still run. Do not go on until its Pod is gone.

```shell
kubectl -n doris scale deployment/doris-operator --replicas=0
kubectl -n doris wait --for=delete pod -l control-plane=doris-operator --timeout=120s
```

### 2. Change the cluster resources

Change them where you maintain them, for example in the values of the chart, and apply them.
Nothing happens to the Pods yet, because no Operator runs.

| You use | Change |
| --- | --- |
| `authSecretProviderClass` | Create a [Secret](initial_password.md#supply-the-first-login) with the same `username` and `password`. Write its name to `authSecret`, and remove `authSecretProviderClass`. |
| `elasticity` or `autoScalingPolicy` | Set `replicas` of the CNs or the compute group to the number that `kubectl get statefulsets -A` shows now. 26.0.1 would stop the other Pods at once. |
| `systemInitMode: NodePrepared` | Replace it with `skipDefaultSystemInit: true`. |
| `${DORIS_HOME}` in the `mountPath` of a shared PVC | Write `$DORIS_HOME`. |
| Another [port of the meta service](network.md#change-the-port-of-the-meta-service), set after the upgrade | If the Service `<name>-ms` has a port with the name `former-brpc-port`, write its number to `brpc_listen_port` in `doris_cloud.conf`. Otherwise keep the port. |
| Several ConfigMaps with `fe.conf`, `be.conf` or `apache_hdfs_broker.conf` for one component | Remove [those that Doris does not read](persistent_volume.md#several-copies-of-a-configuration-file). |
| A line in these files, or in `doris_cloud.conf`, that [refers to itself](persistent_volume.md#lines-that-the-operator-cannot-read), together with other ports or directories than the default ones | Write the line without the reference. |

All other new settings can stay. 26.0.1 ignores them, and they work again after the next
upgrade. [Until then](#what-is-different-with-2601), some things are different.

### 3. Delete the StatefulSets, but not the Pods

**Do not leave out `--cascade=orphan`.** Without it, all Pods stop at the same time.

```shell
kubectl delete statefulsets -A -l app.doris.ownerreference/name --cascade=orphan
kubectl delete statefulsets -A -l app.doris.disaggregated.cluster --cascade=orphan
```

If several Operators run in your Kubernetes cluster, use `-n <namespace>` instead of `-A`.

### 4. Install Operator 26.0.1

Do not install its CRDs.

- With YAML:

  ```shell
  curl -fsSL https://raw.githubusercontent.com/apache/doris-operator/26.0.1/config/operator/operator.yaml \
    | sed 's|apache/doris:operator-latest|apache/doris:operator-26.0.1|g' | kubectl apply -f -
  ```

- With Helm, name the revision of 26.0.1. Without a number, Helm goes back by one revision
  only.

  ```shell
  helm -n doris history doris-operator
  helm -n doris rollback doris-operator <revision>
  ```

- If 26.0.1 is already installed, start it again:

  ```shell
  kubectl -n doris scale deployment/doris-operator --replicas=1
  ```

### 5. Wait until all Pods are replaced

```shell
kubectl -n doris rollout status deployment/doris-operator
kubectl -n doris get deployment doris-operator -o wide
for label in app.doris.ownerreference/name app.doris.disaggregated.cluster; do
  kubectl get statefulsets -A -l "$label" \
    -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,PODS:.spec.replicas,UPDATED:.status.updatedReplicas,READY:.status.readyReplicas'
done
kubectl -n doris logs deployment/doris-operator --all-containers | grep -E 'Not found: |immutable after creation|updates to statefulset spec'
```

26.0.1 creates the StatefulSets within seconds. If FE is down, the others follow when it is
ready. Repeat the commands until `PODS`, `UPDATED` and `READY` are the same in every line. The
image of the Operator should be that of 26.0.1, and the last command should print nothing. If it
prints something, a StatefulSet of the newer release is still there. Repeat steps 1, 3 and 4.

### 6. Allow 26.0.1 to replace Pods

When you change the image or another setting of a compute group later, 26.0.1 replaces the
Pods itself. Its installation does not allow this, and the update would never end. Add the
two permissions, but **not before step 5 is complete**. Otherwise 26.0.1 and Kubernetes
replace the same Pods at the same time, which takes several minutes longer.

```shell
kubectl apply -f - <<'EOF'
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: doris-operator-26.0.1-pods
rules:
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["delete"]
- apiGroups: [""]
  resources: ["pods/exec"]
  verbs: ["create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: doris-operator-26.0.1-pods
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: doris-operator-26.0.1-pods
subjects:
- kind: ServiceAccount
  name: doris-operator
  namespace: doris
EOF
```

Then resume your GitOps tools.

## What is different with 26.0.1

| Setting | With 26.0.1 |
| --- | --- |
| FE heap, with or without `heapMemory` | FE uses the heap of your `fe.conf`, or 8 GB from the image. If its memory limit is lower, set the heap in `JAVA_OPTS` and `JAVA_OPTS_FOR_JDK_17` of `fe.conf` in step 2. |
| `runtimeConfigPersistence` | FE and BE lose the values that were changed online. Write those that you need to the ConfigMaps in step 2. |
| `extraVolumes`, `extraVolumeMounts`, `initContainers` | The Pods start without them. Files that they provide are missing. |
| `elasticity` | The number of Pods stays at `replicas`. The HPA still exists but has no effect. |
| A non-root image | The volumes of the running Pods are prepared, but those of new Pods are not. Set `securityContext.fsGroup` to the group of the image before you add nodes. |
| `readOnly` of a shared PVC | The volume is writable. |
| A [paused](operator_upgrade_control.md#pause-a-cluster) cluster | 26.0.1 does not know the annotation and changes the cluster like all others. |
| A `DorisCluster` and a `DorisDisaggregatedCluster` under one Operator | 26.0.1 can mix up their configuration files for a moment. It then replaces single Pods without a reason, also during the steps above. |
| PVCs of FE and of compute groups that are left after a scale-in | 26.0.1 deletes them. Those of a compute group hold the file cache and the logs. |
| `priorityClassName`, `enableDefaultAffinity`, `imagePullPolicy`, `defaultSystemInitResources` and `enableWorkloadGroup` of CN | They have no effect. |

## Upgrade again

[Upgrade the Operator](operator_upgrade_control.md) as before. The settings that you left in
the cluster resources take effect again, which replaces the Pods that need them once.
`helm rollback` has also restored your former values, so change `dorisOperator.image.tag` again
if they set it. If you bound [credentials](initial_password.md#bind-the-operator-first) to the
Operator, bind them again. Then remove the additional permissions:

```shell
kubectl delete clusterrole,clusterrolebinding doris-operator-26.0.1-pods
```
