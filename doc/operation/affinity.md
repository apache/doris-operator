# Scheduling Doris Pods

[Upgrade the CRDs and Operator](../../helm-charts/doris-operator/README.md) before enabling the field. Helm does not upgrade previously installed CRDs.

A component can reference an existing Kubernetes [PriorityClass](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-priority-preemption/) by name.
For example, to give recovering FE Pods precedence over queued batch work, add these fields to a DorisCluster whose administrator has defined both classes.

```yaml
spec:
  feSpec:
    priorityClassName: database-control
  cnSpec:
    priorityClassName: batch
```

DorisCluster also accepts the field under beSpec and brokerSpec. For DorisDisaggregatedCluster, use metaService, feSpec or individual computeGroups.
In the disaggregated Helm chart use msSpec, feSpec and computeSpec, with computeGroupOverrides for individual groups.
Set priorityClassName to an empty string in a group override to clear an inherited class.
Omitted or empty names use the Kubernetes default. A missing class prevents new Pods from being admitted.
Check the name before changing a running component, since the change updates its Pod template and takes effect when Pods are replaced.

Use nodeSelector, affinity and tolerations to control placement. Priority orders pending Pods but cannot bypass hard constraints, volume topology or resource requests.
Spread voting FE replicas across failure domains and reserve enough capacity to recover quorum.
Prefer a non-preempting class (preemptionPolicy set to Never) when only queue order matters.
A preempting class can evict lower-priority workloads, including other Doris components. Avoid system-reserved classes.

Priority applies to component Pods. Temporary image-identity probes and CLI preflight Pods keep the namespace's normal scheduling policy. Leave at least 10m CPU and 16Mi memory available on an eligible node for the identity probe when the image UID or GID needs discovery.

The Operator dry-runs Pod admission when a nonempty class changes. If admission rejects the new class, correct or remove the field. During a disaggregated FE rollout, keep the class available until replacements are Ready. If a class disappears before a selected Pod can be recreated, restore the class or correct the field to let that ordinal rejoin.

## Default placement

Each component has one switch, `enableDefaultAffinity`. It defaults to
`true`. The Operator adds a soft Pod anti-affinity preference with weight 20
across hosts (`kubernetes.io/hostname`). It preserves all user-supplied
`affinity` rules.

| Workload | Pods matched by the built-in preference |
| --- | --- |
| DorisCluster FE, BE, CN or Broker | The same component in the same cluster, identified by the StatefulSet owner and component labels |
| Disaggregated compute group | The same cluster and compute group ID |
| Disaggregated FE or MetaService | Pods carrying the same disaggregated cluster name |

Set `enableDefaultAffinity: false` on a component to use only its own
`affinity` rules. With no user rules this leaves scheduling to Kubernetes.
An empty `affinity: {}` by itself keeps the built-in preference. Soft
preferences cannot guarantee separate hosts. Use required anti-affinity
when separation is mandatory and capacity permits it.

For example, to leave BE placement to Kubernetes without changing FE placement,
use this fragment of a DorisCluster spec.

```yaml
spec:
  beSpec:
    enableDefaultAffinity: false
```

For DorisCluster, the field is available under `feSpec`, `beSpec`, `cnSpec`
and `brokerSpec`. The doris chart uses the same component keys at the top
level. For DorisDisaggregatedCluster configure `metaService`, `feSpec` or each
entry in `computeGroups`. Its chart uses `msSpec`, `feSpec`, `computeSpec`
and `computeGroupOverrides.<name>`. A group can override either boolean value.

## Migrating cross-component preferences

**Breaking change.** This release removes `beSpec.enableFeAffinity` and
`brokerSpec.kickOffAffinityBe` from DorisCluster v1. Complete the following
steps **before updating either the CRD or the Operator**. Installing the new
controller first can remove the preferences from running workloads. Installing
the CRD first can hide the old fields, and even a status update can then
persist that loss. Strict validation rejects old manifests.

### Check CRD ownership before migration

Use the target release bundle for these checks. Helm installs CRDs but leaves
existing definitions in place on upgrades. Even a cluster without any
DorisCluster objects can hit a conflict on `.spec.versions`.

```sh
kubectl config current-context
bundle=config/crd/bases/crds.yaml
kubectl get -f "$bundle" --ignore-not-found --show-managed-fields -o yaml
kubectl apply --server-side --dry-run=server -f "$bundle"
```

If the dry run reports a conflict, stop before changing workloads. Check
the `metadata.managedFields` entry for `f:spec/f:versions` on each affected
CRD. Helm 3 can own this field through `Update` and Helm 4 through `Apply`.
Setting the manager name to `helm` alone cannot resolve both cases.

Coordinate with the current owner. If a cluster administrator intends to
take over the conflicting fields, back up the definitions and review each
affected file separately. For example, review the DorisCluster schema with
the following read-only commands.

```sh
crd=config/crd/bases/doris.selectdb.com_dorisclusters.yaml
kubectl apply --server-side --force-conflicts --dry-run=server -f "$crd"
kubectl diff --server-side --force-conflicts -f "$crd"
```

A diff exit code of 1 means there are differences. Stop on errors, unexpected
owners or unaccounted local changes. If the disaggregated CRD also conflicts,
repeat the review with
`config/crd/bases/disaggregated.cluster.doris.com_dorisdisaggregatedclusters.yaml`.
Finish **all** reviews before migration. Dry runs do not lock the resources
against concurrent edits.

### Check and back up

Run the read-only tool in the release source tree with Python 3 and kubectl
pointing at the intended context. It reads the CRD and, if the old fields
exist in its schema, lists DorisClusters across **all** namespaces. A CRD
upgrade affects the whole Kubernetes cluster even with a namespaced Operator.

```sh
python3 tools/affinity-migrate.py
```

The check exits nonzero for an affected object or a failed check.
`make install` and `make deploy` run it before applying the CRDs. Direct
kubectl and Helm operations bypass the check. Run it explicitly before those
upgrades. If the schema has already lost the fields, the live API alone cannot
confirm migration. Check your saved manifests and backups.

If objects are listed, pause competing edits and GitOps reconciliation.
Choose a **new** backup directory outside the repository. It can contain
credentials from the CR.

Check for custom Pod labels with `kubectl get pods -A -l kubernetes.io/hostname=fe`.
Normally the old controller can reconcile the migration. If this selector
matches Pods in the affected namespace, removing `enableFeAffinity: true`
can activate its old weight-80 penalty and outweigh the new preference.
In that case, pause the old controller before patching and start the new
one only after migrating the resources and updating the CRDs. Schedule
the resulting rollout and verify placement before resuming other changes.

```sh
python3 tools/affinity-migrate.py --plan "$HOME/doris-affinity-backup"
```

For each affected object the tool saves `original.json`, `migrate.json` and
`rollback.json` under `<directory>/<namespace>/<name>/`. It never writes to
Kubernetes. A true value becomes a native preference scoped to the target
component in this cluster. False values are removed. Existing user terms are
preserved. The tool skips an identical preference already present.

### Migrate before upgrading

Update the source manifests too, including explicit false values. For GitOps,
apply the equivalent changes through your source of truth. For direct kubectl
management, review and apply one generated JSON patch per cluster. The patch
checks the object's UID and generation. Regenerate the plan if the spec changed.

```sh
ns=analytics
name=east
dir="$HOME/doris-affinity-backup/$ns/$name"
kubectl -n "$ns" patch dorisclusters.doris.selectdb.com "$name" --type=json \
  --patch-file "$dir/migrate.json" --dry-run=server -o name
kubectl -n "$ns" patch dorisclusters.doris.selectdb.com "$name" --type=json \
  --patch-file "$dir/migrate.json"
```

Converting a preference can roll BE or Broker Pods. Schedule a maintenance
window. If the old controller is running, wait for each affected StatefulSet
to finish updating and verify Doris health. Check that GitOps cannot
reintroduce the old keys. Rerun `python3 tools/affinity-migrate.py` while
the old schema is still installed. Stop if the check fails.

### Apply the reviewed CRDs

Skip the next command if the original dry run succeeded. **Only after
migration**, an authorized administrator can transfer ownership for each
individually reviewed CRD. Recheck the diff if anything changed. This
command takes over **all** conflicting fields in the selected file. Never
run it against the entire bundle.

```sh
# Set crd to the single file approved in the ownership check above.
kubectl apply --server-side --force-conflicts -f "$crd"
```

Run `make install` to repeat the bundle preflight and migration check, then
apply the CRDs. For direct kubectl installs, run the equivalent steps.

```sh
kubectl apply --server-side --dry-run=server -f "$bundle" &&
  python3 tools/affinity-migrate.py &&
  kubectl apply --server-side -f "$bundle"
```

Verify both schemas before upgrading the Operator. Set `enableDefaultAffinity`
only after the new CRDs and controller are installed. The charts omit the
field unless configured.

### Placement after migration

For example, the two old switches set to true in cluster `east` become the
following rules. Merge the terms into any existing `podAffinity` lists.

```yaml
spec:
  beSpec:
    affinity:
      podAffinity:
        preferredDuringSchedulingIgnoredDuringExecution:
          - weight: 15
            podAffinityTerm:
              topologyKey: kubernetes.io/hostname
              labelSelector:
                matchLabels:
                  app.doris.ownerreference/name: east-fe
                  app.kubernetes.io/component: fe
  brokerSpec:
    affinity:
      podAffinity:
        preferredDuringSchedulingIgnoredDuringExecution:
          - weight: 20
            podAffinityTerm:
              topologyKey: kubernetes.io/hostname
              labelSelector:
                matchLabels:
                  app.doris.ownerreference/name: east-be
                  app.kubernetes.io/component: be
```

These examples match only the intended cluster. Default BE placement has
no preference for or against FE. The previous weight-80 rule looked for
`kubernetes.io/hostname=fe` on Pods and did not match standard FE Pods.

An otherwise unchanged workload keeps its existing spread selector and any
old default BE term during an Operator upgrade or replica-only change. A
planned template edit such as an image update retires those defaults. Setting
`enableDefaultAffinity: false` removes generated preferences immediately from
the desired template. A template change may roll Pods. Existing Pods can
still influence the scheduler until replaced. The Operator marks adopted
templates on StatefulSet metadata with `doris.apache.org/affinity-policy-version`.
The marker identifies the preferred anti-affinity terms that the Operator
observed. If an older controller changes those terms on rollback, the next
upgrade rechecks the live template. Do not edit the marker manually.

### Rollback

Restoring just the previous CRD cannot recover pruned values. Keep the
original objects and versioned deployment manifests until rollback is no
longer needed. Reverting to the previous default preferences can cause
another rollout, including on clusters that did not use the old fields.

1. Pause GitOps and stop the new controller. Restore the previous CRDs with
   the matching release manifests. Account for other fields that the old
   schema cannot store, including `enableDefaultAffinity: false`.
2. If the migrated native preferences are still desired, they can stay in
   place. To restore old switches, restore the old source manifests or apply
   the saved rollback patch with the old CRD in place, using the same
   `ns`, `name` and `dir` as above.

   ```sh
   kubectl -n "$ns" patch dorisclusters.doris.selectdb.com "$name" --type=json \
     --patch-file "$dir/rollback.json" --dry-run=server -o name
   kubectl -n "$ns" patch dorisclusters.doris.selectdb.com "$name" --type=json \
     --patch-file "$dir/rollback.json"
   ```

   The patch refuses a replacement object or changed component spec. If it
   fails, compare the live object to `original.json` and merge the settings
   manually. Do not replace the entire CR from backup.
3. Verify the saved preferences, start the old controller, and check the
   resulting revisions, Pod readiness and Doris health before resuming GitOps.
