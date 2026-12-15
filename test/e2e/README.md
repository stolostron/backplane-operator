# Backplane operator E2E tests

Run the CAPOA tenant registration readiness test against a hub that already contains a completed CAPOA-KubeVirt tenant:

```sh
CAPOA_E2E_HUB_KUBECONFIG=/path/to/hub/kubeconfig \
CAPOA_E2E_CLUSTER_NAME=kubevirt-tenant \
go test ./test/e2e -run TestCAPOATenantRegistrationReady -count=1
```

Set `CAPOA_E2E_NAMESPACE` when the Hive `ClusterDeployment` namespace differs from the cluster name. The test asserts that the tenant is accepted, joined, and available in ACM, which is the state presented as ready by Fleet Management.

Set `CAPOA_E2E_CLUSTER_DEPLOYMENT_NAME` when the Hive `ClusterDeployment` object name differs from the managed cluster name.
