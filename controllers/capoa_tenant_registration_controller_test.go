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
	"context"
	"testing"
	"time"

	hivev1 "github.com/openshift/hive/apis/hive/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	ocmclusterv1 "open-cluster-management.io/api/cluster/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const testCAPOANamespace = "kubevirt-tenant"

func newCAPOATenantRegistrationClient(objects ...client.Object) client.WithWatch {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := hivev1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := ocmclusterv1.AddToScheme(scheme); err != nil {
		panic(err)
	}

	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&ocmclusterv1.ManagedCluster{}).
		WithObjects(objects...).
		Build()
}

func newInstalledCAPOAClusterDeployment() *hivev1.ClusterDeployment {
	return &hivev1.ClusterDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testCAPOANamespace,
			Namespace: testCAPOANamespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "controlplane.cluster.x-k8s.io/v1alpha3",
				Kind:       capoaOwnerKind,
				Name:       testCAPOANamespace,
				UID:        uuid.NewUUID(),
			}},
		},
		Spec: hivev1.ClusterDeploymentSpec{
			ClusterName: testCAPOANamespace,
			Installed:   true,
			ClusterMetadata: &hivev1.ClusterMetadata{
				AdminKubeconfigSecretRef: corev1.LocalObjectReference{
					Name: "kubevirt-tenant-admin-kubeconfig",
				},
			},
		},
		Status: hivev1.ClusterDeploymentStatus{
			APIURL: "https://api.kubevirt-tenant.example.com:6443",
		},
	}
}

func newCAPOAAdminKubeconfigSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kubevirt-tenant-admin-kubeconfig",
			Namespace: testCAPOANamespace,
		},
		Data: map[string][]byte{
			"value": []byte("admin-kubeconfig"),
		},
	}
}

func newControlledAutoImportSecret(
	managedCluster *ocmclusterv1.ManagedCluster,
	kubeconfig string,
) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      autoImportSecretName,
			Namespace: managedCluster.Name,
		},
		Data: map[string][]byte{autoImportSecretDataKey: []byte(kubeconfig)},
	}
	ownerReference := metav1.NewControllerRef(
		managedCluster, ocmclusterv1.SchemeGroupVersion.WithKind("ManagedCluster"))
	secret.OwnerReferences = []metav1.OwnerReference{*ownerReference}
	return secret
}

func newCAPOATenantRegistrationReconciler(client client.Client) *CAPOATenantRegistrationReconciler {
	return &CAPOATenantRegistrationReconciler{
		Client: client,
	}
}

func TestCAPOATenantRegistrationCreatesManagedClusterAndAutoImportSecret(t *testing.T) {
	ctx := context.Background()
	kubeClient := newCAPOATenantRegistrationClient(
		newInstalledCAPOAClusterDeployment(),
		newCAPOAAdminKubeconfigSecret(),
	)
	reconciler := newCAPOATenantRegistrationReconciler(kubeClient)

	result, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{
			Namespace: testCAPOANamespace,
			Name:      testCAPOANamespace,
		},
	})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if result.RequeueAfter != capoaRegistrationRequeue {
		t.Fatalf("expected readiness requeue, got %+v", result)
	}

	managedCluster := &ocmclusterv1.ManagedCluster{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Name: testCAPOANamespace}, managedCluster); err != nil {
		t.Fatalf("expected ManagedCluster: %v", err)
	}
	if !managedCluster.Spec.HubAcceptsClient {
		t.Error("expected ManagedCluster to accept the client")
	}
	if len(managedCluster.Spec.ManagedClusterClientConfigs) != 1 ||
		managedCluster.Spec.ManagedClusterClientConfigs[0].URL != "https://api.kubevirt-tenant.example.com:6443" {
		t.Errorf("unexpected ManagedCluster client configs: %#v", managedCluster.Spec.ManagedClusterClientConfigs)
	}

	autoImportSecret := &corev1.Secret{}
	if err := kubeClient.Get(ctx, types.NamespacedName{
		Namespace: testCAPOANamespace,
		Name:      autoImportSecretName,
	}, autoImportSecret); err != nil {
		t.Fatalf("expected auto-import secret: %v", err)
	}
	if autoImportSecret.Type != autoImportSecretType {
		t.Errorf("unexpected auto-import secret type: %s", autoImportSecret.Type)
	}
	if string(autoImportSecret.Data[autoImportSecretDataKey]) != "admin-kubeconfig" {
		t.Errorf("unexpected auto-import kubeconfig: %q", autoImportSecret.Data[autoImportSecretDataKey])
	}
	if !metav1.IsControlledBy(autoImportSecret, managedCluster) {
		t.Errorf("expected auto-import secret to be controlled by ManagedCluster, got %#v",
			autoImportSecret.OwnerReferences)
	}
	controller := metav1.GetControllerOf(autoImportSecret)
	if controller == nil || controller.BlockOwnerDeletion != nil {
		t.Errorf("expected a non-blocking controller owner reference, got %#v", controller)
	}

	clusterDeployment := &hivev1.ClusterDeployment{}
	if err := kubeClient.Get(ctx, types.NamespacedName{
		Namespace: testCAPOANamespace,
		Name:      testCAPOANamespace,
	}, clusterDeployment); err != nil {
		t.Fatalf("expected ClusterDeployment: %v", err)
	}
	if !containsString(clusterDeployment.Finalizers, capoaTenantRegistrationFinalizer) {
		t.Errorf("expected registration finalizer, got %v", clusterDeployment.Finalizers)
	}
}

func TestCAPOATenantRegistrationStopsRequeueingWhenReady(t *testing.T) {
	ctx := context.Background()
	clusterDeployment := newInstalledCAPOAClusterDeployment()
	kubeClient := newCAPOATenantRegistrationClient(clusterDeployment, newCAPOAAdminKubeconfigSecret())
	reconciler := newCAPOATenantRegistrationReconciler(kubeClient)

	if _, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testCAPOANamespace, Name: testCAPOANamespace},
	}); err != nil {
		t.Fatalf("unexpected initial reconcile error: %v", err)
	}

	managedCluster := &ocmclusterv1.ManagedCluster{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Name: testCAPOANamespace}, managedCluster); err != nil {
		t.Fatalf("expected ManagedCluster: %v", err)
	}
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
	if err := kubeClient.Status().Update(ctx, managedCluster); err != nil {
		t.Fatalf("unexpected status update error: %v", err)
	}

	result, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testCAPOANamespace, Name: testCAPOANamespace},
	})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if !result.IsZero() {
		t.Fatalf("expected no requeue when ready, got %+v", result)
	}
}

func TestCAPOATenantRegistrationIgnoresUnownedHiveClusterDeployment(t *testing.T) {
	ctx := context.Background()
	clusterDeployment := newInstalledCAPOAClusterDeployment()
	clusterDeployment.OwnerReferences = nil
	kubeClient := newCAPOATenantRegistrationClient(clusterDeployment, newCAPOAAdminKubeconfigSecret())
	reconciler := newCAPOATenantRegistrationReconciler(kubeClient)

	result, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testCAPOANamespace, Name: testCAPOANamespace},
	})
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if !result.IsZero() {
		t.Fatalf("expected no requeue for unowned ClusterDeployment, got %+v", result)
	}

	managedCluster := &ocmclusterv1.ManagedCluster{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Name: testCAPOANamespace}, managedCluster); err == nil {
		t.Fatal("expected no ManagedCluster to be created")
	}
}

func TestCAPOATenantRegistrationDoesNotClaimExistingManagedCluster(t *testing.T) {
	ctx := context.Background()
	clusterDeployment := newInstalledCAPOAClusterDeployment()
	existingCluster := &ocmclusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: testCAPOANamespace},
	}
	kubeClient := newCAPOATenantRegistrationClient(clusterDeployment, newCAPOAAdminKubeconfigSecret(), existingCluster)
	reconciler := newCAPOATenantRegistrationReconciler(kubeClient)

	_, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testCAPOANamespace, Name: testCAPOANamespace},
	})
	if err == nil {
		t.Fatal("expected an error when a foreign ManagedCluster already exists")
	}

	updatedCluster := &ocmclusterv1.ManagedCluster{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Name: testCAPOANamespace}, updatedCluster); err != nil {
		t.Fatalf("expected existing ManagedCluster: %v", err)
	}
	if updatedCluster.Spec.HubAcceptsClient {
		t.Error("expected foreign ManagedCluster to remain unmodified")
	}
}

func TestCAPOATenantRegistrationDoesNotClaimForeignAutoImportSecret(t *testing.T) {
	ctx := context.Background()
	clusterDeployment := newInstalledCAPOAClusterDeployment()
	managedCluster := &ocmclusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: testCAPOANamespace,
			UID:  uuid.NewUUID(),
			Annotations: map[string]string{
				capoaRegistrationSourceAnnotation: testCAPOANamespace + "/" + testCAPOANamespace,
			},
		},
	}
	foreignSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      autoImportSecretName,
			Namespace: testCAPOANamespace,
			UID:       uuid.NewUUID(),
		},
		Data: map[string][]byte{autoImportSecretDataKey: []byte("foreign-kubeconfig")},
	}
	foreignOwner := metav1.NewControllerRef(
		foreignSecret, corev1.SchemeGroupVersion.WithKind("Secret"))
	foreignSecret.OwnerReferences = []metav1.OwnerReference{*foreignOwner}

	kubeClient := newCAPOATenantRegistrationClient(
		clusterDeployment, newCAPOAAdminKubeconfigSecret(), managedCluster, foreignSecret)
	reconciler := newCAPOATenantRegistrationReconciler(kubeClient)

	_, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testCAPOANamespace, Name: testCAPOANamespace},
	})
	if err == nil {
		t.Fatal("expected an error when a foreign auto-import secret already exists")
	}

	updatedSecret := &corev1.Secret{}
	if err := kubeClient.Get(ctx, types.NamespacedName{
		Namespace: testCAPOANamespace,
		Name:      autoImportSecretName,
	}, updatedSecret); err != nil {
		t.Fatalf("expected foreign auto-import secret: %v", err)
	}
	if string(updatedSecret.Data[autoImportSecretDataKey]) != "foreign-kubeconfig" {
		t.Errorf("expected foreign auto-import secret to remain unchanged, got %q",
			updatedSecret.Data[autoImportSecretDataKey])
	}
}

func TestCAPOATenantRegistrationAdoptsConsoleManagedCluster(t *testing.T) {
	ctx := context.Background()
	clusterDeployment := newInstalledCAPOAClusterDeployment()
	existingCluster := &ocmclusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: testCAPOANamespace,
			Annotations: map[string]string{
				capoaProvisionerAnnotation: capoaProvisionerValue,
			},
		},
	}
	kubeClient := newCAPOATenantRegistrationClient(
		clusterDeployment, newCAPOAAdminKubeconfigSecret(), existingCluster)
	reconciler := newCAPOATenantRegistrationReconciler(kubeClient)

	if _, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testCAPOANamespace, Name: testCAPOANamespace},
	}); err != nil {
		t.Fatalf("unexpected console adoption reconcile error: %v", err)
	}

	updatedCluster := &ocmclusterv1.ManagedCluster{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Name: testCAPOANamespace}, updatedCluster); err != nil {
		t.Fatalf("expected adopted ManagedCluster: %v", err)
	}
	if updatedCluster.Annotations[capoaRegistrationSourceAnnotation] !=
		testCAPOANamespace+"/"+testCAPOANamespace {
		t.Errorf("unexpected CAPOA source annotation: %#v", updatedCluster.Annotations)
	}
	if !updatedCluster.Spec.HubAcceptsClient {
		t.Error("expected adopted ManagedCluster to accept the client")
	}
}

func TestCAPOATenantRegistrationDoesNotRecreateAppliedImportSecret(t *testing.T) {
	ctx := context.Background()
	clusterDeployment := newInstalledCAPOAClusterDeployment()
	managedCluster := &ocmclusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: testCAPOANamespace,
			UID:  uuid.NewUUID(),
			Annotations: map[string]string{
				capoaRegistrationSourceAnnotation: testCAPOANamespace + "/" + testCAPOANamespace,
			},
		},
		Status: ocmclusterv1.ManagedClusterStatus{
			Conditions: []metav1.Condition{{
				Type:               managedClusterImportSucceededCondition,
				Status:             metav1.ConditionTrue,
				Reason:             "Imported",
				LastTransitionTime: metav1.Now(),
			}},
		},
	}
	kubeClient := newCAPOATenantRegistrationClient(
		clusterDeployment, newCAPOAAdminKubeconfigSecret(), managedCluster)
	reconciler := newCAPOATenantRegistrationReconciler(kubeClient)

	result, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testCAPOANamespace, Name: testCAPOANamespace},
	})
	if err != nil {
		t.Fatalf("unexpected import reconcile error: %v", err)
	}
	if result.RequeueAfter != capoaRegistrationRequeue {
		t.Fatalf("expected readiness requeue, got %+v", result)
	}
	if err := kubeClient.Get(ctx, types.NamespacedName{
		Namespace: testCAPOANamespace,
		Name:      autoImportSecretName,
	}, &corev1.Secret{}); err == nil {
		t.Error("expected the one-shot auto-import secret not to be recreated")
	}
}

func TestCAPOATenantRegistrationCleanupRemovesOCMResourcesBeforeFinalizer(t *testing.T) {
	ctx := context.Background()
	clusterDeployment := newInstalledCAPOAClusterDeployment()
	clusterDeployment.Finalizers = []string{capoaTenantRegistrationFinalizer}
	deletionTimestamp := metav1.NewTime(time.Now())
	clusterDeployment.DeletionTimestamp = &deletionTimestamp

	managedCluster := &ocmclusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: testCAPOANamespace,
			UID:  uuid.NewUUID(),
			Annotations: map[string]string{
				capoaRegistrationSourceAnnotation: testCAPOANamespace + "/" + testCAPOANamespace,
			},
		},
		Spec: ocmclusterv1.ManagedClusterSpec{HubAcceptsClient: true},
	}
	autoImportSecret := newControlledAutoImportSecret(managedCluster, "admin-kubeconfig")

	kubeClient := newCAPOATenantRegistrationClient(clusterDeployment, managedCluster, autoImportSecret)
	reconciler := newCAPOATenantRegistrationReconciler(kubeClient)
	request := reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testCAPOANamespace, Name: testCAPOANamespace},
	}

	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("unexpected cleanup reconcile error: %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("unexpected final cleanup reconcile error: %v", err)
	}

	if err := kubeClient.Get(ctx, types.NamespacedName{Name: testCAPOANamespace}, &ocmclusterv1.ManagedCluster{}); err == nil {
		t.Error("expected ManagedCluster to be deleted")
	}
	if err := kubeClient.Get(ctx, types.NamespacedName{
		Namespace: testCAPOANamespace,
		Name:      autoImportSecretName,
	}, &corev1.Secret{}); err == nil {
		t.Error("expected auto-import secret to be deleted")
	}
	if err := kubeClient.Get(ctx, request.NamespacedName, &hivev1.ClusterDeployment{}); err == nil {
		t.Error("expected ClusterDeployment finalizer to be removed")
	}
}

func TestCAPOATenantRegistrationCleanupPreservesForeignAutoImportSecret(t *testing.T) {
	ctx := context.Background()
	clusterDeployment := newInstalledCAPOAClusterDeployment()
	clusterDeployment.Finalizers = []string{capoaTenantRegistrationFinalizer}
	deletionTimestamp := metav1.NewTime(time.Now())
	clusterDeployment.DeletionTimestamp = &deletionTimestamp

	managedCluster := &ocmclusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: testCAPOANamespace,
			UID:  uuid.NewUUID(),
			Annotations: map[string]string{
				capoaRegistrationSourceAnnotation: testCAPOANamespace + "/" + testCAPOANamespace,
			},
		},
	}
	foreignAutoImportSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      autoImportSecretName,
			Namespace: testCAPOANamespace,
			UID:       uuid.NewUUID(),
		},
		Data: map[string][]byte{autoImportSecretDataKey: []byte("foreign-kubeconfig")},
	}
	foreignOwner := metav1.NewControllerRef(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "foreign-controller", UID: uuid.NewUUID()}},
		corev1.SchemeGroupVersion.WithKind("ConfigMap"))
	foreignAutoImportSecret.OwnerReferences = []metav1.OwnerReference{*foreignOwner}

	kubeClient := newCAPOATenantRegistrationClient(
		clusterDeployment, managedCluster, foreignAutoImportSecret)
	reconciler := newCAPOATenantRegistrationReconciler(kubeClient)
	request := reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testCAPOANamespace, Name: testCAPOANamespace},
	}

	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("unexpected cleanup reconcile error: %v", err)
	}
	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatalf("unexpected final cleanup reconcile error: %v", err)
	}

	preservedSecret := &corev1.Secret{}
	if err := kubeClient.Get(ctx, types.NamespacedName{
		Namespace: testCAPOANamespace,
		Name:      autoImportSecretName,
	}, preservedSecret); err != nil {
		t.Fatalf("expected foreign auto-import secret to remain: %v", err)
	}
	if string(preservedSecret.Data[autoImportSecretDataKey]) != "foreign-kubeconfig" {
		t.Errorf("expected foreign auto-import secret to remain unchanged, got %q",
			preservedSecret.Data[autoImportSecretDataKey])
	}
	if err := kubeClient.Get(ctx, request.NamespacedName, &hivev1.ClusterDeployment{}); err == nil {
		t.Error("expected ClusterDeployment finalizer to be removed")
	}
}

func TestCAPOATenantRegistrationFinalizerPatchUsesOptimisticLock(t *testing.T) {
	ctx := context.Background()
	clusterDeployment := newInstalledCAPOAClusterDeployment()
	clusterDeployment.Finalizers = []string{"hive"}
	kubeClient := newCAPOATenantRegistrationClient(clusterDeployment)
	reconciler := newCAPOATenantRegistrationReconciler(kubeClient)

	staleClusterDeployment := &hivev1.ClusterDeployment{}
	if err := kubeClient.Get(ctx, types.NamespacedName{
		Namespace: testCAPOANamespace,
		Name:      testCAPOANamespace,
	}, staleClusterDeployment); err != nil {
		t.Fatalf("expected ClusterDeployment: %v", err)
	}

	updatedClusterDeployment := staleClusterDeployment.DeepCopy()
	updatedClusterDeployment.Finalizers = nil
	if err := kubeClient.Update(ctx, updatedClusterDeployment); err != nil {
		t.Fatalf("unexpected concurrent update error: %v", err)
	}

	err := reconciler.ensureRegistrationFinalizer(ctx, staleClusterDeployment)
	if !apierrors.IsConflict(err) {
		t.Fatalf("expected a conflict from stale finalizer patch, got %v", err)
	}
}

func TestCAPOATenantRegistrationCleanupDoesNotTouchForeignManagedCluster(t *testing.T) {
	ctx := context.Background()
	clusterDeployment := newInstalledCAPOAClusterDeployment()
	clusterDeployment.Finalizers = []string{capoaTenantRegistrationFinalizer}
	deletionTimestamp := metav1.NewTime(time.Now())
	clusterDeployment.DeletionTimestamp = &deletionTimestamp

	foreignManagedCluster := &ocmclusterv1.ManagedCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name: testCAPOANamespace,
			UID:  uuid.NewUUID(),
		},
	}
	foreignAutoImportSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      autoImportSecretName,
			Namespace: testCAPOANamespace,
		},
		Data: map[string][]byte{autoImportSecretDataKey: []byte("foreign-kubeconfig")},
	}

	kubeClient := newCAPOATenantRegistrationClient(
		clusterDeployment, foreignManagedCluster, foreignAutoImportSecret)
	reconciler := newCAPOATenantRegistrationReconciler(kubeClient)

	_, err := reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testCAPOANamespace, Name: testCAPOANamespace},
	})
	if err != nil {
		t.Fatalf("unexpected foreign cleanup reconcile error: %v", err)
	}

	if err := kubeClient.Get(ctx, types.NamespacedName{
		Name: testCAPOANamespace,
	}, &ocmclusterv1.ManagedCluster{}); err != nil {
		t.Fatalf("expected foreign ManagedCluster to remain: %v", err)
	}
	if err := kubeClient.Get(ctx, types.NamespacedName{
		Namespace: testCAPOANamespace,
		Name:      autoImportSecretName,
	}, &corev1.Secret{}); err != nil {
		t.Fatalf("expected foreign auto-import secret to remain: %v", err)
	}
	if err := kubeClient.Get(ctx, types.NamespacedName{
		Namespace: testCAPOANamespace,
		Name:      testCAPOANamespace,
	}, &hivev1.ClusterDeployment{}); err == nil {
		t.Error("expected ClusterDeployment finalizer to be removed")
	}
}

func TestCAPOAClusterDeploymentPredicate(t *testing.T) {
	owned := newInstalledCAPOAClusterDeployment()
	unowned := newInstalledCAPOAClusterDeployment()
	unowned.OwnerReferences = nil
	notInstalled := newInstalledCAPOAClusterDeployment()
	notInstalled.Spec.Installed = false
	registered := unowned
	registered.Finalizers = []string{capoaTenantRegistrationFinalizer}
	reconciler := &CAPOATenantRegistrationReconciler{}

	if !isCAPOAClusterDeployment(owned) {
		t.Error("expected CAPOA-owned ClusterDeployment to match")
	}
	if isCAPOAClusterDeployment(unowned) {
		t.Error("expected unowned ClusterDeployment not to match")
	}
	if isReconcilableCAPOAClusterDeployment(notInstalled) {
		t.Error("expected uninstalled CAPOA ClusterDeployment not to be reconcilable")
	}
	if reconciler.shouldReconcile(notInstalled) {
		t.Error("expected uninstalled CAPOA ClusterDeployment not to reconcile")
	}
	if isCAPOAClusterDeployment(registered) {
		t.Error("expected ownership predicate to remain explicit")
	}
	if !isReconcilableCAPOAClusterDeployment(registered) {
		t.Error("expected previously registered ClusterDeployment to remain reconcilable")
	}
}

func containsString(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}
