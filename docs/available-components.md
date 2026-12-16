# Table list of the deployed components

| Name                             | Description                                                                                                                 | Enabled |
|----------------------------------|-----------------------------------------------------------------------------------------------------------------------------|---------|
| assisted-service                 | Installs OpenShift with minimal infrastructure prerequisites and comprehensive pre-flight validations.                      | True    |
| cert-manager-addon-preview       | Installs the OpenShift cert-manager operator on managed clusters through an OCM template add-on (Tech Preview).             | False   |
| cluster-api-preview              | Provides capabilities for declaratively handling the Cluster API lifecycle from within a managment cluster                  | False   |
| cluster-api-provider-aws-preview | Provides declarative, Kubernetes-style APIs to cluster creation, configuration and management.                              | False   |
| cluster-api-provider-kubevirt-preview | Provides Cluster API infrastructure provisioning for KubeVirt tenant clusters (Tech Preview).                              | False   |
| cluster-lifecycle                | Provides cluster management capabilities for {ocp-short} and {product-title-short} hub clusters.                            | True    |
| cluster-manager                  | Manages various cluster-related operations within the cluster environment.                                                  | True    |
| cluster-proxy-addon              | Automates the installation of apiserver-network-proxy on both hub and managed clusters using a reverse proxy server.        | True    |
| console-mce                      | Enables the {mce-short} console plug-in.                                                                                    | True    |
| discovery                        | Discovers and identifies new clusters within the {ocm}.                                                                     | True    |
| hive                             | Provisions and performs initial configuration of {ocp-short} clusters.                                                      | True    |
| hypershift                       | Hosts OpenShift control planes at scale with cost and time efficiency, and cross-cloud portability.                         | True    |
| hypershift-local-hosting         | Enables local hosting capabilities for within the local cluster environment.                                                | True    |
| image-based-install-operator     | Provide site configuration to Single Node OpenShift clusters to complete installation.                                      | False   |
| local-cluster                    | Enables the import and self-management of the local hub cluster where the {mce-short} is deployed.                          | True    |
| managedserviceaccount            | Synchronizes service accounts to managed clusters, and collects tokens as secret resources to give back to the hub cluster. | True    |
| server-foundation                | Provides foundational services for server-side operations within the cluster environment.                                   | True    |

## Removed components

The following components have been completely removed from the operator. They are no longer valid
values for `spec.overrides.components[].name`. If present on an existing `MultiClusterEngine` resource
(e.g. after upgrading from a version where the component still existed), they are automatically pruned
during reconciliation and do not require manual removal.

| Name             | Removed in | Notes                                                        |
|------------------|------------|---------------------------------------------------------------|
| maestro-preview  | MCE 5.1    | Maestro was removed entirely; see ACM-40205 for details.      |
