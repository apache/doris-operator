# Operator permissions and optional admission validation

The installer creates the ServiceAccount and binds the permissions needed to
reconcile Doris clusters and elect a leader. Keep those bindings in place.
The running Operator has no rule to manage RoleBindings, ClusterRoleBindings,
ServiceAccounts or admission configurations. It can still read Secrets in
its watch scope. Use `config/operator/operator-sign-ns.yaml` to limit that
scope to one namespace. An administrator still installs the cluster-wide CRDs.

The default manifests and chart require no admission service, certificate
or webhook configuration. Existing CRD and reconciliation checks still run.
Admission validation can reject some mistakes earlier, before a CR is stored.

## Upgrade an existing installation

Use the image and manifests from the same version. The following steps apply
to versions that include this change. Older releases such as 26.0.1 still
ship the previous permissions. To go back to 26.0.1, see
[Return to Operator 26.0.1](operator_rollback.md).

- **Helm** removes the previous release's unused Service and certificate
  Secret on upgrade. If you customized those objects, migrate their consumers
  first. Use a separate TLS Secret for the optional validator.
- **Standalone YAML** updates the role and Deployment on apply. Objects
  omitted from the new files survive a normal `kubectl apply`. After rollout,
  check for unused objects from the previous installation.
- **Custom installations with validation enabled** should first provision
  the TLS pair and CA below and update their deployment and webhook together.
  Setting only `ENABLE_WEBHOOK=true` without `WEBHOOK_CERT_DIR` selects the
  legacy self-managed certificate code for existing custom deployments.
  That code requires its old, separately granted permissions. The new base
  roles do not grant them.

For a standalone installation with validation **disabled**, inspect the old
objects as the installer. Substitute the actual Operator namespace.

```sh
ns=doris
kubectl -n "$ns" rollout status deployment/doris-operator
kubectl -n "$ns" get deployment doris-operator -o yaml
kubectl get mutatingwebhookconfiguration doris-operator-mutate-webhook -o yaml --ignore-not-found
kubectl get validatingwebhookconfiguration doris-operator-validate-webhook -o yaml --ignore-not-found
kubectl -n "$ns" get service doris-operator-service -o yaml --ignore-not-found
kubectl -n "$ns" describe secret doris-operator-secret-cert
```

Check **every** webhook entry. The old entries point to
`doris-operator-service` in this namespace and match only the two Doris
cluster kinds. Check the Service selector, port 9443 and Secret consumers.
Skip any object that is customized, shared, still in use or belongs to a
different installation. Remove only confirmed leftovers.

```sh
kubectl delete mutatingwebhookconfiguration doris-operator-mutate-webhook --ignore-not-found
kubectl delete validatingwebhookconfiguration doris-operator-validate-webhook --ignore-not-found
kubectl -n "$ns" delete service doris-operator-service --ignore-not-found
kubectl -n "$ns" delete secret doris-operator-secret-cert --ignore-not-found
```

Check effective access after upgrading. The first three commands should
print `no` and the last one should print `yes`. Other bindings can also
grant permissions to this account.

```sh
sa="system:serviceaccount:$ns:doris-operator"
kubectl auth can-i create clusterrolebindings --as="$sa"
kubectl auth can-i update rolebindings -n "$ns" --as="$sa"
kubectl auth can-i update validatingwebhookconfigurations --as="$sa"
kubectl auth can-i create statefulsets.apps -n "$ns" --as="$sa"
```

## Enable validation with an externally managed certificate

Use an existing TLS Secret in the Operator namespace containing `tls.crt`
and `tls.key`. Its serving certificate must cover
`doris-operator-service.<namespace>.svc`. Supply the public signing CA in
PEM format to Helm. Keep the private key out of chart values.

For a release named `operator` in `doris`, set `CHART` to the matching packaged
chart path and preserve your existing installation settings in `values.yaml`.

```sh
helm upgrade --install operator "${CHART:?Set CHART to the chart path}" -n doris \
  -f values.yaml \
  --set dorisOperator.validationWebhook.enabled=true \
  --set dorisOperator.validationWebhook.tlsSecretName=doris-validation-tls \
  --set-file dorisOperator.validationWebhook.caBundle=ca.crt
```

The installer registers one cluster-wide ValidatingWebhookConfiguration
for CREATE and UPDATE of DorisCluster and, when enabled, DorisDisaggregatedCluster.
The API server allows requests to proceed if the call fails or times out
after three seconds (`failurePolicy: Ignore`). An explicit validation rejection
still blocks the request. No mutating webhook is needed.

For a standalone deployment you can also render this chart with
`helm template` and apply the resulting YAML. If maintaining your own
manifests, use the [Service and validation rules](../../helm-charts/doris-operator/templates/validation-webhook.yaml)
with the matching namespace and CA. Mount the TLS Secret read-only as a
directory on the Operator, set `WEBHOOK_CERT_DIR` to that directory and set
`ENABLE_WEBHOOK=true`. Register the rules once per cluster and restrict
their scope if only some namespaces should use them.

To verify that the API server can reach the validator, try a dry run with
an invalid management account. Expect a rejection from `vdoriscluster.kb.io`
mentioning `adminUser.name`. If the dry run succeeds, check the configuration,
Service endpoints and certificate trust.

```sh
kubectl create --dry-run=server -n doris -f - <<'YAML'
apiVersion: doris.selectdb.com/v1
kind: DorisCluster
metadata:
  generateName: check-validation-
spec:
  adminUser:
    name: admin
YAML
```

The server reloads renewed certificates from the mounted directory. Avoid
a `subPath` mount. When changing the signing CA, include both public CAs in
the bundle before rotating the Secret, then remove the old CA after all
replicas serve the new certificate.
