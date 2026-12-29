# FQDN mode

A Doris node identifies itself to FE either by its hostname (FQDN mode) or by
its IP (IP mode). On Kubernetes a Pod gets a new IP when it is recreated, and a
node in IP mode then no longer matches the address the cluster registered for
it: FE exits with `current node ... is not added to the cluster`, and BE, CN and
Broker Pods no longer match their registered addresses. So Kubernetes
deployments support only FQDN mode.

## What the Operator requires

FE starts in FQDN mode unless a `fe.conf` from a ConfigMap says otherwise, and the
BE, CN and Broker images register their Pods by hostname unless the environment
variable `HOST_TYPE` is `IP`. For a new DorisCluster or DorisDisaggregatedCluster:

- A `fe.conf` in an FE ConfigMap must set `enable_fqdn_mode = true`. FE images
  before 4.1.6 use that file as is, so leaving the key out starts FE in IP mode.
- The `envVars` of BE, CN and Broker in a DorisCluster must not set `HOST_TYPE=IP`.
  Compute groups of a DorisDisaggregatedCluster always register by hostname.

A component that breaks these rules is blocked. The Operator does not create or
update its StatefulSet, records a Warning event with reason `FQDNModeRequired`,
and sets the `Reconciled` condition to `False` with the same reason and a
message that says what to change. The other components are reconciled as usual.
For example:

```shell
kubectl -n doris get dcr doriscluster-sample -o jsonpath='{.status.conditions[?(@.type=="Reconciled")].message}'
```

A cluster is new when it has neither an FE StatefulSet nor an FE PVC. A cluster
that is created again over the PVCs of an earlier one is not new.

The Operator checks these settings whenever it reconciles the cluster, for
example after a change of the DorisCluster. A change of the content of a
ConfigMap triggers a reconcile only when `enableRestartWhenConfigChange` is set.

The same rules keep a running cluster in FQDN mode from switching to IP mode,
for example when an FE ConfigMap without `enable_fqdn_mode = true` is attached,
or `HOST_TYPE=IP` is added to BE. An FE that starts in IP mode in such a cluster
cannot find itself among the frontends, which are registered by hostname. In a
DorisDisaggregatedCluster that exists already, the Operator only checks a `fe.conf`
that sets `enable_fqdn_mode = false`.

## Clusters that run in IP mode

Some clusters already run in IP mode: they have static Pod IPs, as earlier
documentation described, or their `fe.conf` leaves out `enable_fqdn_mode`. The
Operator manages them as before and does not restart them.

An FE that starts in another mode than the one in which it is registered cannot
join. When the `fe.conf` of FE does not set `enable_fqdn_mode = true`, or when it sets
`true` while the FE Pods run in IP mode, the Operator therefore runs `SHOW FRONTENDS`
through the FE Service to see how the frontends are registered:

| Frontends are registered by | `fe.conf` of FE | Result |
| --- | --- | --- |
| Pod IP | `enable_fqdn_mode = false`, or no `enable_fqdn_mode` | Reconciled, with Warning event `IPModeDeprecated` |
| Pod IP | `enable_fqdn_mode = true` | Blocked (`AddressModeMismatch`) |
| Hostname | `enable_fqdn_mode = false`, or no `enable_fqdn_mode` | Blocked (`FQDNModeRequired`) |
| Hostname | `enable_fqdn_mode = true` | Reconciled |

If FE does not answer or rejects the management login, the Operator cannot see this:

| FE Pods | `fe.conf` of FE | Result |
| --- | --- | --- |
| Any | `enable_fqdn_mode = false` | Reconciled, with Warning event `IPModeDeprecated` |
| Run in IP mode | No `enable_fqdn_mode` | Reconciled, with Warning event `IPModeDeprecated` |
| Run in FQDN mode, were created by a release before 26.0.0, or only their PVCs are left | No `enable_fqdn_mode` | Blocked (`FQDNModeRequired`) |
| Run in IP mode | `enable_fqdn_mode = true` | Blocked (`AddressModeMismatch`), unless FE keeps failing in IP mode |

If the Operator blocks FE, set the mode that the cluster has used so far: `false` if
`Host` in `SHOW FRONTENDS` is an IP, and `true` if it is a hostname. The Operator then
continues by itself.

BE, CN and Broker may set `HOST_TYPE=IP` only when FE passes this check. A
component whose frontends are outside the cluster (`feAddress`) is not checked,
because it must use their mode.

Set `enable_fqdn_mode = false` explicitly in the `fe.conf` of such a cluster.
Newer FE images start in FQDN mode when `fe.conf` leaves the key out, so an FE of
an IP mode cluster would not start after an image upgrade. The explicit value
also lets the Operator manage the cluster while it cannot read how the
frontends are registered.

IP mode is deprecated. Migrate these clusters to FQDN mode as described in
[Migrate to FQDN mode](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/migrate-to-fqdn).
Setting `enable_fqdn_mode = true` alone does not migrate a cluster.
