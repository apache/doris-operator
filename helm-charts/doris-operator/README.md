# Deploy Doris-Operator by Helm-Chart

[![Doris repo](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/doris)](https://github.com/apache/doris)
[![License](https://img.shields.io/badge/license-Apache%202-4EB1BA.svg?color=f5deb3)](https://www.apache.org/licenses/LICENSE-2.0.html)
[![Operator Release](https://img.shields.io/github/v/release/apache/doris-operator?color=00FFFF)](https://github.com/apache/doris-operator/releases)
[![Tags](https://img.shields.io/github/v/tag/apache/doris-operator?label=latest%20tag&color=00FF7F)](https://github.com/apache/doris-operator/tags)
[![docker pull](https://img.shields.io/docker/pulls/apache/doris?color=1E90FF&logo=docker)](https://img.shields.io/docker/pulls/apache/doris)
[![issues](https://img.shields.io/github/issues-search?query=repo%3Aapache%2Fdoris-operator%20is%3Aopen&color=AFEEEE&label=issues)](https://github.com/apache/doris-operator/issues)
[![Go Version](https://img.shields.io/github/go-mod/go-version/apache/doris-operator?color=00FFFF)](https://img.shields.io/github/go-mod/go-version/apache/doris-operator)
[![docs](https://img.shields.io/website?url=https%3A%2F%2Fdoris.apache.org%2Fdocs%2F4.x%2Finstall%2Fdeploy-on-kubernetes%2Fintegrated-storage-compute%2Finstall-config-cluster%2F&label=docs&color=7FFF00)](https://doris.apache.org/docs/4.x/install/deploy-on-kubernetes/integrated-storage-compute/install-config-cluster/)

The chart needs Kubernetes 1.23 or later and Helm 3.11.3 or later.
The Helm repository of Apache Doris has the charts from 27.0.0 on. Charts up to 25.8.0 came
from another repository. If you have added that one as `doris`, `--force-update` replaces it.

```bash
helm repo add doris https://doris.apache.org/charts --force-update
helm repo update doris
helm search repo doris/ --versions
CHART_VERSION=27.0.0  # or a later version from the list
helm install operator doris/doris-operator --version "$CHART_VERSION" -n doris --create-namespace
```

To supply your own settings, add `-f values.yaml`. To change the repository of
an existing installation, keep its release name and namespace. Review the saved
image overrides with `helm get values` and update the CRDs as described below
before running `helm upgrade`. Changing the repository does not migrate an API group.

If you upgrade with `--reuse-values` or your values set `dorisOperator.image.tag`,
Helm keeps the previous image. The upgrade then succeeds, but the previous version of
the Operator keeps running. Set the tag to the release that you upgrade to.

### Controller selection and upgrades

The chart enables both cluster controllers by default. For an Operator that only manages
`DorisCluster`, use `--set dorisOperator.startDisaggregatedOperator=false`. This setting
leaves existing CRDs in place. Check that no disaggregated clusters depend on this
Operator before disabling their controller.

The equivalent environment variable is `START_DISAGGREGATED_OPERATOR`. The standalone
manifests set it to `"true"`. A source deployment with `make deploy` leaves it unset,
so only the integrated cluster controller runs unless you enable it.

Before you run `helm upgrade`, [update the CRDs](#update-the-crds) and stop the Operator that runs now.
[Upgrade the Operator](https://github.com/apache/doris-operator/blob/master/doc/operation/operator_upgrade_control.md) lists all steps
and describes what an upgrade changes in your clusters.
`helm rollback` alone is not enough to
[return to Operator 26.0.1](https://github.com/apache/doris-operator/blob/master/doc/operation/operator_rollback.md).

At startup
the Operator checks that it can list and watch each enabled cluster resource in its
configured scope. If an API is missing, check the installed CRDs. If access is denied,
check the Operator ServiceAccount's role and binding.

### Update the CRDs

Helm installs the CRDs with the chart but leaves existing definitions in place on
upgrades. Update them to the target release before you run `helm upgrade`. First let the
API server check the bundle:

```bash
kubectl config current-context
CRDS="https://raw.githubusercontent.com/apache/doris-operator/${CHART_VERSION}/config/crd/bases"
kubectl apply --server-side --dry-run=server -f "$CRDS/crds.yaml"
```

If the check succeeds, apply the bundle:

```bash
kubectl apply --server-side -f "$CRDS/crds.yaml"
```

If the check reports a conflict on `.spec.versions`, another manager owns the definition.
This is usually Helm, and it happens even without any Doris clusters. Look at the
`metadata.managedFields` entry for `f:spec/f:versions` of each CRD in the conflict:

```bash
kubectl get -f "$CRDS/crds.yaml" --ignore-not-found --show-managed-fields -o yaml
```

Helm 3 can own this field through `Update` and Helm 4 through `Apply`. Setting the
manager name to `helm` alone cannot resolve both cases. Coordinate with the current
owner. If a cluster administrator intends to take over the conflicting fields, back up
the definitions and review each file in the conflict separately:

```bash
crd="$CRDS/doris.selectdb.com_dorisclusters.yaml"
kubectl apply --server-side --force-conflicts --dry-run=server -f "$crd"
kubectl diff --server-side --force-conflicts -f "$crd"
```

A diff exit code of 1 means there are differences. Stop on errors, unexpected owners or
unaccounted local changes. Dry runs do not lock the definitions against concurrent edits.
Then take over the reviewed file. This command takes over **all** conflicting fields in
it. Never run it against the entire bundle:

```bash
kubectl apply --server-side --force-conflicts -f "$crd"
```

Repeat this for every other file in the conflict, such as
`$CRDS/disaggregated.cluster.doris.com_dorisdisaggregatedclusters.yaml`. Then check and
apply the bundle again. In a source tree of the release, `make install` runs the check
and applies the bundle.

### Leader lease timing

`dorisOperator.leaderElection` sets how long the Operator keeps its leader lease while
the Kubernetes API server does not answer, before it exits and restarts. The defaults
ride out about 45 seconds. See [Operator leader election](../../doc/operation/operator_leader_election.md).

### Optional admission validation

The default installation needs no webhook or certificate. To opt in, set
`dorisOperator.validationWebhook.enabled=true`, supply an existing TLS Secret
in `dorisOperator.validationWebhook.tlsSecretName` and pass the public CA
using `--set-file dorisOperator.validationWebhook.caBundle=ca.crt`.
See [Operator permissions, upgrades and certificate rotation](../../doc/operation/operator_rbac.md).

### Bind management credentials from Secrets Store CSI

Each entry in `dorisOperator.managementBindings` adds a read-only CSI mount to the Operator.
The first four fields match a cluster and its node-side class. The last field names a
SecretProviderClass in the Operator namespace. Both classes must expose the same
`username` and plaintext `password`. The default list is empty.

```yaml
dorisOperator:
  managementBindings:
    - kind: DorisCluster
      namespace: analytics
      name: warehouse
      authSecretProviderClass: node-login
      operatorSecretProviderClass: warehouse-login
```

Use `kind: DorisDisaggregatedCluster` for disaggregated clusters. Wait for the Operator
rollout before enabling CSI on the cluster. Remove unused bindings before reusing a name.
See [account setup, namespace isolation and rotation](../../doc/operation/initial_password.md#management-credentials-with-secrets-store-csi).

### Validate installation Status
Check the deployment status of Pods through the kubectl get pods command. Observe that the Pod of doris-operator is in the Running state and all containers in the Pod are ready, that means, the deployment is successful.
```Bash
kubectl get pod --namespace doris
NAME                              READY   STATUS    RESTARTS   AGE
doris-operator-866bd449bb-zl5mr   1/1     Running   0          18m
```

## Uninstall doris-operator 
Please confirm that Doris is not used in Kubernetes, and the data in doris is not valued, use the follow command to uninstall.
```Bash
helm -n doris uninstall operator
```
