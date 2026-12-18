# Move a DorisCluster to doris.apache.org/v1

The integrated Operator now watches `doris.apache.org/v1`. An existing
`doris.selectdb.com/v1` cluster requires an explicit handoff. A new group
gives each object a new UID even when its namespace and name are unchanged.
The disaggregated cluster API is unchanged. New installations use the current
CRDs directly.

**Never delete the old CRD to start a migration.** Kubernetes deletes its
instances and may garbage collect their dependents. Do not uninstall the
old Helm release or let GitOps prune it. Pin the old Operator version while
preparing. Use fully qualified resource names while both CRDs exist.

## Before the maintenance window

1. Rehearse on a copy of your cluster. Back up data, both sets of manifests,
   Helm values, and the old objects including status and owner references.
   Protect the backups as credentials. Check your ability to restore them.
   Record Pod and PVC UIDs, PV bindings, endpoints, images, replica counts
   and database health. Avoid changing database versions or init images
   during this operation.
2. Inventory **all namespaces in the Operator's scope**. Finish scaling,
   rollouts, decommissioning and storage migrations. Disable CN autoscaling
   and retire any HPA after preserving the desired replica count. Resolve
   pending conditions and UID-bound runtime configuration approvals first.
   Do not remove an active migration marker or finalizer to bypass a check.
3. Stop all writers including automated upgrade jobs and GitOps sync and
   prune. If Helm manages a cluster CR, save `helm.sh/resource-policy: keep`
   in the **old release manifest** before upgrading, and check it with
   `helm get manifest`. A live annotation alone is insufficient. Check that
   the new chart will adopt the new CR and that no deployment tool will
   remove the old one. Pause if this cannot be guaranteed.
4. Review admission webhooks. Do not install a new fail-closed registration
   pointing to a stopped Operator. Schedule maintenance for every cluster
   managed by this Deployment. Database Pods can keep serving, but the
   Operator will not manage failures during the window.
5. Use a trusted maintenance identity with permission to read the Deployment,
   Pods and old CR, create and update new CRs and their status, and list and
   patch the direct dependents below. The Operator itself only receives list
   access to the old group for its startup check. Kubernetes RBAC authorizes
   a list of entire resources even when the client requests metadata only.

## Stop, plan and transfer

Use the new release's `dorisctl` and CRD bundle. The example assumes one
Deployment called `doris-operator` in namespace `doris` managing a cluster
called `warehouse` in namespace `analytics`. Record the previous replica count.

```sh
kubectl get dorisclusters.doris.selectdb.com -A
kubectl -n doris get deployment doris-operator
kubectl -n doris scale deployment doris-operator --replicas=0
kubectl apply --server-side -f config/crd/bases/crds.yaml
kubectl wait --for=condition=Established --timeout=60s crd/dorisclusters.doris.apache.org

umask 077
dorisctl migrate-api plan --namespace analytics --name warehouse \
  --operator-namespace doris --operator doris-operator --plan warehouse.json
```

Wait for the old Operator Pods to exit. The command checks the named
Deployment. You must also stop any other controllers that manage the same
objects. Planning makes a server-side dry-run request. It rejects changes
to the spec, an existing target, unstable workloads, conflicting owners,
and deleting or externally owned clusters. The plan records the context,
server, UIDs and resource versions. Keep it private and writable. Never
edit a plan, reuse it in another cluster, or run two writers concurrently.

Inspect each plan before applying. The tool checks StatefulSets, Services,
ConfigMaps, Secrets, PVCs, Pods and HPAs. It only moves direct references
to the exact old UID and matching PVC creation markers. It refuses active
HPAs. A StatefulSet's Pods and claim bindings are left intact. Inventory
custom integrations and any other resource types separately. No automatic
transfer is attempted for them.

```sh
dorisctl migrate-api apply --plan warehouse.json
dorisctl migrate-api verify --plan warehouse.json
```

The new CR retains the spec, labels and component status. The migration
drops the old last-applied configuration, the temporary Helm protection
annotation and generation-specific conditions. It records the old UID and
resource version on the new object. Keep these markers intact while the
old CR exists. The CLI journals each metadata patch. If interrupted,
keep all controllers stopped, inspect both CRs and repeat the same command
with the same plan. A conflict requires inspection. Do not force adoption.

Repeat for every cluster in scope. The new Operator refuses to start if
any old CR lacks a completed handoff. A pending or reverted destination
is excluded from reconciliation.

## Verify and resume

Check that the expected owner references now use `doris.apache.org/v1`
and the new UID. Compare the previous and proposed StatefulSet templates,
selectors, images and storage. Stop on any unexpected difference. Install
the current RBAC, Operator and matching webhook configuration using the
original namespace and release identity. Restore the original replica
count. Check reconciliation, database membership, reads and writes,
Pod UIDs, storage bindings and Services. Update external clients and
declarative manifests before resuming automation.

## Rollback and cleanup

Before allowing writes to the new configuration, you can reverse the
handoff while the original Deployment is stopped and the old objects
and dependent versions still match.

```sh
dorisctl migrate-api rollback --plan warehouse.json
dorisctl migrate-api verify --plan warehouse.json
```

Rollback reverses the metadata patches and marks the destination as
rolled back. It does not delete either object. Verify all dependents
before restoring the previous Operator, RBAC and declarative configuration.
After the new controller has changed workloads or the old object has
changed, automatic rollback may be refused. Review the differences and
recover under operator supervision. The plan is not a database backup.

Keep the old CR frozen during the rollback window. After acceptance,
audit the entire cluster for old references and clients. Arrange separate
review for retiring the old CRs and finally the empty old CRD. Never
delete a CR that still owns workloads. The migration commands do not
delete resources.
