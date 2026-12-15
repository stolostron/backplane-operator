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
	"fmt"
	"time"

	hivev1 "github.com/openshift/hive/apis/hive/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ocmclusterv1 "open-cluster-management.io/api/cluster/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	capoaTenantRegistrationFinalizer       = "multicluster-engine.operator.io/capoa-tenant-registration"
	capoaRegistrationSourceAnnotation      = "multicluster-engine.operator.io/capoa-cluster-deployment"
	capoaOwnerKind                         = "OpenshiftAssistedControlPlane"
	capoaOwnerGroup                        = "controlplane.cluster.x-k8s.io"
	autoImportSecretName                   = "auto-import-secret"
	autoImportSecretType                   = corev1.SecretType("auto-import/kubeconfig")
	autoImportSecretDataKey                = "kubeconfig"
	managedClusterImportSucceededCondition = "ManagedClusterImportSucceeded"
	capoaProvisionerAnnotation             = "cluster.open-cluster-management.io/provisioner"
	capoaProvisionerValue                  = "capoa-kubevirt"
	capoaRegistrationRequeue               = 10 * time.Second
)

// CAPOATenantRegistrationReconciler registers installed CAPOA tenants with ACM.
// It deliberately claims only Hive ClusterDeployments explicitly owned by an
// OpenshiftAssistedControlPlane. Other Hive deployments, including ClusterPool
// stock, are never claimed.
type CAPOATenantRegistrationReconciler struct {
	client.Client
	Recorder record.EventRecorder
}

func (r *CAPOATenantRegistrationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx).WithValues("clusterDeployment", req.NamespacedName)

	clusterDeployment := &hivev1.ClusterDeployment{}
	if err := r.Get(ctx, req.NamespacedName, clusterDeployment); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !r.shouldReconcile(clusterDeployment) {
		return ctrl.Result{}, nil
	}

	if !clusterDeployment.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(clusterDeployment, capoaTenantRegistrationFinalizer) {
			return ctrl.Result{}, nil
		}
		return r.cleanup(ctx, clusterDeployment)
	}

	if !clusterDeployment.Spec.Installed {
		return ctrl.Result{}, nil
	}

	if err := r.ensureRegistrationFinalizer(ctx, clusterDeployment); err != nil {
		return ctrl.Result{}, err
	}

	managedCluster, err := r.ensureManagedCluster(ctx, clusterDeployment)
	if err != nil {
		return ctrl.Result{}, err
	}

	if isManagedClusterReady(managedCluster) {
		logger.Info("CAPOA tenant is joined and available", "managedCluster", managedCluster.Name)
		return ctrl.Result{}, nil
	}

	if isManagedClusterImportApplied(managedCluster) {
		logger.Info("waiting for imported CAPOA tenant to join and become available",
			"managedCluster", managedCluster.Name)
		return ctrl.Result{RequeueAfter: capoaRegistrationRequeue}, nil
	}

	if err := r.ensureAutoImportSecret(ctx, clusterDeployment, managedCluster); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("waiting for CAPOA admin kubeconfig secret")
			return ctrl.Result{RequeueAfter: capoaRegistrationRequeue}, nil
		}
		return ctrl.Result{}, err
	}

	logger.Info("waiting for CAPOA tenant import", "managedCluster", managedCluster.Name)
	return ctrl.Result{RequeueAfter: capoaRegistrationRequeue}, nil
}

func (r *CAPOATenantRegistrationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("capoa-tenant-registration").
		For(
			&hivev1.ClusterDeployment{},
			builder.WithPredicates(predicate.NewPredicateFuncs(isReconcilableCAPOAClusterDeployment)),
		).
		Complete(r)
}

func (r *CAPOATenantRegistrationReconciler) shouldReconcile(clusterDeployment *hivev1.ClusterDeployment) bool {
	return (isCAPOAClusterDeployment(clusterDeployment) && clusterDeployment.Spec.Installed) ||
		controllerutil.ContainsFinalizer(clusterDeployment, capoaTenantRegistrationFinalizer)
}

func isCAPOAClusterDeployment(object client.Object) bool {
	clusterDeployment, ok := object.(*hivev1.ClusterDeployment)
	if !ok {
		return false
	}

	for _, ownerReference := range clusterDeployment.OwnerReferences {
		ownerGroupVersion, err := schema.ParseGroupVersion(ownerReference.APIVersion)
		if err != nil {
			continue
		}
		if ownerGroupVersion.Group == capoaOwnerGroup && ownerReference.Kind == capoaOwnerKind {
			return true
		}
	}
	return false
}

func isReconcilableCAPOAClusterDeployment(object client.Object) bool {
	clusterDeployment, ok := object.(*hivev1.ClusterDeployment)
	if !ok {
		return false
	}
	return (isCAPOAClusterDeployment(clusterDeployment) && clusterDeployment.Spec.Installed) ||
		controllerutil.ContainsFinalizer(clusterDeployment, capoaTenantRegistrationFinalizer)
}

func (r *CAPOATenantRegistrationReconciler) ensureRegistrationFinalizer(
	ctx context.Context,
	clusterDeployment *hivev1.ClusterDeployment,
) error {
	if controllerutil.ContainsFinalizer(clusterDeployment, capoaTenantRegistrationFinalizer) {
		return nil
	}

	patch := client.MergeFromWithOptions(
		clusterDeployment.DeepCopy(), client.MergeFromWithOptimisticLock{})
	controllerutil.AddFinalizer(clusterDeployment, capoaTenantRegistrationFinalizer)
	return r.Patch(ctx, clusterDeployment, patch)
}

func (r *CAPOATenantRegistrationReconciler) ensureManagedCluster(
	ctx context.Context,
	clusterDeployment *hivev1.ClusterDeployment,
) (*ocmclusterv1.ManagedCluster, error) {
	clusterName := clusterDeployment.Spec.ClusterName
	if clusterName == "" {
		return nil, fmt.Errorf("installed CAPOA ClusterDeployment %s/%s has no cluster name",
			clusterDeployment.Namespace, clusterDeployment.Name)
	}

	managedCluster := &ocmclusterv1.ManagedCluster{}
	err := r.Get(ctx, types.NamespacedName{Name: clusterName}, managedCluster)
	if apierrors.IsNotFound(err) {
		managedCluster = &ocmclusterv1.ManagedCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterName,
				Annotations: map[string]string{
					capoaRegistrationSourceAnnotation: clusterDeployment.Namespace + "/" + clusterDeployment.Name,
				},
			},
			Spec: ocmclusterv1.ManagedClusterSpec{
				HubAcceptsClient: true,
			},
		}
		if clusterDeployment.Status.APIURL != "" {
			managedCluster.Spec.ManagedClusterClientConfigs = []ocmclusterv1.ClientConfig{
				{URL: clusterDeployment.Status.APIURL},
			}
		}

		if err := r.Create(ctx, managedCluster); err != nil {
			return nil, err
		}
		r.recordEvent(clusterDeployment, managedCluster, "CAPOATenantRegistered",
			"Created ManagedCluster for installed CAPOA tenant")
		return managedCluster, nil
	}
	if err != nil {
		return nil, err
	}

	source := clusterDeployment.Namespace + "/" + clusterDeployment.Name
	existingSource := managedCluster.Annotations[capoaRegistrationSourceAnnotation]
	if existingSource != source &&
		(existingSource != "" ||
			managedCluster.Annotations[capoaProvisionerAnnotation] != capoaProvisionerValue) {
		return nil, fmt.Errorf("ManagedCluster %s is not owned by CAPOA ClusterDeployment %s/%s",
			clusterName, clusterDeployment.Namespace, clusterDeployment.Name)
	}

	patch := client.MergeFrom(managedCluster.DeepCopy())
	managedCluster.Spec.HubAcceptsClient = true
	if managedCluster.Annotations == nil {
		managedCluster.Annotations = map[string]string{}
	}
	managedCluster.Annotations[capoaRegistrationSourceAnnotation] = source
	if clusterDeployment.Status.APIURL != "" {
		managedCluster.Spec.ManagedClusterClientConfigs = []ocmclusterv1.ClientConfig{
			{URL: clusterDeployment.Status.APIURL},
		}
	} else {
		managedCluster.Spec.ManagedClusterClientConfigs = nil
	}
	if err := r.Patch(ctx, managedCluster, patch); err != nil {
		return nil, err
	}
	return managedCluster, nil
}

func (r *CAPOATenantRegistrationReconciler) ensureAutoImportSecret(
	ctx context.Context,
	clusterDeployment *hivev1.ClusterDeployment,
	managedCluster *ocmclusterv1.ManagedCluster,
) error {
	if clusterDeployment.Spec.ClusterMetadata == nil ||
		clusterDeployment.Spec.ClusterMetadata.AdminKubeconfigSecretRef.Name == "" {
		return apierrors.NewNotFound(
			corev1.Resource("secret"), "admin-kubeconfig")
	}

	adminSecretName := clusterDeployment.Spec.ClusterMetadata.AdminKubeconfigSecretRef.Name
	adminSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      adminSecretName,
		Namespace: clusterDeployment.Namespace,
	}, adminSecret); err != nil {
		return err
	}

	kubeconfig, err := kubeconfigFromSecret(adminSecret)
	if err != nil {
		return err
	}

	autoImportSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      autoImportSecretName,
			Namespace: managedCluster.Name,
		},
	}
	_, err = controllerutil.CreateOrPatch(ctx, r.Client, autoImportSecret, func() error {
		if autoImportSecret.UID != "" && !metav1.IsControlledBy(autoImportSecret, managedCluster) {
			return fmt.Errorf("auto-import secret %s/%s is not owned by ManagedCluster %s",
				autoImportSecret.Namespace, autoImportSecret.Name, managedCluster.Name)
		}
		autoImportSecret.Type = autoImportSecretType
		autoImportSecret.Data = map[string][]byte{
			autoImportSecretDataKey: kubeconfig,
		}
		ownerReference := metav1.NewControllerRef(
			managedCluster, ocmclusterv1.SchemeGroupVersion.WithKind("ManagedCluster"))
		ownerReference.BlockOwnerDeletion = nil
		autoImportSecret.OwnerReferences = []metav1.OwnerReference{*ownerReference}
		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

func kubeconfigFromSecret(secret *corev1.Secret) ([]byte, error) {
	for _, key := range []string{"kubeconfig", "value", "kubeconfig.yaml"} {
		if value, exists := secret.Data[key]; exists && len(value) > 0 {
			return value, nil
		}
	}
	return nil, fmt.Errorf("secret %s/%s does not contain a kubeconfig", secret.Namespace, secret.Name)
}

func isManagedClusterReady(managedCluster *ocmclusterv1.ManagedCluster) bool {
	if managedCluster == nil {
		return false
	}
	joined := meta.IsStatusConditionTrue(
		managedCluster.Status.Conditions, ocmclusterv1.ManagedClusterConditionJoined)
	available := meta.IsStatusConditionTrue(
		managedCluster.Status.Conditions, ocmclusterv1.ManagedClusterConditionAvailable)
	return joined && available
}

func isManagedClusterImportApplied(managedCluster *ocmclusterv1.ManagedCluster) bool {
	return meta.IsStatusConditionTrue(
		managedCluster.Status.Conditions, managedClusterImportSucceededCondition)
}

func (r *CAPOATenantRegistrationReconciler) cleanup(
	ctx context.Context,
	clusterDeployment *hivev1.ClusterDeployment,
) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx).WithValues(
		"clusterDeployment", client.ObjectKeyFromObject(clusterDeployment))

	clusterName := clusterDeployment.Spec.ClusterName
	if clusterName == "" {
		return ctrl.Result{}, r.removeRegistrationFinalizer(ctx, clusterDeployment)
	}

	managedCluster := &ocmclusterv1.ManagedCluster{}
	err := r.Get(ctx, types.NamespacedName{Name: clusterName}, managedCluster)
	if apierrors.IsNotFound(err) {
		if err := r.removeRegistrationFinalizer(ctx, clusterDeployment); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("CAPOA tenant registration cleanup complete", "managedCluster", clusterName)
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	if managedCluster.Annotations[capoaRegistrationSourceAnnotation] !=
		clusterDeployment.Namespace+"/"+clusterDeployment.Name {
		return ctrl.Result{}, r.removeRegistrationFinalizer(ctx, clusterDeployment)
	}

	autoImportSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      autoImportSecretName,
			Namespace: clusterName,
		},
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(autoImportSecret), autoImportSecret); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	} else if !metav1.IsControlledBy(autoImportSecret, managedCluster) {
		logger.Info("preserving auto-import secret owned by another controller",
			"managedCluster", clusterName)
	} else {
		if err := r.Delete(ctx, autoImportSecret); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		if err := r.Get(ctx, client.ObjectKeyFromObject(autoImportSecret), autoImportSecret); err == nil {
			logger.Info("waiting for auto-import secret deletion", "managedCluster", clusterName)
			return ctrl.Result{RequeueAfter: capoaRegistrationRequeue}, nil
		} else if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}

	if managedCluster.DeletionTimestamp.IsZero() {
		if err := r.Delete(ctx, managedCluster); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		r.recordEvent(clusterDeployment, managedCluster, "CAPOATenantDetaching",
			"Deleting ManagedCluster to clean OCM resources before tenant deletion")
	}

	logger.Info("waiting for OCM resource cleanup before removing CAPOA tenant",
		"managedCluster", managedCluster.Name)
	return ctrl.Result{RequeueAfter: capoaRegistrationRequeue}, nil
}

func (r *CAPOATenantRegistrationReconciler) removeRegistrationFinalizer(
	ctx context.Context,
	clusterDeployment *hivev1.ClusterDeployment,
) error {
	if !controllerutil.ContainsFinalizer(clusterDeployment, capoaTenantRegistrationFinalizer) {
		return nil
	}

	patch := client.MergeFromWithOptions(
		clusterDeployment.DeepCopy(), client.MergeFromWithOptimisticLock{})
	controllerutil.RemoveFinalizer(clusterDeployment, capoaTenantRegistrationFinalizer)
	return r.Patch(ctx, clusterDeployment, patch)
}

func (r *CAPOATenantRegistrationReconciler) recordEvent(
	clusterDeployment *hivev1.ClusterDeployment,
	managedCluster *ocmclusterv1.ManagedCluster,
	reason, message string,
) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(managedCluster, corev1.EventTypeNormal, reason,
		"%s for ClusterDeployment %s/%s", message, clusterDeployment.Namespace, clusterDeployment.Name)
}
