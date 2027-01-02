# Doris Operator user guide

## Deploy a cluster

- [Choose a deployment mode](operation/multi_deployment.md)
- [Install the Operator and create a sample cluster](../README.md#installation)
- [Check a manifest with `dorisctl preflight`](non-root-k8s-preflight.md)
- [Configure management accounts and initial passwords](operation/initial_password.md)
- [Connect to Doris and verify node membership](operation/doris_usage.md)
- [Configure Services and troubleshoot data loads](operation/network.md)

## Configure components

- [FQDN mode](operation/fqdn_mode.md)
- [Pod scheduling, affinity and priority](operation/affinity.md)
- [Persistent volumes, ConfigMaps and shared files](operation/persistent_volume.md)
- [Runtime configuration persistence](operation/runtime_config_persistence.md)
- [FE heap size](operation/fe_heap.md)
- [Custom init containers and shared volumes](operation/custom_init_containers.md)
- [Non-root containers and volume permissions](non-root-runtime.md)

## Operate a cluster

- [Inspect FE and BE nodes with `dorisctl`](dorisctl_usage.md)
- [Scale out and safely remove nodes](operation/scale_up_down.md)
- [Configure experimental autoscaling](operation/elasticity.md)
- [Upgrade Doris images](operation/upgrade_order.md)
- [Maintenance and failures of Kubernetes nodes](operation/node_maintenance.md)
- [Debug a Pod in CrashLoopBackOff](operation/doris_debug_crashloopbackoff.md)
- [Delete a cluster](operation/delete_cluster.md)

## Manage the Operator

- [Permissions and optional admission validation](operation/operator_rbac.md)
- [Leader election](operation/operator_leader_election.md)
- [Upgrade the Operator](operation/operator_upgrade_control.md)
- [Return to Operator 26.0.1](operation/operator_rollback.md)

## Reference

- [DorisCluster API](api.md)
- [DorisDisaggregatedCluster API](disaggregated_api.md)
- [Example manifests](examples/example_guide.md)
