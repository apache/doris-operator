# Operator leader election

The Operator runs with `--leader-elect`. Only the Pod that holds the leader lease
reconciles clusters. The lease is a `coordination.k8s.io` Lease in the Operator's
namespace, named by `--leader-election-id` (default `e1370669.selectdb.com`).

## Lease timing

| Flag | Helm value | Default | Meaning |
|---|---|---|---|
| `--leader-election-lease-duration` | `dorisOperator.leaderElection.leaseDuration` | `90s` | How long another Operator Pod waits after the last renewal before it takes the lease |
| `--leader-election-renew-deadline` | `dorisOperator.leaderElection.renewDeadline` | `50s` | How long the leader keeps retrying to renew the lease before it gives up and exits |
| `--leader-election-retry-period` | `dorisOperator.leaderElection.retryPeriod` | `5s` | How often the leader renews the lease and other Pods try to take it |

The Operator logs the values in effect when it starts:

```
INFO	setup	leader election enabled	{"id": "e1370669.selectdb.com", "leaseDuration": "1m30s", "renewDeadline": "50s", "retryPeriod": "5s"}
```

With the defaults:

- The leader keeps the lease while the Kubernetes API server does not answer for up
  to about 45 seconds. This includes a connection that died without being closed:
  client-go drops such a connection after about 45 seconds (30 seconds without a
  frame, then a 15-second ping timeout) and renews over a new one.
- When the Operator stops normally, for example during a rollout, it releases the
  lease after its controllers have stopped. The next Pod takes over within about
  5 to 11 seconds.
- When the Operator exits without releasing the lease, because it crashed or lost
  the lease, the next Operator process waits up to `leaseDuration` before it
  reconciles.

Earlier releases used controller-runtime's defaults of 15s, 10s and 2s and did not
release the lease. An API server that stopped answering for about 10 seconds made
the Operator exit.

## Changing the timing

The Operator refuses to start unless all three values are positive,
`leaseDuration` is greater than `renewDeadline`, and `renewDeadline` is greater
than 1.2 × `retryPeriod`. These are the rules of client-go's leader elector.

Also keep `leaseDuration` greater than `retryPeriod` + 1.5 × `renewDeadline`.
After a failed renewal, client-go tries to release the lease before the controllers
stop, and that request can wait `renewDeadline` / 2. With this margin, a leader
that lost the lease has exited before another Pod can take it.

To ride out longer API server outages, raise `renewDeadline` and then
`leaseDuration`. For example, for outages of about 90 seconds:

```yaml
dorisOperator:
  leaderElection:
    leaseDuration: 170s
    renewDeadline: 100s
    retryPeriod: 5s
```

With the standalone manifests in `config/operator`, add the same values to the
container arguments:

```yaml
args:
  - --leader-elect
  - --leader-election-id=e1370669.selectdb.com
  - --leader-election-lease-duration=170s
  - --leader-election-renew-deadline=100s
  - --leader-election-retry-period=5s
```

A longer `leaseDuration` also delays recovery after a crash by the same amount.

## Restarts with "leader election lost"

If the Operator Pod restarted and its previous log
(`kubectl logs -n <namespace> <pod> --previous`) ends like this:

```
error retrieving resource lock <namespace>/e1370669.selectdb.com: ... context deadline exceeded
failed to renew lease <namespace>/e1370669.selectdb.com: timed out waiting for the condition
problem running manager	{"error": "leader election lost"}
```

then the leader could not reach the Kubernetes API server for longer than
`renewDeadline`. Exiting is deliberate: it ensures that two Operator Pods never
reconcile the same cluster. The Doris clusters keep running. Reconciliation pauses
until the Pod restarts and takes the lease again.

- Check API server and etcd health, and the network path between the Operator's
  node and the API server, at the time of the restart.
- If such outages are expected, for example during control plane upgrades, raise
  the timing as described above.
