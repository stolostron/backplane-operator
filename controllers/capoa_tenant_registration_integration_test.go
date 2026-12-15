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

package controllers

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	hivev1 "github.com/openshift/hive/apis/hive/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ocmclusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("CAPOA tenant registration", Ordered, func() {
	var namespace string
	var clusterDeploymentKey types.NamespacedName
	var savedMutatingWebhook *admissionregistrationv1.MutatingWebhookConfiguration
	var savedValidatingWebhook *admissionregistrationv1.ValidatingWebhookConfiguration

	BeforeAll(func() {
		namespace = "capoa-registration-integration"
		clusterDeploymentKey = types.NamespacedName{Namespace: namespace, Name: namespace}

		ocmWebhook := &admissionregistrationv1.MutatingWebhookConfiguration{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: "ocm-mutating-webhook"}, ocmWebhook)
		if err == nil {
			savedMutatingWebhook = ocmWebhook.DeepCopy()
			savedMutatingWebhook.ResourceVersion = ""
			savedMutatingWebhook.UID = ""
			savedMutatingWebhook.CreationTimestamp = metav1.Time{}
			Expect(k8sClient.Delete(ctx, ocmWebhook)).To(Succeed())
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: "ocm-mutating-webhook"},
					&admissionregistrationv1.MutatingWebhookConfiguration{})
			}, "30s", "1s").ShouldNot(Succeed())
		}

		ocmValidatingWebhook := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		err = k8sClient.Get(ctx, types.NamespacedName{Name: "ocm-validating-webhook"}, ocmValidatingWebhook)
		if err == nil {
			savedValidatingWebhook = ocmValidatingWebhook.DeepCopy()
			savedValidatingWebhook.ResourceVersion = ""
			savedValidatingWebhook.UID = ""
			savedValidatingWebhook.CreationTimestamp = metav1.Time{}
			Expect(k8sClient.Delete(ctx, ocmValidatingWebhook)).To(Succeed())
			Eventually(func() error {
				return k8sClient.Get(ctx, types.NamespacedName{Name: "ocm-validating-webhook"},
					&admissionregistrationv1.ValidatingWebhookConfiguration{})
			}, "30s", "1s").ShouldNot(Succeed())
		}

		Expect(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
	})

	AfterAll(func() {
		if savedMutatingWebhook != nil {
			Expect(k8sClient.Create(ctx, savedMutatingWebhook)).To(Succeed())
			savedMutatingWebhook = nil
		}
		if savedValidatingWebhook != nil {
			Expect(k8sClient.Create(ctx, savedValidatingWebhook)).To(Succeed())
			savedValidatingWebhook = nil
		}
		clusterDeployment := &hivev1.ClusterDeployment{}
		if err := k8sClient.Get(ctx, clusterDeploymentKey, clusterDeployment); err == nil {
			Expect(k8sClient.Delete(ctx, clusterDeployment)).To(Succeed())
			Eventually(func() error {
				return k8sClient.Get(ctx, clusterDeploymentKey, clusterDeployment)
			}, "30s", "1s").ShouldNot(Succeed())
		}
		Expect(k8sClient.Delete(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		})).To(Succeed())
	})

	It("registers an installed CAPOA tenant and cleans it up on deletion", func() {
		clusterDeployment := newInstalledCAPOAClusterDeployment()
		clusterDeployment.Name = namespace
		clusterDeployment.Namespace = namespace
		clusterDeployment.Spec.ClusterName = namespace
		clusterDeployment.OwnerReferences[0].Name = namespace
		clusterDeployment.Spec.ClusterMetadata.AdminKubeconfigSecretRef.Name = namespace + "-admin-kubeconfig"

		adminSecret := newCAPOAAdminKubeconfigSecret()
		adminSecret.Name = clusterDeployment.Spec.ClusterMetadata.AdminKubeconfigSecretRef.Name
		adminSecret.Namespace = namespace

		Expect(k8sClient.Create(ctx, adminSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, clusterDeployment)).To(Succeed())

		managedClusterKey := types.NamespacedName{Name: namespace}
		managedCluster := &ocmclusterv1.ManagedCluster{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, managedClusterKey, managedCluster)).To(Succeed())
			g.Expect(managedCluster.Spec.HubAcceptsClient).To(BeTrue())
			g.Expect(managedCluster.Annotations).To(HaveKeyWithValue(
				capoaRegistrationSourceAnnotation, namespace+"/"+namespace))
		}, "30s", "1s").Should(Succeed())

		updatedClusterDeployment := &hivev1.ClusterDeployment{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, clusterDeploymentKey, updatedClusterDeployment)).To(Succeed())
			g.Expect(updatedClusterDeployment.Finalizers).To(ContainElement(
				capoaTenantRegistrationFinalizer))
		}, "30s", "1s").Should(Succeed())

		updatedClusterDeployment.Status.APIURL = "https://api.kubevirt-tenant.example.com:6443"
		Expect(k8sClient.Status().Update(ctx, updatedClusterDeployment)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, managedClusterKey, managedCluster)).To(Succeed())
			g.Expect(managedCluster.Spec.ManagedClusterClientConfigs).To(HaveLen(1))
			g.Expect(managedCluster.Spec.ManagedClusterClientConfigs[0].URL).To(Equal(
				"https://api.kubevirt-tenant.example.com:6443"))
		}, "30s", "1s").Should(Succeed())

		autoImportSecret := &corev1.Secret{}
		autoImportSecretKey := types.NamespacedName{Namespace: namespace, Name: autoImportSecretName}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, autoImportSecretKey, autoImportSecret)).To(Succeed())
			g.Expect(autoImportSecret.Type).To(Equal(autoImportSecretType))
			g.Expect(autoImportSecret.Data).To(HaveKeyWithValue(
				autoImportSecretDataKey, []byte("admin-kubeconfig")))
		}, "30s", "1s").Should(Succeed())

		now := metav1.Now()
		managedCluster.Status.Conditions = []metav1.Condition{
			{
				Type:               ocmclusterv1.ManagedClusterConditionJoined,
				Status:             metav1.ConditionTrue,
				Reason:             "Joined",
				LastTransitionTime: now,
			},
			{
				Type:               ocmclusterv1.ManagedClusterConditionAvailable,
				Status:             metav1.ConditionTrue,
				Reason:             "Available",
				LastTransitionTime: now,
			},
		}
		Expect(k8sClient.Status().Update(ctx, managedCluster)).To(Succeed())

		Expect(k8sClient.Delete(ctx, updatedClusterDeployment)).To(Succeed())
		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, managedClusterKey, &ocmclusterv1.ManagedCluster{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			err = k8sClient.Get(ctx, autoImportSecretKey, &corev1.Secret{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			err = k8sClient.Get(ctx, clusterDeploymentKey, &hivev1.ClusterDeployment{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}, "30s", "1s").Should(Succeed())
	})
})

var _ = func() client.Object { return &ocmclusterv1.ManagedCluster{} }
