# Using `dorisctl`

Use `dorisctl preflight` to check a Kubernetes manifest before deployment.
Use `dorisctl get node` to inspect a frontend (FE) or backend (BE) in a
running Doris cluster.

## Install

Each [release](https://github.com/apache/doris-operator/releases) from 27.0.0 on has
`dorisctl` for Linux and for macOS 13 or later. Use the version of your Operator, or of
the Operator that you are going to install.

```sh
VERSION=27.0.0
PLATFORM=linux-amd64  # or linux-arm64, darwin-amd64, darwin-arm64
ARCHIVE="dorisctl-${VERSION}-${PLATFORM}"
BASE_URL="https://github.com/apache/doris-operator/releases/download/${VERSION}"
curl -fL -O "${BASE_URL}/${ARCHIVE}.tar.gz" -O "${BASE_URL}/${ARCHIVE}.tar.gz.sha512"
sha512sum --check "${ARCHIVE}.tar.gz.sha512"  # on older macOS: shasum -a 512 --check
tar -xzf "${ARCHIVE}.tar.gz"
export PATH="$PWD/${ARCHIVE}:$PATH"
dorisctl --version
```

The release also has a signature of each archive. The
[release verification guide](https://doris.apache.org/community/release-and-verify/release-verify)
describes how to check it.

To build `dorisctl` from source, run `go build -o bin/dorisctl ./cmd/dorisctl` in the root of
the repository. Run `dorisctl <command> --help` to list the flags for a command.

## Preflight

Install the matching CRDs and Operator and create the target namespace first.
Use a manifest containing one `DorisCluster` or `DorisDisaggregatedCluster`.
For Helm, pass the rendered manifests. This example assumes the Operator runs
in the `doris` namespace.

```sh
dorisctl preflight -f cluster.yaml --operator-namespace doris
```

Preflight uses your Kubernetes context and permissions to check configuration
and Pod admission. It does not need an FE login. Use `--context` and
`--namespace` to select a different target. Add `--probe` to run live checks
with temporary Pods and volume claims, including BE node settings and volume
permissions. See [preflight checks](non-root-k8s-preflight.md) for permissions,
cleanup and how to interpret the report.

## Get node

```text
dorisctl [connection flags] get node <host> [-o custom-columns=<field>]
```

The example in `dorisctl get --help` is outdated. Use `get node` for both
FE and BE lookups and the singular `tag.` prefix for BE tag fields.

[Connect to an FE](operation/doris_usage.md) with a user authorized to run
`SHOW FRONTENDS` and `SHOW BACKENDS`. The two host arguments serve different
purposes. `--fe-host` is the endpoint the CLI connects to over the MySQL
protocol. The positional `<host>` must match a node's `Host` column exactly,
even when you connect through a Service or port forward.

| Connection flag | Value |
| --- | --- |
| `--fe-host` | Reachable FE hostname or IP address |
| `--query-port` | FE query port, default `9030` |
| `--user` | Doris login name |
| `--password` | Login password, empty by default |
| `--ssl-ca` | CA certificate file for TLS |
| `--ssl-cert` | Client certificate file |
| `--ssl-key` | Client private key file |

The examples assume your shell has a variable named `DORIS_PASSWORD`.
The CLI reads the password from the flag and does not prompt for it.
Even with shell expansion, the value may be visible in process arguments.
Use an account with only the permissions you need.

### Inspect a frontend

Replace the example endpoint, username and node names with your own.

```sh
dorisctl --fe-host fe.example.com --user monitor --password "$DORIS_PASSWORD" \
  get node fe-0.example.com
```

The CLI searches `SHOW FRONTENDS` first. If no FE matches, it searches
`SHOW BACKENDS`. It prints the first matching record as indented JSON.
An unmatched host produces no output. The `computegroup` resource is reserved
and currently returns no data. For `get node`, `-o yaml` still prints JSON.

### Select a single field

Use `-o` or `--output` with `custom-columns=` and one GJSON path. For example,
print the FE role or the compute group name stored in a BE's JSON-encoded
`tag` field. Use `tag.<field>` only for a BE.

```sh
dorisctl --fe-host fe.example.com --user monitor --password "$DORIS_PASSWORD" \
  get node fe-0.example.com -o custom-columns=role

dorisctl --fe-host fe.example.com --user monitor --password "$DORIS_PASSWORD" \
  get node be-3.example.com -o custom-columns=tag.compute_group_name
```

For more complex filtering, pipe the full JSON record to `jq`. When scripting,
check that the response contains the expected data. The command can print a
connection or query error to standard output and still exit successfully.

### Connect with TLS

Set all three certificate flags together. Supplying `--ssl-ca` enables TLS
and makes both the client certificate and key necessary.

```sh
dorisctl --fe-host fe.example.com --query-port 9430 \
  --user monitor --password "$DORIS_PASSWORD" \
  --ssl-ca /etc/doris/ca.pem --ssl-cert /etc/doris/client.crt \
  --ssl-key /etc/doris/client.key get node be-3.example.com
```

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| DNS lookup error or timeout | Check the FE address, firewall and [Service port mapping](operation/network.md). |
| `Access denied for user` | Verify the login, FE authentication settings and permission to run the two SHOW statements. |
| No output | Compare the requested host with the exact `Host` in `SHOW FRONTENDS` or `SHOW BACKENDS`. |
| Blank field or tag error | Omit `-o` to inspect the JSON keys. Check that the BE's `tag` contains valid JSON and the requested field. |
