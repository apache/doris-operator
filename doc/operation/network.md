# Access the Doris cluster

The Operator creates Kubernetes Services so clients can reach Doris as Pods
change. For a `DorisCluster`, set `spec.feSpec.service.type` and
`spec.beSpec.service.type` independently. Each supports `ClusterIP`,
`LoadBalancer` and `NodePort`.

Do not edit these Services by hand. The Operator reverts the change and records a
`ServiceReverted` Warning event. If the cluster resource has no field for what you
need, create a Service of your own with the same selector.

If you remove an annotation from the cluster resource, the Operator removes it from the
Service too. Annotations that other programs have added stay. Remove the annotations of
a load balancer together with the type `LoadBalancer`. Some controllers follow them even
if the type is `ClusterIP`. Then check in your cloud that the load balancer is gone.

## Access within the Kubernetes cluster

### ClusterIP mode

By default, clients inside Kubernetes can connect to the ClusterIP Services
`<cluster-name>-fe-service` and `<cluster-name>-be-service`. List them in
the namespace where you deployed Doris.

```sh
kubectl -n "$namespace" get service
```

The examples below use a cluster with three FEs and three BEs.

```yaml
apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata:
  labels:
    app.kubernetes.io/name: doriscluster
    app.kubernetes.io/instance: doriscluster-sample
    app.kubernetes.io/part-of: doris-operator
  name: doriscluster-sample
spec:
  feSpec:
    replicas: 3
    limits:
      cpu: 6
      memory: 12Gi
    requests:
      cpu: 6
      memory: 12Gi
    image: apache/doris:fe-4.1.6
  beSpec:
    replicas: 3
    limits:
      cpu: 8
      memory: 16Gi
    requests:
      cpu: 8
      memory: 16Gi
    image: apache/doris:be-4.1.6
```
We view `kubectl get service` through the command as follows:
```shell
$ kubectl get service
NAME                              TYPE        CLUSTER-IP       EXTERNAL-IP   PORT(S)                               AGE
doriscluster-sample-be-internal   ClusterIP   None             <none>        9050/TCP                              12h
doriscluster-sample-be-service    ClusterIP   172.20.217.234   <none>        9060/TCP,8040/TCP,9050/TCP,8060/TCP   12h
doriscluster-sample-fe-internal   ClusterIP   None             <none>        9030/TCP                              12h
doriscluster-sample-fe-service    ClusterIP   172.20.183.136   <none>        8030/TCP,9020/TCP,9030/TCP,9010/TCP   12h
```
There are two types of services, FE and BE, displayed through the command. The service with the suffix `internal` is the service used by Doris for internal communication and is not available externally. The suffix `-service` is a Service for users to use.
In this example, the `CLUSTER-IP` corresponding to `doriscluster-sample-fe-service` and the corresponding `PORT` can be used on the K8s cluster to access different port services of FE. Using `doriscluster-sample-be-service` Service
And the corresponding `PORT` port to access BE's services.

## Access outside the Kubernetes cluster
### LoadBalancer Mode
If the cluster is created on a relevant cloud platform, it is recommended to use the `LoadBalancer` mode to access the FE and BE services within the cluster. The `ClusterIP` mode is used by default. If you want to use the `LoadBalancer` mode, please configure the following configuration in the spec of each component:
```yaml
service:
  type: LoadBalancer
```
Taking the default configuration as a modification blueprint for example, we use `LoadBalancer` as the access mode of FE and BE on the cloud platform. The deployment configuration is as follows:
```yaml
apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata:
  labels:
    app.kubernetes.io/name: doriscluster
    app.kubernetes.io/instance: doriscluster-sample
    app.kubernetes.io/part-of: doris-operator
  name: doriscluster-sample
spec:
  feSpec:
    replicas: 3
    service:
      type: LoadBalancer
    limits:
      cpu: 6
      memory: 12Gi
    requests:
      cpu: 6
      memory: 12Gi
    image: apache/doris:fe-4.1.6
  beSpec:
    replicas: 3
    service:
      type: LoadBalancer
    limits:
      cpu: 8
      memory: 16Gi
    requests:
      cpu: 8
      memory: 16Gi
    image: apache/doris:be-4.1.6
```
By viewing the `kubectl get service` command, view the corresponding Service display as follows:
```shell
$ kubectl get service
NAME                              TYPE           CLUSTER-IP       EXTERNAL-IP                                                               PORT(S)                                                       AGE
doriscluster-sample-be-internal   ClusterIP      None             <none>                                                                    9050/TCP                                                      14h
doriscluster-sample-be-service    LoadBalancer   172.20.217.234   a46bbcd6998c7436bab8ee8fba9f5e81-808549982.us-east-1.elb.amazonaws.com    9060:32060/TCP,8040:30615/TCP,9050:31742/TCP,8060:31127/TCP   14h
doriscluster-sample-fe-internal   ClusterIP      None             <none>                                                                    9030/TCP                                                      14h
doriscluster-sample-fe-service    LoadBalancer   172.20.183.136   ac48284932b044251bfac389b453118f-1412731848.us-east-1.elb.amazonaws.com   8030:32213/TCP,9020:31080/TCP,9030:31433/TCP,9010:30585/TCP   14h
```
External ports corresponding to `EXTERNAL-IP` and `PORT` can be used outside K8s to access the services of various components within K8s. For example, to access the `mysql` client service corresponding to FE's 9030, you can use the following command to connect:
```shell
mysql -h ac48284932b044251bfac389b453118f-1412731848.us-east-1.elb.amazonaws.com -P 9030 -uroot
```

#### Load balancers on AWS

Install the [AWS Load Balancer Controller](https://docs.aws.amazon.com/eks/latest/userguide/aws-load-balancer-controller.html)
and describe the load balancer with annotations. This example creates a Network Load
Balancer that only clients in your own network can reach:

```yaml
spec:
  feSpec:
    service:
      type: LoadBalancer
      annotations:
        service.beta.kubernetes.io/aws-load-balancer-type: external
        service.beta.kubernetes.io/aws-load-balancer-nlb-target-type: ip
        service.beta.kubernetes.io/aws-load-balancer-scheme: internal
```

In a `DorisDisaggregatedCluster`, `feSpec` and each compute group have the same field.

After a restart, an FE is Ready about 30 seconds before the load balancer sends requests to
it. Kubernetes does not know this and can stop the next FE too early. Label the namespace to
make it wait:

```sh
kubectl label namespace "$namespace" elbv2.k8s.aws/pod-readiness-gate-inject=enabled
```

The label applies to Pods that are created later, so it takes effect with the next rolling
restart. In a test with three FEs, reads of user tables through the load balancer failed for
up to 39 seconds without the label. With it, none failed, and the restart of each FE took 35
to 50 seconds longer.

With and without the label, writes stop for about a minute while the master FE changes.
Queries of `information_schema.tables`, with which dbt lists the tables, for example, fail
during this time too, because Doris sends them to the master FE.

- Set a connection timeout of 1 to 2 seconds in the clients. The load balancer has one address
  in each Availability Zone. If the FE of a zone has just stopped, a connection to the address
  of this zone gets no answer.
- With the label, do not change the ports of the Service by hand. The Operator reverts the
  change after a second. But the controller has already replaced the targets of the load
  balancer, and the FEs are not Ready until it has checked the new ones. In a test, clients
  inside the cluster could not connect for 30 seconds.
- After you have removed the load balancer from the cluster resource, the Service can keep the
  finalizer `service.k8s.aws/resources` for some minutes and show `FailedDeployModel` events
  with `DependencyViolation`. The load balancer is already gone. The controller is waiting
  until AWS lets it delete the security group.

#### Before you open Doris to the internet

- Set passwords for `root` and `admin`. In a new cluster, both are empty. See
  [Management accounts and initial passwords](initial_password.md).
- Allow only the addresses that need access. On AWS, list them in the annotation
  `service.beta.kubernetes.io/load-balancer-source-ranges`, for example `203.0.113.0/24`.
- Use a VPN or another encrypted connection. By default, Doris does not encrypt the
  connections to the ports 9030, 8030 and 8040. When FE redirects a Stream Load to a BE, the
  address even contains the user name and the password, and proxies can write it to their
  logs. Send a [Stream Load](#stream-load) directly to the BE Service.

### NodePort Mode
In a private network environment, to access internal services outside K8s, it is recommended to use the `NodePort` mode of K8s. Use the default configuration as a blueprint to configure the `NodePort` access mode in the private network as follows:
```yaml
apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata:
  labels:
    app.kubernetes.io/name: doriscluster
    app.kubernetes.io/instance: doriscluster-sample
    app.kubernetes.io/part-of: doris-operator
  name: doriscluster-sample
spec:
  feSpec:
    replicas: 3
    service:
      type: NodePort
    limits:
      cpu: 6
      memory: 12Gi
    requests:
      cpu: 6
      memory: 12Gi
    image: apache/doris:fe-4.1.6
  beSpec:
    replicas: 3
    service:
      type: NodePort
    limits:
      cpu: 8
      memory: 16Gi
    requests:
      cpu: 8
      memory: 16Gi
    image: apache/doris:be-4.1.6
```
After deployment, view the corresponding Service by viewing the `kubectl get service` command:
```shell
$ kubectl get service
NAME                              TYPE        CLUSTER-IP       EXTERNAL-IP   PORT(S)                                                       AGE
kubernetes                        ClusterIP   10.152.183.1     <none>        443/TCP                                                       169d
doriscluster-sample-fe-internal   ClusterIP   None             <none>        9030/TCP                                                      2d
doriscluster-sample-fe-service    NodePort    10.152.183.58    <none>        8030:31041/TCP,9020:30783/TCP,9030:31545/TCP,9010:31610/TCP   2d
doriscluster-sample-be-internal   ClusterIP   None             <none>        9050/TCP                                                      2d
doriscluster-sample-be-service    NodePort    10.152.183.244   <none>        9060:30940/TCP,8040:32713/TCP,9050:30621/TCP,8060:30926/TCP   2d
```
The above command obtains the port that can be used outside K8s, and obtains the host managed by K8s through the following command:
```shell
$ kubectl get nodes -owide
NAME             STATUS   ROLES    AGE    VERSION                     INTERNAL-IP   EXTERNAL-IP   OS-IMAGE                       KERNEL-VERSION       CONTAINER-RUNTIME
vm-10-7-centos   Ready    <none>   88d    v1.23.17-2+40cc20cc310518   10.16.10.7    <none>        TencentOS Server 3.1 (Final)   5.4.119-19.0009.25   containerd://1.5.13
vm-10-8-centos   Ready    <none>   169d   v1.23.17-2+40cc20cc310518   10.16.10.8    <none>        TencentOS Server 3.1 (Final)   5.4.119-19-0009.3    containerd://1.5.13
```
In a private network environment, use the K8s host and mapped ports to access K8s internal services. For example, we use the host's IP and FE's 9030 mapped port (31545) to connect to `mysql`:
```shell
$ mysql -h 10.16.10.8 -P 31545 -uroot
```

In addition, you can specify the nodePort you need according to your own platform needs.
The Kubernetes master will allocate a port from the given configuration range (general default: 30000-32767) and each Node will proxy to the Service from that port (the same port on each Node). Like the example above, a random port will be automatically generated if not specified.
```yaml
apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata:
  labels:
    app.kubernetes.io/name: doriscluster
    app.kubernetes.io/instance: doriscluster-sample
    app.kubernetes.io/part-of: doris-operator
  name: doriscluster-sample
spec:
  feSpec:
    replicas: 3
    service:
      type: NodePort
      servicePorts:
        - nodePort: 31001
          targetPort: 8030
        - nodePort: 31002
          targetPort: 9020
        - nodePort: 31003
          targetPort: 9030
        - nodePort: 31004
          targetPort: 9010
    limits:
      cpu: 6
      memory: 12Gi
    requests:
      cpu: 6
      memory: 12Gi
    image: apache/doris:fe-4.1.6
  beSpec:
    replicas: 3
    service:
      type: NodePort
      servicePorts:
        - nodePort: 31005
          targetPort: 9060
        - nodePort: 31006
          targetPort: 8040
        - nodePort: 31007
          targetPort: 9050
        - nodePort: 31008
          targetPort: 8060
    limits:
      cpu: 8
      memory: 16Gi
    requests:
      cpu: 8
      memory: 16Gi
    image: apache/doris:be-4.1.6
```
After deployment, check the corresponding Service by viewing the `kubectl get service` command. For access methods, please refer to the above:
```shell
$ kubectl get service
NAME                              TYPE        CLUSTER-IP       EXTERNAL-IP   PORT(S)                                                       AGE
kubernetes                        ClusterIP   10.152.183.1     <none>        443/TCP                                                       169d
doriscluster-sample-fe-internal   ClusterIP   None             <none>        9030/TCP                                                      2d
doriscluster-sample-fe-service    NodePort    10.152.183.67    <none>        8030:31001/TCP,9020:31002/TCP,9030:31003/TCP,9010:31004/TCP   2d
doriscluster-sample-be-internal   ClusterIP   None             <none>        9050/TCP                                                      2d
doriscluster-sample-be-service    NodePort    10.152.183.24    <none>        9060:31005/TCP,8040:31006/TCP,9050:31007/TCP,8060:31008/TCP   2d
```

### Change the query port

MySQL clients connect to the `query_port` of FE. To change it from 9030 to 9130, set
`query_port = 9130` in the `fe.conf` of the ConfigMap. If you have chosen the node port, also
change the `targetPort` of its entry in `servicePorts` (`portMaps` in a
`DorisDisaggregatedCluster`) to 9130. A `DorisCluster` applies the change at once if
[`enableRestartWhenConfigChange`](runtime_config_persistence.md#roll-out-changes-to-startup-configuration)
is set. For a `DorisDisaggregatedCluster`, set an annotation as for the
[port of the meta service](#change-the-port-of-the-meta-service).

The Service then has the port 9130 and no longer 9030, so switch the clients at the same
time. The FEs restart one after another. Until the last one has, the Service sends a
connection to the port that the FE behind it has, 9030 or 9130. As in every update of FE,
connections can fail while the master FE restarts.

### Change the port of the meta service

FE and the compute nodes of a `DorisDisaggregatedCluster` connect to the meta service
through its Service. To change its port from 5000 to 5100, set `brpc_listen_port = 5100` in
the `doris_cloud.conf` of the ConfigMap. If you have chosen the node port, also change the
`targetPort` of its entry in `portMaps`. The Operator does not watch this ConfigMap. It
applies the change when it next looks at the cluster. To do this at once, set any annotation
on the cluster resource:

```shell
kubectl annotate dorisdisaggregatedcluster <name> config-version=2 --overwrite
```

The Operator then restarts the Pods of the meta service one after another. The other Pods
keep running. If the meta service has only one Pod, writes fail until it is ready again.

The Service then has two ports: 5100, and 5000 with the name `former-brpc-port`. FE and the
compute nodes go on using 5000, also after a restart. A compute node only accepts the
address that it got first, so FE must not get another one. Both ports lead to the meta
service at 5100.

Operator 26.0.1 gave FE the new address and did not restart the meta service, and the
cluster stopped working. If this has happened to a cluster, upgrade the Operator, then
delete the Pods of the meta service, and after them those of the compute nodes.

If you [return to Operator 26.0.1](operator_rollback.md) while the Service has the port
`former-brpc-port`, change the port back to this one, here 5000, in the step that changes the
cluster resources. 26.0.1 removes the port that FE and the compute nodes use, and the cluster
would stop working in the same way.

## Doris data exchange

### Stream Load

[Stream Load](https://doris.apache.org/docs/4.x/data-operate/import/import-way/stream-load-manual/)
imports files or streams over HTTP. An FE normally redirects the request to
a BE. A client outside Kubernetes may be unable to resolve the BE's Pod name.
In that case, send the request directly to the BE Service, which routes it
to a BE Pod. Flink and Spark connectors can also use the BE Service for writes.

### ErrorURL

Stream Load and [Routine Load](https://doris.apache.org/docs/4.x/data-operate/import/import-way/routine-load-manual/)
can report a URL in the response or logs when a row fails to load. The
error log belongs to the BE that processed the request. A load-balanced
Service could send you to a different BE.

For example, suppose the returned `ErrorURL` or `tracking_url` is
`http://doriscluster-sample-be-2.doriscluster-sample-be-internal.doris.svc.cluster.local:8040/api/_load_error_log?file=__shard_1/error_log_insert_stmt_example`.
The first DNS label identifies the Pod, `doriscluster-sample-be-2`, in
namespace `doris`. Keep the full path and query string from your own URL
when replacing the host and port.

#### From inside the cluster

Use the Pod hostname directly. If it does not resolve, look up that Pod's
IP address and substitute it in the URL, keeping port `8040` in this example.

```sh
kubectl -n doris get pod doriscluster-sample-be-2 -o wide
```

#### From outside the cluster

For a one-time check, forward a local port to the specific Pod and use
`127.0.0.1:18040` in the URL. Stop the forwarding session after the check.

```sh
kubectl -n doris port-forward pod/doriscluster-sample-be-2 18040:8040
```

If you need a temporary NodePort or LoadBalancer Service, restrict access
to trusted clients. Save the following as `be-error-service.yaml`, replacing
the Pod name and web server port with the values from your URL. For a
load balancer, change `type` to `LoadBalancer` before applying the file.

```yaml
apiVersion: v1
kind: Service
metadata:
  name: doriscluster-detail-error
spec:
  type: NodePort
  selector:
    app.kubernetes.io/component: be
    statefulset.kubernetes.io/pod-name: doriscluster-sample-be-2
  ports:
    - name: webserver-port
      port: 8040
      targetPort: 8040
```

Create the Service in the BE Pod's namespace and check its address and port.

```sh
kubectl -n doris apply -f be-error-service.yaml
kubectl -n doris get service doriscluster-detail-error
```

- **NodePort** — If `PORT(S)` shows `8040:31201/TCP`, use a reachable node IP
  from `kubectl get nodes -o wide` and port `31201`, for example `10.16.10.8:31201`.
- **LoadBalancer** — Wait for `EXTERNAL-IP` to show an address or hostname.
  Use that address with the Service port, for example `lb.example.com:8040`.

Delete the temporary Service after reading the error log.

```sh
kubectl -n doris delete service doriscluster-detail-error
```

## Compute group Services in a disaggregated cluster

For a cluster named `demo` and a compute group named `cg1`, the StatefulSet
uses the headless Service `demo-cg1` for per-Pod DNS. Clients that need a
load-balanced endpoint use `demo-cg1-external`. The latter defaults to
ClusterIP. Configure it with `spec.computeGroups[].service`.

Before upgrading, check the generated names in the namespace. Each group
replaces underscores with hyphens in its Service names and uses the suffix
`-external` for client access. For example, `cg1` and `cg1_external` both
claim `demo-cg1-external`. A group named `cg1_external` on its own is fine.
Also avoid collisions with `demo-fe`, `demo-fe-internal` and `demo-ms`.

- The validating webhook rejects new conflicts. An existing conflict does
  not prevent unrelated edits, group reordering or a partial repair.
- With or without the webhook, preflight reports ambiguous names. The
  Operator reports `InvalidConfiguration` and pauses updates to the
  affected components. It leaves their Services and Pods in place. Other
  groups can still reconcile when their dependencies are ready. Cleanup
  waits for the conflict to be resolved.
- To resolve a conflict, remove one of the groups from the resource. The Operator
  deletes the Services of that group first, and then the other group gets the name.
  Migrate the workloads to a distinct group before you remove a group that has BEs.
  Changing a group ID can remove the old group and its storage.
- `cg-1` and `cg_1` are [the same group](scale_up_down.md#spelling-of-a-compute-group-id),
  so removing one of them removes no BE. Keep the ID that the message names as the
  one of the running StatefulSet.

When upgrading from a single-Service release, plan a client cutover. The
Operator checks the access Service before replacing the old ClusterIP
Service. A fixed NodePort must be released before it can be reassigned.
Allow for a gap during that transfer and for cloud load balancer provisioning.
For continuous access use a separate temporary endpoint with a distinct name.
