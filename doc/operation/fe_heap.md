# FE heap defaults in containers

For newly created DorisCluster and DorisDisaggregatedCluster resources, the
operator adapts image-provided FE JVM defaults when `limits.memory` is set:

| Configuration entry | Heap defaults |
| --- | --- |
| `JAVA_OPTS` (JDK 8) | `-Xms` and `-Xmx` both set to 80% of the limit, rounded down to MiB |
| `JAVA_OPTS_FOR_JDK_17` | `-XX:InitialRAMPercentage=80 -XX:MaxRAMPercentage=80` |

The fixed image `-Xms` and `-Xmx` values are removed before adding these defaults.
Other image JVM options, including GC, logging and module access, are retained.
The JDK 17 calculation requires the image JVM to recognize the container memory
limit correctly. Verify the effective heap on your supported image/cgroup
combination. The 80% heap budget leaves roughly 20% of the limit for other
container memory usage.

For example, FE with a limit of 8Gi has a heap of about 6.4 GiB, and not the
8 GiB that the image sets. To give it 8 GiB, set `heapMemory: 8Gi` with a higher
limit, such as 10Gi, as the next section shows.

No adaptation is performed without a memory limit. `requests.memory` is not a
heap budget. BE JVM settings are independent.

## Choose a fixed FE heap

Upgrade both the CRD for your cluster type and the Operator before setting
`spec.feSpec.heapMemory`. This optional Kubernetes quantity sets both `-Xms`
and `-Xmx` on JDK 8 and 17. For example, to reserve 4 GiB for the Java heap in
an 8 GiB container, use this fragment in either cluster resource.

```yaml
spec:
  feSpec:
    limits:
      memory: 8Gi
    heapMemory: 4Gi
```

Specify a positive whole number of MiB strictly below `limits.memory`. Leave
room for native allocations, thread stacks and other non-heap memory.

The Operator replaces only the heap flags in `JAVA_OPTS` and
`JAVA_OPTS_FOR_JDK_17`. It keeps the other JVM options of your `fe.conf`, or
those of the image if your `fe.conf` leaves the entry out. `heapMemory` wins over
a heap size in `fe.conf`. The Operator cannot change a heap in an environment
variable, so remove `JAVA_OPTS` and `JAVA_OPTS_FOR_JDK_17` from `envVars` first.

Such a variable, a missing limit or an unsupported installation path block the
change. The condition of the cluster says why, and the running FEs keep their
heap, also when they restart. If FE does not start, see the log of its `fe`
container.

Setting `heapMemory` opts in to this fixed size even on a `legacy` cluster.
Changing or clearing it can roll FE Pods. Clearing it restores the recorded
policy. The Operator leaves the policy annotation unchanged.

### Helm values

Both charts take `feSpec.heapMemory`. In the `doris` chart use
`feSpec.resource.limits.memory` for the container limit. In
`doris-disaggregated` use `feSpec.resources.limits.memory`. The chart
renders the limit as `spec.feSpec.limits.memory` in either case.

The disaggregated chart always sets `JAVA_OPTS_FOR_JDK_17` in `fe.conf`. With a
memory limit, the entry has the 80% settings above. Without a limit, it has the
previous 8192 MiB. Upgrading this chart can therefore change the heap on the next
FE start even for a legacy cluster. Plan the change during a maintenance window
and check the effective JVM flags. With `heapMemory`, the Operator replaces the
heap in this entry. [Operator 26.0.1](operator_rollback.md#what-is-different-with-2601)
ignores the field.

## User configuration

With `heapMemory` omitted, each explicit JVM entry in a user `fe.conf` takes precedence as a whole. For
example, setting `JAVA_OPTS_FOR_JDK_17` preserves that exact value, whether it
uses fixed or percentage heap sizes. The operator does not merge defaults into
that entry or override it even if it equals an old image default. An omitted
entry is populated from the corresponding image default, if the image has it.
ConfigMaps and image files are never edited.

FE then reads a copy of `fe.conf`, which its container prepares at each start. If
FE cannot start because of a wrong setting, correct the ConfigMap. The container
reads it when it starts again, and you do not have to delete the Pod. The copy is
in the standard `/etc/doris` configuration directory (or a literal
`CONFIGMAP_MOUNT_PATH`), a read-only `emptyDir` in memory with links to your other
files, which are mounted below `/var/lib/doris/config-source`. Direct mounts over
the FE home/conf directory and custom
`DORIS_HOME`/`DORIS_ROOT` environments remain user-managed. Explicit JVM
environment entries are also left alone; whether the image startup script
honors them is unchanged. Prefer `fe.conf` for overrides.

The preparation runs before optional runtime configuration persistence. It does
not require that feature or a PVC, and preserves its configuration changes.

## Existing clusters and operator upgrades

Before creating workloads or initializing status, the operator saves a decision
in the CR annotation `doris.apache.org/fe-heap-policy`:

- `auto`: adapt default heaps when a memory limit is configured.
- `legacy`: retain the previous behavior and Pod template for this feature.

A CR with existing status or an owned StatefulSet defaults to `legacy`, including
StatefulSets with older non-controller owner references. New CRs default to
`auto`. The annotation survives operator restarts, scaling and StatefulSet
recreation. Do not remove it to change policies. If it gets lost, for example
through `kubectl replace` or because the CR is created again over its former
StatefulSets, a cluster whose FE already has an automatic heap returns to `auto`.

To opt an existing cluster in during a planned FE update:

```sh
kubectl annotate dcr <name> -n <namespace> doris.apache.org/fe-heap-policy=auto --overwrite
# For disaggregated clusters, use ddc instead of dcr.
```

This changes the desired FE Pod template and uses the existing update workflow.
Explicit user JVM entries still take precedence. Set the annotation to `legacy`
on a new CR to opt out. Changing an already active cluster back to `legacy` also
changes its template and restores image defaults for entries not supplied by the
user; plan this as an FE configuration update.

For verification, inspect `fe.conf` inside the running FE and the JVM effective
flags (`jcmd <pid> VM.flags` where available). For an 8Gi limit, JDK 8 should use
`-Xms6553m -Xmx6553m`; JDK 17 should have initial and maximum heaps around 6.4Gi,
subject to JVM alignment/ergonomics. Include a real startup check on both JDKs,
custom fixed/percentage settings, and an upgrade check that existing FE Pod
UIDs and templates remain unchanged until explicitly enabled.
