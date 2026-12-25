# Run custom init containers

Upgrade the Operator and install both matching CRDs before using these fields.
Older CRDs can discard fields they do not recognize. Leaving the fields unset
preserves the previous Pod template.

| Field | Purpose |
| --- | --- |
| `extraVolumes` | Declare named volumes. Each entry takes exactly one of `secret`, `configMap` or `emptyDir`. Secret and ConfigMap references use the Pod's namespace. |
| `initContainers` | Run ordinary Kubernetes init containers in list order after the Operator's initialization steps. Each container declares its own `volumeMounts`. |
| `extraVolumeMounts` | Mount selected extra volumes in the main Doris container. |

For a `DorisCluster`, set these fields on `spec.feSpec`, `spec.beSpec`,
`spec.cnSpec` or `spec.brokerSpec`. For a `DorisDisaggregatedCluster`,
use `spec.feSpec`, `spec.metaService` or an entry in `spec.computeGroups`.

In Helm, use the same keys under the component's values. In
`doris-disaggregated`, `msSpec` maps to `spec.metaService` and `computeSpec`
provides the defaults for each compute group. Use
`computeGroupOverrides.<name>` to replace an entire list for just that group.
An omitted list is inherited. Set all three lists to `[]` to clear them together.

## Configure the privileged system initializer

Use `systemInitialization` only for a trusted system command. It creates a
privileged container named `init`. Its `requests` and `limits` are siblings of
`command` and `args`. These settings apply only to this container. For ordinary
initializers, use `initContainers[].resources`.

Both charts accept the following values. For a direct cluster manifest, place
`feSpec` under `spec`.

```yaml
feSpec:
  systemInitialization:
    initImage: busybox:1.36
    command: ["/bin/sh", "-c"]
    args: ["cat /proc/sys/vm/max_map_count"]
    requests: {cpu: 100m, memory: 64Mi}
    limits: {cpu: 500m, memory: 128Mi}
```

In the disaggregated chart a compute group inherits the entire object from
`computeSpec`. Set `computeGroupOverrides.<name>.systemInitialization` to
replace it in full, or use `{}` to omit it for that group.

Before upgrading, review saved values with `helm template`. Earlier charts
ignored some or all of this field and could collapse multiple command arguments
into one. Previously ignored commands may now run with privileges when Pods
are replaced. Remove unused settings before upgrading.

## Trust a private MinIO CA on the FE

Create a Secret named `minio-ca-v1` with the trusted issuer certificate in
`ca.crt`. Only the public CA certificate is needed. Choose a JDK image whose
default trust roots and store format match the FE runtime. The example assumes
a JDK with the standard `cacerts` password and a writable `emptyDir`. Use a
pinned image in production.

Add this to the values file for either chart. For a direct cluster manifest,
nest `feSpec` under `spec` and rename `env` to `envVars`. Merge the JVM option
with any existing `JAVA_TOOL_OPTIONS`.

```yaml
feSpec:
  extraVolumes:
    - name: minio-ca
      secret:
        secretName: minio-ca-v1
    - name: trust
      emptyDir: {}
  initContainers:
    - name: prepare-truststore
      image: eclipse-temurin:17-jdk
      command: ["/bin/sh", "-ec"]
      args:
        - |
          cp "$JAVA_HOME/lib/security/cacerts" /work/cacerts
          chmod u+w /work/cacerts
          keytool -importcert -noprompt -alias minio-ca \
            -file /input/ca.crt -keystore /work/cacerts -storepass changeit
          chmod 0644 /work/cacerts
      volumeMounts:
        - {name: minio-ca, mountPath: /input, readOnly: true}
        - {name: trust, mountPath: /work}
  extraVolumeMounts:
    - {name: trust, mountPath: /opt/trust, readOnly: true}
  env:
    - name: JAVA_TOOL_OPTIONS
      value: "-Djavax.net.ssl.trustStore=/opt/trust/cacerts"
```

The initializer builds a fresh copy of the JDK truststore on each Pod creation.
Only the output volume is mounted in the FE. The truststore survives a restart
of the main container and is rebuilt when the Pod is replaced. To rotate the CA,
create a versioned Secret and change the reference. Updating Secret contents
alone does not rerun a completed initializer.

This example covers the FE's Java client. Check the native object storage
clients on compute groups and the Recycler separately. When they need a private
CA, mount a PEM bundle through `extraVolumes` and `extraVolumeMounts` and set
`ca_cert_file_paths` in `be.conf` and the Recycler's `doris_cloud.conf` to the
bundle path. Include the other roots those clients require. Test Vault creation,
data reads and writes, and background cleanup.

## Validation and operation

- Use distinct names. Both kinds of mount can reference only `extraVolumes`.
  The Operator does not copy its own volume mounts into user initializers.
  Main-container mounts must avoid existing mounts, configuration and data paths,
  including parent directories that would hide them. Use absolute, clean paths.
- User initializers must run to completion. The Operator disables privilege
  escalation and drops all capabilities. Privileged mode, additional capabilities,
  restartable sidecars, lifecycle hooks, probes, block devices and mount propagation
  are unsupported. Set a compatible user and group for the image and shared files.
  Kubernetes Pod security settings and admission rules still apply.
- `systemInitialization` still runs its command as a privileged init container.
  Without `initImage` it uses the component image. Components of an earlier release
  [move to it with their next image change](../non-root-k8s-preflight.md#choose-how-to-prepare-be-nodes).
- Custom initializers follow the built-in steps, including any runtime
  configuration or workload group setup. Include CPU and memory requests and
  limits when required by quotas or the Pod's QoS class.
- A change to the Pod template can roll Pods. Invalid declarations are rejected
  by the validation webhook when enabled or reported through the cluster's
  `InvalidConfiguration` condition reason during rendering. Check Pod events
  for missing sources and use `kubectl logs <pod> -c prepare-truststore` for
  an initializer failure. Preflight checks the template without running user
  initialization commands in its probe Pods.
