# Debug `CrashLoopBackOff`

If a Doris container keeps restarting, check its events and the logs from
the previous attempt. Set `namespace` and `pod_name` to the affected Pod's
namespace and name.

```sh
kubectl -n "$namespace" describe pod "$pod_name"
kubectl -n "$namespace" logs "$pod_name" --previous
```

## Start in debug mode

If you need a shell to diagnose the failure, annotate the affected Pod.
This requires an image whose entrypoint runs `doris-debug`.

```sh
kubectl -n "$namespace" annotate pod "$pod_name" selectdb.com.doris/runmode=debug
```

On the next container start, the debug helper keeps the container running
in place of the Doris process. A running Pod in this mode does not mean
that Doris is serving requests. Open a shell in the container.

```sh
kubectl -n "$namespace" exec -it "$pod_name" -- bash
```

Inspect the component's logs and configuration. To reproduce startup
manually, check the port reported by the debug helper and choose a different
port for the test process. The [helper in this repository](../../cmd/doris-debug/main.go)
listens on the FE `query_port` or BE `heartbeat_service_port`.
If your image's helper uses the HTTP port, adjust `http_port` for FE or
`webserver_port` for BE in the test configuration.
Use the component's startup script, such as `/opt/apache-doris/fe/bin/start_fe.sh`
or `/opt/apache-doris/be/bin/start_be.sh`.

## Exit debug mode

Apply the fix to the cluster configuration so it survives Pod replacement.
Check that the Pod's data is safe to replace. Deleting a Pod loses its
`emptyDir` data. Delete only the annotated Pod so the StatefulSet recreates
it without the debug annotation.

```sh
kubectl -n "$namespace" delete pod "$pod_name"
kubectl -n "$namespace" get pod "$pod_name" -w
```

Once the replacement is ready, [verify membership in Doris](doris_usage.md#verify-membership).
