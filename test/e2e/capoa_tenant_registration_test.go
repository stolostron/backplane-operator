// Copyright Contributors to the Open Cluster Management project

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e_test

import (
	"context"
	"os"
	"testing"

	hivev1 "github.com/openshift/hive/apis/hive/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	ocmclusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestCAPOATenantRegistrationReady(t *testing.T) {
	hubKubeconfig := os.Getenv("CAPOA_E2E_HUB_KUBECONFIG")
	clusterName := os.Getenv("CAPOA_E2E_CLUSTER_NAME")
	if hubKubeconfig == "" || clusterName == "" {
		t.Skip("set CAPOA_E2E_HUB_KUBECONFIG and CAPOA_E2E_CLUSTER_NAME to run this test")
	}

	namespace := os.Getenv("CAPOA_E2E_NAMESPACE")
	if namespace == "" {
		namespace = clusterName
	}
	clusterDeploymentName := os.Getenv("CAPOA_E2E_CLUSTER_DEPLOYMENT_NAME")
	if clusterDeploymentName == "" {
		clusterDeploymentName = clusterName
	}

	restConfig, err := clientcmd.BuildConfigFromFlags("", hubKubeconfig)
	if err != nil {
		t.Fatalf("failed to load hub kubeconfig: %v", err)
	}

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register core types: %v", err)
	}
	if err := hivev1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register Hive types: %v", err)
	}
	if err := ocmclusterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to register OCM cluster types: %v", err)
	}

	kubeClient, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("failed to create hub client: %v", err)
	}
	ctx := context.Background()

	clusterDeployment := &hivev1.ClusterDeployment{}
	clusterDeploymentKey := types.NamespacedName{Namespace: namespace, Name: clusterDeploymentName}
	if err := kubeClient.Get(ctx, clusterDeploymentKey, clusterDeployment); err != nil {
		t.Fatalf("failed to get CAPOA Hive ClusterDeployment: %v", err)
	}
	if !clusterDeployment.Spec.Installed {
		t.Fatalf("CAPOA ClusterDeployment %s is not installed", clusterName)
	}
	if !isOwnedByOpenshiftAssistedControlPlane(clusterDeployment) {
		t.Fatalf("CAPOA ClusterDeployment %s is not owned by OpenshiftAssistedControlPlane", clusterName)
	}

	managedClusterName := clusterDeployment.Spec.ClusterName
	if managedClusterName == "" {
		t.Fatalf("CAPOA ClusterDeployment %s has no cluster name", clusterName)
	}

	managedCluster := &ocmclusterv1.ManagedCluster{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Name: managedClusterName}, managedCluster); err != nil {
		t.Fatalf("CAPOA tenant is not registered with ACM: %v", err)
	}
	if !managedCluster.Spec.HubAcceptsClient {
		t.Fatalf("ACM has not accepted CAPOA tenant %s", managedClusterName)
	}

	expectedSource := namespace + "/" + clusterDeploymentName
	if managedCluster.Annotations["multicluster-engine.operator.io/capoa-cluster-deployment"] != expectedSource {
		t.Fatalf("ManagedCluster %s has the wrong CAPOA source: expected %s",
			managedClusterName, expectedSource)
	}

	autoImportSecret := &corev1.Secret{}
	if err := kubeClient.Get(ctx, types.NamespacedName{
		Namespace: managedClusterName,
		Name:      "auto-import-secret",
	}, autoImportSecret); err != nil {
		t.Fatalf("CAPOA auto-import secret is missing: %v", err)
	}
	if autoImportSecret.Type != corev1.SecretType("auto-import/kubeconfig") ||
		len(autoImportSecret.Data["kubeconfig"]) == 0 {
		t.Fatalf("CAPOA auto-import secret for %s has invalid content", managedClusterName)
	}

	assertConditionTrue(t, managedCluster.Status.Conditions,
		ocmclusterv1.ManagedClusterConditionHubAccepted, managedClusterName)
	assertConditionTrue(t, managedCluster.Status.Conditions,
		ocmclusterv1.ManagedClusterConditionJoined, managedClusterName)
	assertConditionTrue(t, managedCluster.Status.Conditions,
		ocmclusterv1.ManagedClusterConditionAvailable, managedClusterName)
}

func assertConditionTrue(t *testing.T, conditions []metav1.Condition, conditionType, clusterName string) {
	t.Helper()
	if !meta.IsStatusConditionTrue(conditions, conditionType) {
		condition := meta.FindStatusCondition(conditions, conditionType)
		t.Fatalf("CAPOA tenant %s is not ready: condition %s is not true: %+v",
			clusterName, conditionType, condition)
	}
}

func isOwnedByOpenshiftAssistedControlPlane(clusterDeployment *hivev1.ClusterDeployment) bool {
	for _, ownerReference := range clusterDeployment.OwnerReferences {
		ownerGroupVersion, err := schema.ParseGroupVersion(ownerReference.APIVersion)
		if err != nil {
			continue
		}
		if ownerGroupVersion.Group == "controlplane.cluster.x-k8s.io" &&
			ownerReference.Kind == "OpenshiftAssistedControlPlane" {
			return true
		}
	}
	return false
}
