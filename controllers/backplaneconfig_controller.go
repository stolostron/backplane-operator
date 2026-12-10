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

// Package controllers implements the MultiClusterEngine operator reconciliation logic.
//
// This package orchestrates component deployment, status tracking, and lifecycle
// management for the MultiCluster Engine. It contains controllers for:
//   - MultiClusterEngine CR (main operator logic)
//   - BackplaneConfig CR (configuration management)
//   - Component status aggregation
//
// Controllers in this package follow the Kubernetes operator pattern using
// controller-runtime. Each controller implements reconciliation logic to
// ensure desired state matches actual state.
package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	backplanev1 "github.com/stolostron/backplane-operator/api/v1"
	"github.com/stolostron/backplane-operator/pkg/foundation"
	"github.com/stolostron/backplane-operator/pkg/messages"
	mcemetrics "github.com/stolostron/backplane-operator/pkg/metrics"
	"github.com/stolostron/backplane-operator/pkg/overrides"
	renderer "github.com/stolostron/backplane-operator/pkg/rendering"
	"github.com/stolostron/backplane-operator/pkg/status"
	"github.com/stolostron/backplane-operator/pkg/toggle"
	"github.com/stolostron/backplane-operator/pkg/utils"
	"github.com/stolostron/backplane-operator/pkg/version"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	clustermanager "open-cluster-management.io/api/operator/v1"

	configv1 "github.com/openshift/api/config/v1"
	hiveconfig "github.com/openshift/hive/apis/hive/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	semver "github.com/Masterminds/semver"
	pkgerrors "github.com/pkg/errors"
	monitorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
)

// MultiClusterEngineReconciler reconciles a MultiClusterEngine object
type MultiClusterEngineReconciler struct {
	Client           client.Client
	UncachedClient   client.Client
	CacheSpec        CacheSpec
	Scheme           *runtime.Scheme
	Images           map[string]string
	StatusManager    *status.StatusTracker
	Log              logr.Logger
	Recorder         record.EventRecorder
	UpgradeableCond  utils.Condition
	DeprecatedFields map[string]bool
	OLMVersion       string
}

const (
	requeuePeriod      = 15 * time.Second
	backplaneFinalizer = "finalizer.multicluster.openshift.io"

	trustBundleNameEnvVar  = "TRUSTED_CA_BUNDLE"
	defaultTrustBundleName = "trusted-ca-bundle"

	controlPlane = "backplane-operator"
)

var (
	log = logf.Log.WithName("reconcile")
)

// +kubebuilder:rbac:groups=multicluster.openshift.io,resources=multiclusterengines,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=multicluster.openshift.io,resources=multiclusterengines/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=multicluster.openshift.io,resources=multiclusterengines/finalizers,verbs=update
// +kubebuilder:rbac:groups=apiextensions.k8s.io;rbac.authorization.k8s.io;"";apps,resources=deployments;serviceaccounts;customresourcedefinitions;clusterrolebindings;clusterroles,verbs=get;create;update;list
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;create;update;list;watch;delete;patch
// +kubebuilder:rbac:groups="discovery.open-cluster-management.io",resources=discoveryconfigs,verbs=get
// +kubebuilder:rbac:groups="discovery.open-cluster-management.io",resources=discoveryconfigs,verbs=list
// +kubebuilder:rbac:groups="discovery.open-cluster-management.io",resources=discoveryconfigs;discoveredclusters,verbs=create;get;list;watch;update;delete;deletecollection;patch;approve;escalate;bind
// +kubebuilder:rbac:groups=config.openshift.io,resources=apiservers;clusterversions;consoles,verbs=get;list;watch;
// +kubebuilder:rbac:groups=console.openshift.io,resources=consoleplugins;consolequickstarts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=operator.openshift.io,resources=consoles,verbs=get;list;watch;update;patch

// AgentServiceConfig webhook delete check
// +kubebuilder:rbac:groups=agent-install.openshift.io,resources=agentserviceconfigs,verbs=get;list;watch

// ClusterManager RBAC
// +kubebuilder:rbac:groups="",resources=configmaps;configmaps/status;namespaces;serviceaccounts;services;secrets,verbs=create;get;list;update;watch;patch;delete
// +kubebuilder:rbac:groups="",resources=nodes;endpoints,verbs=get;list;watch
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create
// +kubebuilder:rbac:groups="";events.k8s.io,resources=events,verbs=create;update;patch
// +kubebuilder:rbac:groups=apps,resources=deployments;replicasets,verbs=create;get;list;update;watch;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings;rolebindings,verbs=create;get;list;update;watch;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;roles,verbs=create;get;list;update;watch;patch;delete;escalate;bind
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=create;get;list;update;watch;patch;delete
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions/status,verbs=update;patch
// +kubebuilder:rbac:groups=apiregistration.k8s.io,resources=apiservices,verbs=create;get;list;update;watch;patch;delete
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingwebhookconfigurations;mutatingwebhookconfigurations,verbs=create;get;list;update;watch;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=create;get;list;patch;update;delete
// +kubebuilder:rbac:groups=operator.open-cluster-management.io,resources=clustermanagers,verbs=create;get;list;watch;update;delete;patch
// +kubebuilder:rbac:groups=operator.open-cluster-management.io,resources=clustermanagers/status,verbs=update;patch
// +kubebuilder:rbac:groups=imageregistry.open-cluster-management.io,resources=managedclusterimageregistries;managedclusterimageregistries/status,verbs=approve;bind;create;delete;deletecollection;escalate;get;list;patch;update;watch
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io;agent.open-cluster-management.io;operator.open-cluster-management.io,resources=klusterletaddonconfigs;managedclusters;multiclusterhubs,verbs=get;list;watch;create;delete;watch;update;patch
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclustersets/join,verbs=create
// +kubebuilder:rbac:groups=migration.k8s.io,resources=storageversionmigrations,verbs=create;get;list;update;patch;watch;delete
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=create;get;list;update;patch;watch;delete
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups=addon.open-cluster-management.io,resources=clustermanagementaddons;clustermanagementaddons/finalizers;managedclusteraddons;managedclusteraddons/finalizers;managedclusteraddons/status,verbs=create;get;list;update;patch;watch;delete;deletecollection
// +kubebuilder:rbac:groups=addon.open-cluster-management.io,resources=addondeploymentconfigs,verbs=get;list;watch;
// +kubebuilder:rbac:groups=addon.open-cluster-management.io,resources=addontemplates,verbs=get;list;delete
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=placements,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=addonplacementscores,verbs=create;get;list;update;patch;watch;delete;deletecollection
// +kubebuilder:rbac:groups=proxy.open-cluster-management.io,resources=managedproxyconfigurations,verbs=create;get;list;update;patch;watch;delete;deletecollection
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclustersetbindings,verbs=create;get;list;update;patch;watch;delete;deletecollection
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclustersets/bind,verbs=create

// Hive RBAC
// +kubebuilder:rbac:groups="hive.openshift.io",resources=hiveconfigs,verbs=get;create;update;delete;list;watch
// +kubebuilder:rbac:groups="hive.openshift.io",resources=clusterdeployments;clusterpools;clusterclaims;machinepools,verbs=approve;bind;create;delete;deletecollection;escalate;get;list;patch;update;watch

// CLC RBAC
// +kubebuilder:rbac:groups="internal.open-cluster-management.io",resources="managedclusterinfos",verbs=get;list;watch
// +kubebuilder:rbac:groups="config.openshift.io";"authentication.k8s.io",resources=clusterversions;tokenreviews,verbs=get;create
// +kubebuilder:rbac:groups="register.open-cluster-management.io",resources=managedclusters/accept,verbs=update
// +kubebuilder:rbac:groups="tower.ansible.com";"";"batch",resources=ansiblejobs;jobs;secrets;serviceaccounts,verbs=create
// +kubebuilder:rbac:groups="tower.ansible.com";"";"batch",resources=ansiblejobs;jobs;clusterdeployments;serviceaccounts;machinepools,verbs=get
// +kubebuilder:rbac:groups="action.open-cluster-management.io",resources=managedclusteractions,verbs=get;create;update;delete
// +kubebuilder:rbac:groups="cluster.open-cluster-management.io",resources=clustercurators;clustercurators/status,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups="config.open-cluster-management.io",resources=klusterletconfigs,verbs=create;delete;get;list;patch;update;watch
// +kubebuilder:rbac:groups="operators.coreos.com",resources=subscriptions,verbs=get;list;watch
// +kubebuilder:rbac:groups="olm.operatorframework.io",resources=clusterextensions,verbs=get;list;watch
// +kubebuilder:rbac:groups="operators.coreos.com",resources=operatorconditions,verbs=create;get;list;patch;update;delete;watch
// +kubebuilder:rbac:groups="",resources=serviceaccounts/token,verbs=create
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenrequests,verbs=create

// InternalEngineComponent
// +kubebuilder:rbac:groups="multicluster.openshift.io",resources="internalenginecomponents",verbs=create;get;delete;patch;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *MultiClusterEngineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (retRes ctrl.Result, retErr error) {
	r.Log = log
	r.Log.Info("Reconciling MultiClusterEngine")

	// Fetch the BackplaneConfig instance
	backplaneConfig, err := r.getBackplaneConfig(ctx, req)
	if err != nil && !apierrors.IsNotFound(err) {
		// Unknown error. Requeue
		r.Log.Info("Failed to fetch backplaneConfig")
		return ctrl.Result{}, err
	} else if err != nil && apierrors.IsNotFound(err) {
		// BackplaneConfig deleted or not found.
		// Clean up any published Prometheus metrics for this MCE instance
		// (covers the case where a finalizer was removed before deletion).
		mcemetrics.DeleteMCEMetrics(req.Name)
		// Return and don't requeue
		return ctrl.Result{}, nil
	}

	// Snapshot the previous components so the deferred metrics block can
	// compare Type+Status and carry over unchanged LastTransitionTime values
	// (many status reporters rebuild LastTransitionTime with metav1.Now() on
	// every Status() call, which would otherwise cause the timestamp gauge to
	// advance on every reconcile even when nothing actually changed).
	previousComponents := make(map[string]backplanev1.ComponentCondition, len(backplaneConfig.Status.Components))
	for _, c := range backplaneConfig.Status.Components {
		previousComponents[c.Name+"/"+c.Kind] = c
	}

	// Snapshot the previous conditions for the same carry-over treatment.
	// setCondition / NewCondition always stamp metav1.Now(), so condition
	// timestamps would advance on every reconcile (e.g. paused reconcile
	// sets Progressing→True then restores it to Unknown, producing two
	// fresh timestamps even though the final state is unchanged).
	previousConditions := make(map[backplanev1.MultiClusterEngineConditionType]backplanev1.MultiClusterEngineCondition, len(backplaneConfig.Status.Conditions))
	for _, c := range backplaneConfig.Status.Conditions {
		previousConditions[c.Type] = c
	}

	// reset the status conditions for failures that has occurred in previous iterations.
	backplaneConfig.Status.Conditions = status.FilterOutConditionWithSubString(backplaneConfig.Status.Conditions,
		backplanev1.MultiClusterEngineComponentFailure)

	// Check if any deprecated fields are present within the backplaneConfig spec.
	r.CheckDeprecatedFieldUsage(backplaneConfig)

	// reset status manager
	r.StatusManager.Reset("")
	for _, c := range backplaneConfig.Status.Conditions {
		r.StatusManager.AddCondition(c)
	}

	// Check for externally managed components and add warning condition
	r.checkExternallyManagedComponents(backplaneConfig)

	// Check to see if upgradeable
	r.StatusManager.AddCondition(status.NewCondition(backplanev1.MultiClusterEngineProgressing, metav1.ConditionTrue,
		status.WaitingForResourceReason, "Setting the operator"))

	upgrade := false
	if utils.DeployOnOCP() {
		upgrade, err = r.setOperatorUpgradeableStatus(ctx, backplaneConfig)
		if err != nil {
			r.Log.Error(err, "Trouble with Upgradable Operator Condition")
			r.StatusManager.AddCondition(status.NewCondition(backplanev1.MultiClusterEngineProgressing,
				metav1.ConditionFalse, status.RequirementsNotMetReason, err.Error()))
		}
	}

	defer func() {
		r.Log.Info("Updating status")
		backplaneConfig.Status = r.StatusManager.ReportStatus(*backplaneConfig)

		// Carry over LastTransitionTime from the previous status snapshot
		// when a component's Type and Status are unchanged, so the
		// persisted status (and the timestamp gauge) reflects real
		// transitions rather than advancing on every reconcile (many
		// Status() reporters rebuild with metav1.Now() unconditionally).
		// This runs BEFORE Status().Update() so corrected timestamps are
		// persisted and survive into the next reconcile's snapshot.
		//
		// Applied uniformly to ALL component kinds.  For Deployment-sourced
		// components, the source LastTransitionTime from the Deployment's
		// conditions is authoritative; but when Type+Status are unchanged
		// the carried-over value is identical, so it is safe to apply
		// carry-over unconditionally.
		for i := range backplaneConfig.Status.Components {
			c := &backplaneConfig.Status.Components[i]
			key := c.Name + "/" + c.Kind
			if prev, ok := previousComponents[key]; ok &&
				prev.Type == c.Type &&
				prev.Status == c.Status {
				c.LastTransitionTime = prev.LastTransitionTime
			}
		}

		// Same carry-over for condition timestamps.  NewCondition always
		// stamps metav1.Now(), so without this correction every reconcile
		// would advance condition timestamps even when Type+Status are
		// unchanged (e.g. paused reconcile cycles).
		for i := range backplaneConfig.Status.Conditions {
			cond := &backplaneConfig.Status.Conditions[i]
			if prev, ok := previousConditions[cond.Type]; ok &&
				prev.Status == cond.Status {
				cond.LastTransitionTime = prev.LastTransitionTime
			}
		}

		err := r.Client.Status().Update(ctx, backplaneConfig)
		if backplaneConfig.Status.Phase != backplanev1.MultiClusterEnginePhaseAvailable && !utils.IsPaused(backplaneConfig) {
			retRes = ctrl.Result{RequeueAfter: requeuePeriod}
		}

		if err != nil {
			if apierrors.IsConflict(err) {
				// Error from object being modified is normal behavior and should not be treated like an error
				r.Log.Info("Failed to update status", "Reason", "Object has been modified")
				retRes = ctrl.Result{RequeueAfter: requeuePeriod}
			} else {
				retErr = err
			}
		} else if backplaneConfig.GetDeletionTimestamp() == nil {
			// Publish Prometheus metrics after a successful status update,
			// but skip when the MCE is being deleted (DeleteMCEMetrics runs below).
			mcemetrics.SetMCEPhase(backplaneConfig.Name, backplaneConfig.Status.Phase)
			mcemetrics.SetMCEComponentMetrics(backplaneConfig.Name, backplaneConfig.Status.Components)
			mcemetrics.SetMCEReadyAndConditions(backplaneConfig.Name, backplaneConfig.Status.Phase, backplaneConfig.Status.Conditions)

			// Timestamp gauges use the already-corrected persisted values.
			mcemetrics.SetMCEComponentTimestamps(backplaneConfig.Name, backplaneConfig.Status.Components)

			mcemetrics.SetMCEConditionTimestamps(backplaneConfig.Name, backplaneConfig.Status.Conditions)

			// Only bump the reconcile timestamp when the reconcile itself
			// succeeded (retErr == nil). A reconcile that fails but whose
			// status update succeeds should NOT advance this gauge.
			if retErr == nil {
				mcemetrics.SetMCEReconcileTimestamp(backplaneConfig.Name)
			}
		}
	}()

	// If deletion detected, finalize backplane config
	if backplaneConfig.GetDeletionTimestamp() != nil {
		// Clean up Prometheus metrics for this MCE instance.
		mcemetrics.DeleteMCEMetrics(backplaneConfig.Name)

		if controllerutil.ContainsFinalizer(backplaneConfig, backplaneFinalizer) {
			result, err := r.finalizeBackplaneConfig(ctx, backplaneConfig) // returns all errors
			if err != nil {
				r.Log.Info(err.Error())
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
			r.Log.Info(fmt.Sprintf("Result returned from finalizeBackplaneConfig: %v", result))
			if result != (ctrl.Result{}) {
				return result, nil
			}

			r.Log.Info("all subcomponents have been finalized successfully - removing finalizer")
			controllerutil.RemoveFinalizer(backplaneConfig, backplaneFinalizer)
			if err := r.Client.Update(ctx, backplaneConfig); err != nil {
				return ctrl.Result{}, err
			}
		}

		return ctrl.Result{}, nil // Object finalized successfully
	}

	// Add finalizer for this CR
	if !controllerutil.ContainsFinalizer(backplaneConfig, backplaneFinalizer) {
		controllerutil.AddFinalizer(backplaneConfig, backplaneFinalizer)
		if err := r.Client.Update(ctx, backplaneConfig); err != nil {
			return ctrl.Result{}, err
		}
	}

	var result ctrl.Result
	// componentResult holds a requeue requested by component reconciliation so
	// completion is not reported while component work is still pending.
	var componentResult ctrl.Result

	result, err = r.setDefaults(ctx, backplaneConfig)
	if result != (ctrl.Result{}) {
		return ctrl.Result{}, err
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	/*----------------------------------------------------------------
	// Deprecated Resource Cleanup
	//
	// This section handles the cleanup of deprecated or legacy resources
	// that were created in previous versions of ACM, ensuring they are removed
	// during an upgrade to prevent conflicts or redundancy.
	//
	// Version History:
	// - ACM 2.12: Hypershift changed the chart name from "hypershift-preview" to "hypershift",
	//   which impacted the removal of associated resources like ClusterRole and
	//   ClusterRoleBinding. Therefore, we need to explicitly clean up the resources
	//   associated with the "hypershift-preview" chart.
	//
	// - >= ACM 2.12.3, IBIO introduced a new service and validating webhook configuration
	//   for their component. Therefore, we need to clean up resources associated with their older Service.
	//
	// Future Versions:
	// - In future versions, ensure that each component has a unique service and webhook name to
	//   avoid similar issues with overlapping resources.
	//
	// - Any additional deprecated resources or changes in the future should also be
	//   addressed in this section to ensure a smooth upgrade process.
	//----------------------------------------------------------------*/
	for _, obj := range r.GetDeprecatedResources(backplaneConfig) {
		if result, err := r.EnsureDeprecatedResourceCleanup(ctx, obj); (result != ctrl.Result{}) || err != nil {
			return result, err
		}
	}

	// Clean up versioned managed-serviceaccount AddOnTemplates
	if result, err := r.CleanupVersionedAddOnTemplates(ctx, backplaneConfig); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	if !utils.ShouldIgnoreOCPVersion(backplaneConfig) && utils.DeployOnOCP() {
		currentOCPVersion, err := r.getClusterVersion(ctx)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to detect clusterversion: %w", err)
		}

		if err := version.ValidOCPVersion(currentOCPVersion); err != nil {
			r.StatusManager.AddCondition(status.NewCondition(backplanev1.MultiClusterEngineProgressing,
				metav1.ConditionFalse, status.RequirementsNotMetReason, err.Error()))
			return ctrl.Result{}, err
		}
	}

	result, err = r.validateNamespace(ctx, backplaneConfig)
	if result != (ctrl.Result{}) {
		return ctrl.Result{}, err
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	/*
		In MCE 2.4, we need to ensure that the openshift.io/cluster-monitoring is added to the same namespace as the
		MultiClusterEngine to avoid conflicts with the openshift-* namespace when deploying PrometheusRules and
		ServiceMonitors in ACM and MCE.
	*/
	_, err = r.ensureOpenShiftNamespaceLabel(ctx, backplaneConfig)
	if err != nil {
		r.Log.Error(err, fmt.Sprintf("Failed to add to %s label to namespace: %s", utils.OpenShiftClusterMonitoringLabel,
			backplaneConfig.Spec.TargetNamespace))
		return ctrl.Result{}, err
	}

	result, err = r.validateImagePullSecret(ctx, backplaneConfig)
	if result != (ctrl.Result{}) {
		return ctrl.Result{}, err
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	// Attempt to retrieve image overrides from environmental variables.
	imageOverrides := overrides.GetOverridesFromEnv(overrides.OperandImagePrefix)

	// If no overrides found using OperandImagePrefix, attempt to retrieve using OSBSImagePrefix.
	if len(imageOverrides) == 0 {
		imageOverrides = overrides.GetOverridesFromEnv(overrides.OSBSImagePrefix)
	}

	// Check if no image overrides were found using either prefix.
	if len(imageOverrides) == 0 {
		r.Log.Error(err, "Could not get map of image overrides")

		// If images are not set from environmental variables, fail
		r.StatusManager.AddCondition(status.NewCondition(backplanev1.MultiClusterEngineProgressing,
			metav1.ConditionFalse, status.RequirementsNotMetReason, "No image references defined in deployment"))

		return ctrl.Result{}, errors.New(
			"no image references exist. images must be defined as environment variables")
	}

	// Apply image repository override from annotation if present.
	if imageRepo := utils.GetImageRepository(backplaneConfig); imageRepo != "" {
		r.Log.Info("Overriding Image Repository from annotation 'imageRepository'")
		imageOverrides = utils.OverrideImageRepository(imageOverrides, imageRepo)
	}

	// Check for developer overrides in configmap.
	if cmName := utils.GetImageOverridesConfigmapName(backplaneConfig); cmName != "" {
		imageOverrides, err = overrides.GetOverridesFromConfigmap(r.Client, imageOverrides,
			utils.OperatorNamespace(), cmName, false)

		if err != nil {
			r.Log.Error(err, fmt.Sprintf("Failed to find image override configmap: %s/%s",
				utils.OperatorNamespace(), cmName))

			r.StatusManager.AddCondition(status.NewCondition(backplanev1.MultiClusterEngineProgressing,
				metav1.ConditionFalse, status.RequirementsNotMetReason,
				fmt.Sprintf("Issue building image references: %s", err.Error())))

			return ctrl.Result{}, err
		}
	}

	// Update cache with image overrides and related information.
	r.CacheSpec.ImageOverrides = imageOverrides
	r.CacheSpec.ImageRepository = utils.GetImageRepository(backplaneConfig)
	r.CacheSpec.ImageOverridesCM = utils.GetImageOverridesConfigmapName(backplaneConfig)

	// Attempt to retrieve template overrides from environmental variables.
	templateOverrides := overrides.GetOverridesFromEnv(overrides.TemplateOverridePrefix)

	// Check for developer overrides in configmap
	if toConfigmapName := utils.GetTemplateOverridesConfigmapName(backplaneConfig); toConfigmapName != "" {
		templateOverrides, err = overrides.GetOverridesFromConfigmap(r.Client, templateOverrides,
			utils.OperatorNamespace(), toConfigmapName, true)

		if err != nil {
			r.Log.Error(err, fmt.Sprintf("Failed to find template override configmap: %s/%s",
				utils.OperatorNamespace(), toConfigmapName))

			return ctrl.Result{}, err
		}
	}

	// Update cache with template overrides and related information.
	r.CacheSpec.TemplateOverrides = templateOverrides
	r.CacheSpec.TemplateOverridesCM = utils.GetTemplateOverridesConfigmapName(backplaneConfig)

	// Do not reconcile objects if this instance of mce is labeled "paused"
	if utils.IsPaused(backplaneConfig) {
		r.Log.Info("MultiClusterEngine reconciliation is paused. Nothing more to do.")

		cond := status.NewCondition(
			backplanev1.MultiClusterEngineProgressing,
			metav1.ConditionUnknown,
			status.PausedReason,
			"Multiclusterengine is paused",
		)
		r.StatusManager.AddCondition(cond)
		return ctrl.Result{}, nil
	}

	var crdsDir string
	if val, ok := os.LookupEnv("UNIT_TEST"); ok && val == "true" {
		crdsDir = "test/unit-test-crds"
	} else {
		crdsDir = "pkg/templates/crds"
	}

	// Collect CRD directories to exclude from rendering
	// 1. Externally managed components - CRDs owned by external operators
	externallyManagedCRDDirs := r.getExternallyManagedCRDSkipDirectories(backplaneConfig)

	// 2. Disabled components - prevents CRD updates for disabled features
	disabledComponentCRDDirs := r.getDisabledComponentCRDSkipDirectories(backplaneConfig)

	// 3. Platform-specific variants - ensures only the appropriate variant (OCP or K8s) is deployed
	platformSpecificCRDDirs := r.getPlatformSpecificCRDSkipDirectories()

	// Merge all skip lists and deduplicate using a map
	dirMap := make(map[string]bool)
	for _, dir := range externallyManagedCRDDirs {
		dirMap[dir] = true
	}
	for _, dir := range disabledComponentCRDDirs {
		dirMap[dir] = true
	}
	for _, dir := range platformSpecificCRDDirs {
		dirMap[dir] = true
	}

	// Convert merged skip list back to slice for rendering
	mergedSkipCRDDirs := []string{}
	for dir := range dirMap {
		mergedSkipCRDDirs = append(mergedSkipCRDDirs, dir)
	}

	crds, errs := renderer.RenderCRDs(crdsDir, backplaneConfig, mergedSkipCRDDirs)
	if len(errs) > 0 {
		for _, err := range errs {
			return result, err
		}
	}

	// Apply ALL CRDs with retry logic
	for i := range crds {
		retryErr := ensureCRDWithRetry(ctx, r.Client, crds[i])
		if retryErr != nil {
			r.Log.Error(retryErr, "Failed to apply CRD", "CRD", crds[i].GetName())
			return result, retryErr
		}
	}

	result, err = r.DeployAlwaysSubcomponents(ctx, backplaneConfig)
	if err != nil {
		cond := status.NewCondition(
			backplanev1.MultiClusterEngineProgressing,
			metav1.ConditionUnknown,
			status.DeployFailedReason,
			err.Error(),
		)
		r.StatusManager.AddCondition(cond)
		return result, err
	}
	if result != (ctrl.Result{}) {
		componentResult = result
	}

	result, err = r.ensureToggleableComponents(ctx, backplaneConfig)
	if err != nil {
		return result, err
	}
	if result != (ctrl.Result{}) {
		componentResult = result
	}

	/*
		Ensure NetworkPolicies for MCE components. This implements a create-once pattern where
		MCE creates initial NetworkPolicy resources. Operand teams then adopt and manage these
		policies. MCE does not continuously reconcile after creation.
	*/
	result, err = r.ensureNetworkPolicies(ctx, backplaneConfig)
	if result != (ctrl.Result{}) || err != nil {
		if err != nil {
			r.Log.Error(err, "Failed to ensure NetworkPolicies")
		}
		return result, err
	}

	result, err = r.createTrustBundleConfigmap(ctx, backplaneConfig)
	if err != nil {
		return result, err
	}

	if utils.DeployOnOCP() {
		result, err = r.createMetricsService(ctx, backplaneConfig)
		if err != nil {
			return result, err
		}

		result, err = r.createMetricsServiceMonitor(ctx, backplaneConfig)
		if err != nil {
			return result, err
		}
	}
	result, err = r.ensureRemovalsGone(backplaneConfig)
	if err != nil {
		return result, err
	}
	if result != (ctrl.Result{}) {
		componentResult = result
	}

	if upgrade {
		return ctrl.Result{Requeue: true}, nil
	}

	// Do not report completion or advance the observed generation while a
	// component has requested a requeue.
	if componentResult != (ctrl.Result{}) {
		return componentResult, nil
	}

	// The pass completed successfully, so the status reflects the latest spec.
	backplaneConfig.Status.ObservedGeneration = backplaneConfig.Generation

	r.StatusManager.AddCondition(status.NewCondition(backplanev1.MultiClusterEngineProgressing, metav1.ConditionTrue,
		status.DeploySuccessReason, "All components deployed"))

	r.Recorder.Event(backplaneConfig, corev1.EventTypeNormal, "ReconcileComplete",
		"All components reconciled successfully")
	r.Log.Info("Reconcile completed. Requeuing after " + utils.ShortRefreshInterval.String())
	return ctrl.Result{RequeueAfter: utils.ShortRefreshInterval}, nil
}

// This function set the operator condition created by OLM to either allow or disallow upgrade based on whether X.Y desired version matches current version
// It returns an error as well as Boolean determining whether or not the reconcile needs to be rerun in order to update status

func (r *MultiClusterEngineReconciler) setOperatorUpgradeableStatus(ctx context.Context, m *backplanev1.MultiClusterEngine) (bool, error) {
	// Temporary variable
	var upgradeable bool

	// Checking to see if the current version of the MCE matches the desired to determine if we are in an upgrade scenario
	// If the current version doesn't exist, we are currently in a install which will also not allow it to upgrade
	parts1 := strings.Split(m.Status.CurrentVersion, ".")
	parts2 := strings.Split(version.Version, ".")

	if parts1[0] == parts2[0] && parts1[1] == parts2[1] {
		upgradeable = true
	} else {
		upgradeable = false
	}

	// 	These messages are drawn from operator condition
	// Right now, they just indicate between upgrading and not
	msg := utils.UpgradeableAllowMessage
	status := metav1.ConditionTrue
	reason := utils.UpgradeableAllowReason

	// 	The condition is the only field that affects whether or not we can upgrade
	// The rest are just status info
	if !upgradeable {
		status = metav1.ConditionFalse
		reason = utils.UpgradeableUpgradingReason
		msg = utils.UpgradeableUpgradingMessage

	}
	// This error should only occur if the operator condition does not exist for some reason
	// We will return true so that we re-reconcile on the failed update of the operator condition
	// Only set OperatorCondition for OLM v0
	if r.OLMVersion == "v0" {
		if err := r.UpgradeableCond.Set(ctx, status, reason, msg); err != nil {
			return true, err
		}
	}

	if !upgradeable {
		return true, nil
	} else {
		return false, nil
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *MultiClusterEngineReconciler) SetupWithManager(mgr ctrl.Manager) error {
	mceBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&backplanev1.MultiClusterEngine{}).
		WithEventFilter(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.LabelChangedPredicate{},
			predicate.AnnotationChangedPredicate{})).
		Watches(&appsv1.Deployment{},
			handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &backplanev1.MultiClusterEngine{}),
		).
		Watches(&hiveconfig.HiveConfig{}, &handler.Funcs{
			DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[client.Object],
				q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				labels := e.Object.GetLabels()
				q.Add(reconcile.Request{NamespacedName: types.NamespacedName{
					Name: labels["backplaneconfig.name"],
				}})
			},
		}, builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&clustermanager.ClusterManager{}, &handler.Funcs{
			DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[client.Object],
				q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				labels := e.Object.GetLabels()
				q.Add(reconcile.Request{NamespacedName: types.NamespacedName{
					Name: labels["backplaneconfig.name"],
				}})
			},
			UpdateFunc: func(ctx context.Context, e event.TypedUpdateEvent[client.Object],
				q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				labels := e.ObjectOld.GetLabels()
				q.Add(reconcile.Request{NamespacedName: types.NamespacedName{
					Name: labels["backplaneconfig.name"],
				}})
			},
		}, builder.WithPredicates(predicate.LabelChangedPredicate{}))

	if utils.DeployOnOCP() {
		mceBuilder.Watches(&monitorv1.ServiceMonitor{}, &handler.Funcs{
			DeleteFunc: func(ctx context.Context, e event.TypedDeleteEvent[client.Object],
				q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				labels := e.Object.GetLabels()
				if label, ok := labels["backplaneconfig.name"]; ok {
					q.Add(reconcile.Request{NamespacedName: types.NamespacedName{
						Name: label,
					}})
				}
			},
		}, builder.WithPredicates(predicate.LabelChangedPredicate{})).
			Watches(&configv1.ClusterVersion{},
				handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, a client.Object) []reconcile.Request {
					req := []reconcile.Request{}
					multiclusterengineList := &backplanev1.MultiClusterEngineList{}
					if err := r.Client.List(ctx, multiclusterengineList); err == nil && len(multiclusterengineList.Items) > 0 {
						for _, mce := range multiclusterengineList.Items {
							tmpreq := reconcile.Request{
								NamespacedName: types.NamespacedName{
									Name: mce.GetName(),
								},
							}
							req = append(req, tmpreq)
						}
					}
					return req
				}))
	}

	return mceBuilder.Complete(r)
}

// createTrustBundleConfigmap creates a configmap that will be injected with the
// trusted CA bundle for use with the OCP cluster wide proxy
func (r *MultiClusterEngineReconciler) createTrustBundleConfigmap(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	// Get Trusted Bundle configmap name
	trustBundleName := defaultTrustBundleName
	trustBundleNamespace := mce.Spec.TargetNamespace
	if name, ok := os.LookupEnv(trustBundleNameEnvVar); ok && name != "" {
		trustBundleName = name
	}
	namespacedName := types.NamespacedName{
		Name:      trustBundleName,
		Namespace: trustBundleNamespace,
	}

	// Check if configmap exists
	cm := &corev1.ConfigMap{}
	err := r.Client.Get(ctx, namespacedName, cm)
	if err != nil && !apierrors.IsNotFound(err) {
		// Unknown error. Requeue
		log.Info(fmt.Sprintf("error while getting trust bundle configmap %s: %s", trustBundleName, err))
		return ctrl.Result{}, err
	} else if err == nil {
		// configmap exists
		return ctrl.Result{}, nil
	}

	// Create configmap
	cm = &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      trustBundleName,
			Namespace: trustBundleNamespace,
			Labels: map[string]string{
				"config.openshift.io/inject-trusted-cabundle": "true",
			},
		},
	}
	err = ctrl.SetControllerReference(mce, cm, r.Scheme)
	if err != nil {
		return ctrl.Result{}, pkgerrors.Wrapf(
			err, "Error setting controller reference on trust bundle configmap %s",
			trustBundleName,
		)
	}
	log.Info(fmt.Sprintf("creating trust bundle configmap %s: %s", trustBundleNamespace, trustBundleName))
	err = r.Client.Create(ctx, cm)
	if err != nil {
		// Error creating configmap
		log.Info(fmt.Sprintf("error creating trust bundle configmap %s: %s", trustBundleName, err))
		return ctrl.Result{}, err
	}
	// Configmap created successfully
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) createMetricsService(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	const Port = 8080

	sName := utils.MCEOperatorMetricsServiceName
	sNamespace := mce.Spec.TargetNamespace

	namespacedName := types.NamespacedName{
		Name:      sName,
		Namespace: sNamespace,
	}

	// Check if service exists
	if err := r.Client.Get(ctx, namespacedName, &corev1.Service{}); err != nil {
		if !apierrors.IsNotFound(err) {
			// Unknown error. Requeue
			log.Error(err, fmt.Sprintf("error while getting multicluster-engine metrics service: %s/%s",
				sNamespace, sName))
			return ctrl.Result{}, err
		}

		// Create metrics service
		s := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      sName,
				Namespace: sNamespace,
				Labels: map[string]string{
					"control-plane": controlPlane,
				},
			},
			Spec: corev1.ServiceSpec{
				Ports: []corev1.ServicePort{
					{
						Name:       "metrics",
						Port:       int32(Port),
						Protocol:   "TCP",
						TargetPort: intstr.FromInt(Port),
					},
				},
				Selector: map[string]string{
					"control-plane": controlPlane,
				},
			},
		}

		if err = ctrl.SetControllerReference(mce, s, r.Scheme); err != nil {
			return ctrl.Result{}, pkgerrors.Wrapf(
				err, "error setting controller reference on metrics service: %s", sName,
			)
		}

		if err = r.Client.Create(ctx, s); err != nil {
			// Error creating metrics service
			log.Error(err, fmt.Sprintf("error creating multicluster-engine metrics service: %s", sName))
			return ctrl.Result{}, err
		}

		log.Info(fmt.Sprintf("Created multicluster-engine metrics service: %s", sName))
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) createMetricsServiceMonitor(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	smName := utils.MCEOperatorMetricsServiceMonitorName
	smNamespace := mce.Spec.TargetNamespace

	namespacedName := types.NamespacedName{
		Name:      smName,
		Namespace: smNamespace,
	}

	// Check if service exists
	if err := r.Client.Get(ctx, namespacedName, &monitorv1.ServiceMonitor{}); err != nil {
		if !apierrors.IsNotFound(err) {
			// Unknown error. Requeue
			log.Error(err, fmt.Sprintf("error while getting multicluster-engine metrics service: %s/%s",
				smNamespace, smName))
			return ctrl.Result{}, err
		}

		// Create metrics service
		sm := &monitorv1.ServiceMonitor{
			ObjectMeta: metav1.ObjectMeta{
				Name:      smName,
				Namespace: smNamespace,
				Labels: map[string]string{
					"control-plane": controlPlane,
				},
			},
			Spec: monitorv1.ServiceMonitorSpec{
				Endpoints: []monitorv1.Endpoint{
					{
						BearerTokenFile: "/var/run/secrets/kubernetes.io/serviceaccount/token", // #nosec G101 -- Standard Kubernetes service account token path, not a hardcoded credential
						BearerTokenSecret: &corev1.SecretKeySelector{
							Key: "",
						},
						Port: "metrics",
					},
				},
				NamespaceSelector: monitorv1.NamespaceSelector{
					MatchNames: []string{
						mce.Spec.TargetNamespace,
					},
				},
				Selector: metav1.LabelSelector{
					MatchLabels: map[string]string{
						"control-plane": controlPlane,
					},
				},
			},
		}

		if err = ctrl.SetControllerReference(mce, sm, r.Scheme); err != nil {
			return ctrl.Result{}, pkgerrors.Wrapf(
				err, "error setting controller reference on multicluster-engine metrics servicemonitor: %s", smName)
		}

		if err = r.Client.Create(ctx, sm); err != nil {
			// Error creating metrics servicemonitor
			log.Error(err, fmt.Sprintf("error creating metrics servicemonitor: %s", smName))
			return ctrl.Result{}, err
		}

		log.Info(fmt.Sprintf("Created multicluster-engine metrics servicemonitor: %s", smName))
	}

	return ctrl.Result{}, nil
}

// DeployAlwaysSubcomponents ensures all subcomponents exist
func (r *MultiClusterEngineReconciler) DeployAlwaysSubcomponents(ctx context.Context,
	backplaneConfig *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	chartsDir := renderer.AlwaysChartsDir

	// Renders all templates from charts
	templates, errs := renderer.RenderCharts(chartsDir, backplaneConfig, r.CacheSpec.ImageOverrides,
		r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		renderErr := fmt.Errorf("failed to render always-on subcomponent charts: %w", errors.Join(errs...))
		log.Error(renderErr, "Template render failed", "component", "always-subcomponents")

		condType := fmt.Sprintf("%v: %v", backplanev1.MultiClusterEngineComponentFailure, "always-subcomponents")
		r.StatusManager.AddCondition(
			status.NewCondition(
				backplanev1.MultiClusterEngineConditionType(condType),
				metav1.ConditionTrue,
				status.ResourceRenderReason,
				renderErr.Error(),
			),
		)

		return ctrl.Result{}, renderErr
	}

	// Applies all templates
	for _, template := range templates {
		applyReleaseVersionAnnotation(template)
		if template.GetKind() == "Deployment" {
			r.StatusManager.AddComponent(status.DeploymentStatus{
				NamespacedName: types.NamespacedName{Name: template.GetName(), Namespace: template.GetNamespace()},
			})
		}
		result, err := r.applyTemplate(ctx, backplaneConfig, template)
		if err != nil {
			return result, err
		}
	}

	result, err := r.ensureCustomResources(ctx, backplaneConfig)
	if err != nil {
		return result, err
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureInternalEngineComponent(
	ctx context.Context,
	backplaneConfig *backplanev1.MultiClusterEngine,
	component string) (ctrl.Result, error) {

	// Check if component is externally managed - skip reconciliation if so
	if r.isComponentExternallyManaged(backplaneConfig, component) {
		log.Info(messages.SkippingExternallyManaged, "component", component)
		return ctrl.Result{}, nil
	}

	iec := &backplanev1.InternalEngineComponent{
		TypeMeta: metav1.TypeMeta{
			APIVersion: backplanev1.GroupVersion.String(),
			Kind:       "InternalEngineComponent",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      component,
			Namespace: backplaneConfig.Spec.TargetNamespace,
		},
	}

	if err := r.Client.Get(
		ctx, types.NamespacedName{Name: iec.GetName(), Namespace: iec.GetNamespace()}, iec); err != nil {

		if apierrors.IsNotFound(err) {
			log.Info("Creating InternalEngineComponent", "Name", iec.GetName(), "Namespace", iec.GetNamespace())
			if err := r.Client.Create(ctx, iec); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to create InternalEngineComponent CR: %s/%s: %v",
					iec.GetNamespace(), iec.GetName(), err)
			}
		} else {
			return ctrl.Result{}, fmt.Errorf("failed to get InternalEngineComponent CR: %s/%s: %v",
				iec.GetNamespace(), iec.GetName(), err)
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoInternalEngineComponent(ctx context.Context,
	backplaneConfig *backplanev1.MultiClusterEngine, component string) (ctrl.Result, error) {
	// Get target namespace for MCE
	mceNS := backplaneConfig.Spec.TargetNamespace

	iec := &backplanev1.InternalEngineComponent{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: component, Namespace: mceNS}, iec); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		return reconcile.Result{}, fmt.Errorf("failed to get InternalEngineComponent: %s/%s: %v",
			mceNS, component, err)
	}

	// Check if it has a deletion timestamp (indicating it's in the process of being deleted)
	if iec.GetDeletionTimestamp() != nil {
		log.Info("InternalEngineComponent deletion in progress", "Name", iec.GetName(), "Namespace", iec.GetNamespace(),
			"DeletionTimestamp", iec.GetDeletionTimestamp())

		return reconcile.Result{RequeueAfter: requeuePeriod}, nil
	}

	log.Info("Deleting InternalEngineComponent", "Name", iec.GetName(), "Namespace", iec.GetNamespace())
	if err := r.Client.Delete(ctx, iec); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to delete InternalEngineComponent CR: %s/%s: %v",
				iec.GetNamespace(), iec.GetName(), err)
		}
	}

	// Ensure that the resource is fully deleted by attempting to refetch it
	if err := r.Client.Get(ctx,
		types.NamespacedName{Name: iec.GetName(), Namespace: iec.GetNamespace()}, iec); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("InternalEngineComponent successfully deleted", "Name", iec.GetName(), "Namespace", iec.GetNamespace())
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("failed to get InternalEngineComponent %s/%s: %v",
			iec.GetNamespace(), iec.GetName(), err)
	}

	// Requeue to check again after a short delay
	return ctrl.Result{RequeueAfter: requeuePeriod}, nil
}

func (r *MultiClusterEngineReconciler) fetchChartOrCRDPath(component string) string {
	var clusterAPIChartLoc string
	var clusterAPIAzureChartLoc string
	var clusterAPIMetalChartLoc string
	var clusterAPIOAChartLoc string

	if utils.DeployOnOCP() {
		clusterAPIChartLoc = toggle.ClusterAPIChartDir
		clusterAPIAzureChartLoc = toggle.ClusterAPIProviderAzureChartDir
		clusterAPIMetalChartLoc = toggle.ClusterAPIProviderMetalChartDir
		clusterAPIOAChartLoc = toggle.ClusterAPIProviderOAChartDir
	} else {
		clusterAPIChartLoc = toggle.ClusterAPIK8SChartDir
		clusterAPIAzureChartLoc = toggle.ClusterAPIProviderAzureK8SChartDir
		clusterAPIMetalChartLoc = toggle.ClusterAPIProviderMetalK8SChartDir
		clusterAPIOAChartLoc = toggle.ClusterAPIProviderOAK8SChartDir
	}

	chartDirs := map[string]string{
		backplanev1.AssistedService:                toggle.AssistedServiceChartDir,
		backplanev1.CertManagerAddonPreview:        toggle.CertManagerAddonChartDir,
		backplanev1.ClusterAPI:                     clusterAPIChartLoc,
		backplanev1.ClusterAPIProviderAWS:          toggle.ClusterAPIProviderAWSChartDir,
		backplanev1.ClusterAPIProviderAzurePreview: clusterAPIAzureChartLoc,
		backplanev1.ClusterAPIProviderKubeVirt:     toggle.ClusterAPIProviderKubeVirtChartDir,
		backplanev1.ClusterAPIProviderMetal:        clusterAPIMetalChartLoc,
		backplanev1.ClusterAPIProviderOA:           clusterAPIOAChartLoc,
		backplanev1.ClusterLifecycle:               toggle.ClusterLifecycleChartDir,
		backplanev1.ClusterManager:                 toggle.ClusterManagerChartDir,
		backplanev1.ClusterPermission:              toggle.ClusterPermissionChartDir,
		backplanev1.ClusterProxyAddon:              toggle.ClusterProxyAddonDir,
		backplanev1.ConsoleMCE:                     toggle.ConsoleMCEChartsDir,
		backplanev1.Discovery:                      toggle.DiscoveryChartDir,
		backplanev1.FleetNavigation:                toggle.FleetNavigationChartDir,
		backplanev1.Hive:                           toggle.HiveChartDir,
		backplanev1.HyperShift:                     toggle.HyperShiftChartDir,
		backplanev1.ImageBasedInstallOperator:      toggle.ImageBasedInstallOperatorChartDir,
		backplanev1.ManagedServiceAccount:          toggle.ManagedServiceAccountChartDir,
		backplanev1.ServerFoundation:               toggle.ServerFoundationChartDir,
	}

	if dir, exists := chartDirs[component]; exists {
		return dir
	}

	// Log and return a default path for chart directory not found
	log.Info("Chart directory not found for component detected", "Component", component)
	return fmt.Sprintf("/chart/toggle/%v", component)
}

func (r *MultiClusterEngineReconciler) ensureToggleableComponents(ctx context.Context,
	backplaneConfig *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	errs := map[string]error{}
	requeue := false

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ManagedServiceAccount) {
		if backplaneConfig.Enabled(backplanev1.ManagedServiceAccount) && foundation.CanInstallAddons(ctx, r.Client) {
			result, err := r.ensureManagedServiceAccount(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ManagedServiceAccount] = err
			}
		} else {
			result, err := r.ensureNoManagedServiceAccount(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ManagedServiceAccount] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.ManagedServiceAccount)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.FleetNavigation) {
		if backplaneConfig.Enabled(backplanev1.FleetNavigation) && foundation.CanInstallAddons(ctx, r.Client) {
			result, err := r.ensureFleetNavigation(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.FleetNavigation] = err
			}
		} else {
			result, err := r.ensureNoFleetNavigation(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.FleetNavigation] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.FleetNavigation)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.CertManagerAddonPreview) {
		if backplaneConfig.Enabled(backplanev1.CertManagerAddonPreview) && foundation.CanInstallAddons(ctx, r.Client) {
			result, err := r.ensureCertManagerAddonPreview(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.CertManagerAddonPreview] = err
			}
		} else {
			result, err := r.ensureNoCertManagerAddonPreview(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.CertManagerAddonPreview] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.CertManagerAddonPreview)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ImageBasedInstallOperator) {
		if backplaneConfig.Enabled(backplanev1.ImageBasedInstallOperator) {
			result, err := r.ensureImageBasedInstallOperator(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ImageBasedInstallOperator] = err
			}
		} else {
			result, err := r.ensureNoImageBasedInstallOperator(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ImageBasedInstallOperator] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.ImageBasedInstallOperator)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.HyperShift) {
		if backplaneConfig.Enabled(backplanev1.HyperShift) && foundation.CanInstallAddons(ctx, r.Client) {
			result, err := r.ensureHyperShift(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.HyperShift] = err
			}
		} else {
			result, err := r.ensureNoHyperShift(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.HyperShift] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.HyperShift)
	}

	result, err := r.reconcileHypershiftLocalHosting(ctx, backplaneConfig)
	if result != (ctrl.Result{}) {
		requeue = true
	}
	if err != nil {
		errs[backplanev1.HypershiftLocalHosting] = err
	}

	if utils.DeployOnOCP() {
		ocpConsole, err := r.CheckConsole(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}

		if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ConsoleMCE) {
			if backplaneConfig.Enabled(backplanev1.ConsoleMCE) && ocpConsole {
				result, err = r.ensureConsoleMCE(ctx, backplaneConfig)
				if result != (ctrl.Result{}) {
					requeue = true
				}
				if err != nil {
					errs[backplanev1.ConsoleMCE] = err
				}
			} else {
				result, err = r.ensureNoConsoleMCE(ctx, backplaneConfig, ocpConsole)
				if result != (ctrl.Result{}) {
					requeue = true
				}
				if err != nil {
					errs[backplanev1.ConsoleMCE] = err
				}
			}
		} else {
			log.Info(messages.SkippingExternallyManaged, "component", backplanev1.ConsoleMCE)
		}
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.Discovery) {
		if backplaneConfig.Enabled(backplanev1.Discovery) {
			result, err = r.ensureDiscovery(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.Discovery] = err
			}
		} else {
			result, err = r.ensureNoDiscovery(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.Discovery] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.Discovery)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.Hive) {
		if backplaneConfig.Enabled(backplanev1.Hive) {
			result, err = r.ensureHive(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.Hive] = err
			}
		} else {
			result, err = r.ensureNoHive(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.Hive] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.Hive)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.AssistedService) {
		if backplaneConfig.Enabled(backplanev1.AssistedService) {
			result, err = r.ensureAssistedService(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.AssistedService] = err
			}
		} else {
			result, err = r.ensureNoAssistedService(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.AssistedService] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.AssistedService)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ClusterLifecycle) {
		if backplaneConfig.Enabled(backplanev1.ClusterLifecycle) {
			result, err = r.ensureClusterLifecycle(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterLifecycle] = err
			}
		} else {
			result, err = r.ensureNoClusterLifecycle(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterLifecycle] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.ClusterLifecycle)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ClusterManager) {
		if backplaneConfig.Enabled(backplanev1.ClusterManager) {
			result, err = r.ensureClusterManager(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterManager] = err
			}
		} else {
			result, err = r.ensureNoClusterManager(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterManager] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.ClusterManager)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ClusterPermission) {
		if backplaneConfig.Enabled(backplanev1.ClusterPermission) {
			result, err = r.ensureClusterPermission(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterPermission] = err
			}
		} else {
			result, err = r.ensureNoClusterPermission(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterPermission] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.ClusterPermission)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ServerFoundation) {
		if backplaneConfig.Enabled(backplanev1.ServerFoundation) {
			result, err = r.ensureServerFoundation(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ServerFoundation] = err
			}
		} else {
			result, err = r.ensureNoServerFoundation(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ServerFoundation] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.ServerFoundation)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ClusterProxyAddon) {
		if backplaneConfig.Enabled(backplanev1.ClusterProxyAddon) && foundation.CanInstallAddons(ctx, r.Client) {
			result, err = r.ensureClusterProxyAddon(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterProxyAddon] = err
			}
		} else {
			result, err = r.ensureNoClusterProxyAddon(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterProxyAddon] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.ClusterProxyAddon)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ClusterAPI) {
		if backplaneConfig.Enabled(backplanev1.ClusterAPI) {
			result, err = r.ensureClusterAPI(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPI] = err
			}
		} else {
			result, err = r.ensureNoClusterAPI(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPI] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.ClusterAPI)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ClusterAPIProviderAWS) {
		if backplaneConfig.Enabled(backplanev1.ClusterAPIProviderAWS) {
			result, err = r.ensureClusterAPIProviderAWS(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPIProviderAWS] = err
			}
		} else {
			result, err = r.ensureNoClusterAPIProviderAWS(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPIProviderAWS] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.ClusterAPIProviderAWS)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ClusterAPIProviderAzurePreview) {
		if backplaneConfig.Enabled(backplanev1.ClusterAPIProviderAzurePreview) {
			result, err = r.ensureClusterAPIProviderAzure(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPIProviderAzurePreview] = err
			}
		} else {
			result, err = r.ensureNoClusterAPIProviderAzure(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPIProviderAzurePreview] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component", backplanev1.ClusterAPIProviderAzurePreview)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ClusterAPIProviderMetal) {
		if backplaneConfig.Enabled(backplanev1.ClusterAPIProviderMetal) {
			result, err = r.ensureClusterAPIProviderMetal(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPIProviderMetal] = err
			}
		} else {
			result, err = r.ensureNoClusterAPIProviderMetal(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPIProviderMetal] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component",
			backplanev1.ClusterAPIProviderMetal)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ClusterAPIProviderKubeVirt) {
		if backplaneConfig.Enabled(backplanev1.ClusterAPIProviderKubeVirt) {
			result, err = r.ensureClusterAPIProviderKubeVirt(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPIProviderKubeVirt] = err
			}
		} else {
			result, err = r.ensureNoClusterAPIProviderKubeVirt(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPIProviderKubeVirt] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component",
			backplanev1.ClusterAPIProviderKubeVirt)
	}

	if !r.isComponentExternallyManaged(backplaneConfig, backplanev1.ClusterAPIProviderOA) {
		if backplaneConfig.Enabled(backplanev1.ClusterAPIProviderOA) {
			result, err = r.ensureClusterAPIProviderOA(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPIProviderOA] = err
			}
		} else {
			result, err = r.ensureNoClusterAPIProviderOA(ctx, backplaneConfig)
			if result != (ctrl.Result{}) {
				requeue = true
			}
			if err != nil {
				errs[backplanev1.ClusterAPIProviderOA] = err
			}
		}
	} else {
		log.Info(messages.SkippingExternallyManaged, "component",
			backplanev1.ClusterAPIProviderOA)
	}

	if backplaneConfig.Enabled(backplanev1.LocalCluster) {
		result, err := r.ensureLocalCluster(ctx, backplaneConfig)
		if result != (ctrl.Result{}) {
			requeue = true
		}
		if err != nil {
			errs[backplanev1.LocalCluster] = err
		}
	} else {
		result, err := r.ensureNoLocalCluster(ctx, backplaneConfig)
		if result != (ctrl.Result{}) {
			requeue = true
		}
		if err != nil {
			errs[backplanev1.LocalCluster] = err
		}
	}

	if len(errs) > 0 {
		errorMessages := []string{}
		for k, v := range errs {
			errorMessages = append(errorMessages, fmt.Sprintf("error ensuring %s: %s", k, v.Error()))
			r.Recorder.Eventf(backplaneConfig, corev1.EventTypeWarning, "ComponentFailure",
				"Failed to reconcile component %s: %v", k, v)
		}
		combinedError := fmt.Sprintf(": %s", strings.Join(errorMessages, "; "))

		r.Log.Error(errors.New("errors applying components"), combinedError)
		return ctrl.Result{}, errors.New(combinedError)
	}
	if requeue {
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}
	return ctrl.Result{}, nil
}

/*
getComponentConfig searches for a component configuration in the provided list
by component name. It returns the configuration and a boolean indicating
whether it was found.
*/
func (r *MultiClusterEngineReconciler) getComponentConfig(components []backplanev1.ComponentConfig,
	componentName string) (backplanev1.ComponentConfig, bool) {
	for _, c := range components {
		if c.Name == componentName {
			return c, true
		}
	}
	return backplanev1.ComponentConfig{}, false
}

/*
getDeploymentConfig searches for a deployment configuration in the provided list
by deployment name. It returns a pointer to the configuration and nil if not found.
*/
func (r *MultiClusterEngineReconciler) getDeploymentConfig(deployments []backplanev1.DeploymentConfig,
	deploymentName string) (*backplanev1.DeploymentConfig, bool) {
	for _, d := range deployments {
		if d.Name == deploymentName {
			return &d, true
		}
	}
	return &backplanev1.DeploymentConfig{}, false
}

/*
isComponentExternallyManaged checks if a component is marked as externally managed
in the MultiClusterEngine annotations.
*/
func (r *MultiClusterEngineReconciler) isComponentExternallyManaged(mce *backplanev1.MultiClusterEngine,
	componentName string) bool {
	annotations := mce.GetAnnotations()
	if annotations == nil {
		return false
	}

	managedComponents, ok := annotations[utils.AnnotationExternallyManaged]
	if !ok || managedComponents == "" {
		return false
	}

	// Parse JSON array
	var components []string
	if err := json.Unmarshal([]byte(managedComponents), &components); err != nil {
		return false
	}

	// Check if component is in the list
	for _, comp := range components {
		if comp == componentName || backplanev1.PreviewToStable[comp] == componentName {
			return true
		}
	}
	return false
}

/*
getExternallyManagedCRDSkipDirectories returns a list of CRD directory names to skip
for components marked as externally managed.
*/
func (r *MultiClusterEngineReconciler) getExternallyManagedCRDSkipDirectories(mce *backplanev1.MultiClusterEngine) []string {
	annotations := mce.GetAnnotations()
	if annotations == nil {
		return []string{}
	}

	managedComponents, ok := annotations[utils.AnnotationExternallyManaged]
	if !ok || managedComponents == "" {
		return []string{}
	}

	// Parse JSON array
	var components []string
	if err := json.Unmarshal([]byte(managedComponents), &components); err != nil {
		return []string{}
	}

	// Build list of CRD directories to skip
	skipDirs := []string{}
	dirMap := make(map[string]bool) // Track unique directories

	for _, comp := range components {
		// Get all CRD directory variants for this component
		crdDirs := utils.ComponentCRDDirectories(comp)
		for _, crdDir := range crdDirs {
			// Only add if not already in the list
			if !dirMap[crdDir] {
				skipDirs = append(skipDirs, crdDir)
				dirMap[crdDir] = true
			}
		}
	}

	return skipDirs
}

/*
getDisabledComponentCRDSkipDirectories returns a list of CRD directory names to skip
for components that are disabled. This prevents CRD updates for disabled components
without deleting the CRDs.
*/
func (r *MultiClusterEngineReconciler) getDisabledComponentCRDSkipDirectories(mce *backplanev1.MultiClusterEngine) []string {
	// Build list of CRD directories to skip for disabled cluster-api components only
	skipDirs := []string{}
	dirMap := make(map[string]bool) // Track unique directories

	// Only check CAPI components
	componentsToCheck := []string{
		backplanev1.ClusterAPI,
		backplanev1.ClusterAPIProviderAWS,
		backplanev1.ClusterAPIProviderAzurePreview,
		backplanev1.ClusterAPIProviderKubeVirt,
		backplanev1.ClusterAPIProviderMetal,
		backplanev1.ClusterAPIProviderOA,
	}

	for _, comp := range componentsToCheck {
		// Skip if component is enabled or externally managed
		if mce.Enabled(comp) || r.isComponentExternallyManaged(mce, comp) {
			continue
		}

		// Component is disabled - add all its CRD directory variants to skip list
		crdDirs := utils.ComponentCRDDirectories(comp)
		for _, crdDir := range crdDirs {
			// Only add if not already in the list
			if !dirMap[crdDir] {
				skipDirs = append(skipDirs, crdDir)
				dirMap[crdDir] = true
			}
		}
	}

	return skipDirs
}

// getPlatformSpecificCRDSkipDirectories returns the list of CRD directories to skip
// based on the current platform (OpenShift vs vanilla Kubernetes).
// For CAPI components with platform-specific variants, this ensures only the
// appropriate variant (OCP or K8s) gets deployed.
func (r *MultiClusterEngineReconciler) getPlatformSpecificCRDSkipDirectories() []string {
	skipDirs := []string{}

	if utils.DeployOnOCP() {
		// On OpenShift, skip K8s variants
		skipDirs = append(skipDirs,
			backplanev1.ClusterAPIK8SCRDDir,
			backplanev1.ClusterAPIProviderMetalK8SCRDDir,
			backplanev1.ClusterAPIProviderOAK8SCRDDir,
			backplanev1.ClusterAPIProviderAzureK8SCRDDir,
		)
	} else {
		// On vanilla Kubernetes, skip OCP variants
		skipDirs = append(skipDirs,
			backplanev1.ClusterAPICRDDir,
			backplanev1.ClusterAPIProviderMetalCRDDir,
			backplanev1.ClusterAPIProviderOACRDDir,
			backplanev1.ClusterAPIProviderAzureCRDDir,
		)
	}

	return skipDirs
}

// isValidComponent checks if a component name is valid
func isValidComponent(componentName string) bool {
	return slices.Contains(backplanev1.AllComponents, componentName)
}

/*
checkExternallyManagedComponents checks if any components are externally managed and adds
a status condition to warn the user. This helps users understand which components MCE is
not reconciling.
*/
func (r *MultiClusterEngineReconciler) checkExternallyManagedComponents(mce *backplanev1.MultiClusterEngine) {
	annotations := mce.GetAnnotations()
	if annotations == nil {
		// No annotations, ensure condition is removed
		r.StatusManager.Conditions = status.FilterOutConditionWithSubString(
			r.StatusManager.Conditions,
			backplanev1.MultiClusterEngineComponentsExternallyManaged,
		)
		return
	}

	managedComponents, ok := annotations[utils.AnnotationExternallyManaged]
	if !ok || managedComponents == "" {
		// Annotation not present or empty, ensure condition is removed
		r.StatusManager.Conditions = status.FilterOutConditionWithSubString(
			r.StatusManager.Conditions,
			backplanev1.MultiClusterEngineComponentsExternallyManaged,
		)
		return
	}

	// Parse JSON array
	var components []string
	if err := json.Unmarshal([]byte(managedComponents), &components); err != nil {
		log.Error(err, "Failed to parse externally managed components annotation")
		// On parse error, remove the condition to avoid showing stale data
		r.StatusManager.Conditions = status.FilterOutConditionWithSubString(
			r.StatusManager.Conditions,
			backplanev1.MultiClusterEngineComponentsExternallyManaged,
		)
		return
	}

	if len(components) == 0 {
		// Empty component list, ensure condition is removed
		r.StatusManager.Conditions = status.FilterOutConditionWithSubString(
			r.StatusManager.Conditions,
			backplanev1.MultiClusterEngineComponentsExternallyManaged,
		)
		return
	}

	// Validate and filter components
	validComponents := []string{}
	invalidComponents := []string{}

	for _, comp := range components {
		if isValidComponent(comp) {
			validComponents = append(validComponents, comp)
		} else {
			invalidComponents = append(invalidComponents, comp)
		}
	}

	// Log warning for invalid components
	if len(invalidComponents) > 0 {
		log.Info("Invalid component names in externally-managed annotation will be ignored",
			"invalid", invalidComponents, "valid", validComponents)
	}

	// If no valid components after filtering, remove the condition if it exists
	if len(validComponents) == 0 {
		// Remove the ComponentsExternallyManaged condition since no components are externally managed
		r.StatusManager.Conditions = status.FilterOutConditionWithSubString(
			r.StatusManager.Conditions,
			backplanev1.MultiClusterEngineComponentsExternallyManaged,
		)
		return
	}

	// Log at reconciler level (only valid components)
	log.Info("External component management enabled", "components", validComponents, "count", len(validComponents))

	// Create a user-friendly message (only valid components)
	componentList := strings.Join(validComponents, ", ")
	message := fmt.Sprintf("The following components are externally managed and will not be reconciled by MCE: %s. "+
		"To allow MCE to manage these components again, remove them from the \"%s\" annotation.",
		componentList, utils.AnnotationExternallyManaged)

	// Add note about invalid components if any were found
	if len(invalidComponents) > 0 {
		invalidList := strings.Join(invalidComponents, ", ")
		message += fmt.Sprintf(" Note: The following invalid component names were ignored: %s.", invalidList)
	}

	cond := status.NewCondition(
		backplanev1.MultiClusterEngineComponentsExternallyManaged,
		metav1.ConditionTrue,
		status.ExternalManagementReason,
		message,
	)
	r.StatusManager.AddCondition(cond)
}

/*
applyEnvConfig updates the specified container in the provided template with
new environment variables. Logs errors if encountered during retrieval or update operations.
*/
func (r *MultiClusterEngineReconciler) applyEnvConfig(template *unstructured.Unstructured, containerName string,
	envConfigs []backplanev1.EnvConfig) error {

	containers, found, err := unstructured.NestedSlice(template.Object, "spec", "template", "spec", "containers")
	if err != nil || !found {
		log.Error(err, "Failed to get containers from template", "Kind", template.GetKind(), "Name", template.GetName())
		return err
	}

	for i, container := range containers {
		// We need to cast the container to a map of string interfaces to access the container fields.
		containerMap := container.(map[string]interface{})

		if containerMap["name"] == containerName {
			existingEnv, _, _ := unstructured.NestedSlice(containerMap, "env")
			for _, envConfig := range envConfigs {
				envVar := map[string]interface{}{
					"name":  envConfig.Name,
					"value": envConfig.Value,
				}
				existingEnv = append(existingEnv, envVar)
			}

			if err := unstructured.SetNestedSlice(containerMap, existingEnv, "env"); err != nil {
				log.Error(err, "Failed to set environment variable", "Container", containerName)
				return err

			} else {
				containers[i] = containerMap
			}
			break
		}
	}

	if err = unstructured.SetNestedSlice(template.Object, containers, "spec", "template", "spec",
		"containers"); err != nil {
		log.Error(err, "Failed to set containers in template", "Template", template.GetName())
		return err
	}

	return nil
}

func (r *MultiClusterEngineReconciler) applyComponentDeploymentOverrides(mce *backplanev1.MultiClusterEngine,
	templates []*unstructured.Unstructured, component string) (ctrl.Result, error) {

	// Check if the component has overrides available
	componentConfig, found := r.getComponentConfig(mce.Spec.Overrides.Components, component)

	if !found {
		log.V(2).Info("No component config found", "Component", component)
		return ctrl.Result{}, nil
	}

	for _, template := range templates {
		// Check if the template is of kind "Deployment"
		if template.GetKind() != "Deployment" {
			continue // Skip if the template is not of a deployment
		}

		deploymentConfig, found := r.getDeploymentConfig(
			componentConfig.ConfigOverrides.Deployments, template.GetName())

		if !found {
			log.V(2).Info("No deployment config found for deployment", "Name", template.GetName())
			continue // Skip this template and check the next one
		}

		log.V(2).Info("Applying deployment overrides for template", "Name", template.GetName())
		// Apply environment variable overrides for each container
		for _, container := range deploymentConfig.Containers {
			if err := r.applyEnvConfig(template, container.Name, container.Env); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	return ctrl.Result{}, nil
}

// ApplyControllerReference sets backplaneConfig as the controller owner of
// template using the reconciler's scheme. It returns an error and logs the
// resource kind and name if the reference cannot be set.
func (r *MultiClusterEngineReconciler) ApplyControllerReference(backplaneConfig *backplanev1.MultiClusterEngine,
	template *unstructured.Unstructured) error {
	if err := ctrl.SetControllerReference(backplaneConfig, template, r.Scheme); err != nil {
		log.Error(err, "failed to set controller reference on resource", "Kind", template.GetKind(),
			"Name", template.GetName())
		return err
	}
	return nil
}

// ensureResourceOwnership checks if a resource should be managed by MCE and adds
// backplaneconfig label to the template if adopting based on the resource adoption policy annotation.
// existing: the current state in cluster (checked for labels)
// template: the desired state (labels added here if adopting)
// Returns true if the resource should be managed, false otherwise.
func (r *MultiClusterEngineReconciler) ensureResourceOwnership(existing, template *unstructured.Unstructured, mce *backplanev1.MultiClusterEngine) bool {
	existingLabels := existing.GetLabels()
	if existingLabels == nil {
		existingLabels = make(map[string]string)
	}

	// Check if existing resource already has backplaneconfig label
	owner := existingLabels["backplaneconfig.name"]

	switch {
	case owner == mce.GetName():
		// Resource is owned by this MCE - manage it
		return true
	case owner != "":
		// Resource is owned by a different MCE - skip it
		r.Log.Info("Skipping resource owned by another MultiClusterEngine",
			"Kind", existing.GetKind(),
			"Name", existing.GetName(),
			"Namespace", existing.GetNamespace(),
			"Owner", owner,
			"CurrentMCE", mce.GetName())
		return false
	}

	// No backplaneconfig label on existing resource - check adoption policy from MCE annotation
	adoptionPolicy := r.getAdoptionPolicy(mce)

	if adoptionPolicy == "Adopt" {
		// Adopt the resource by adding backplaneconfig label to template (desired state)
		templateLabels := template.GetLabels()
		if templateLabels == nil {
			templateLabels = make(map[string]string)
		}
		templateLabels["backplaneconfig.name"] = mce.GetName()
		template.SetLabels(templateLabels)

		r.Log.Info("Adopting resource by adding backplaneconfig label to desired state",
			"Kind", existing.GetKind(),
			"Name", existing.GetName(),
			"Namespace", existing.GetNamespace(),
			"Policy", adoptionPolicy)

		return true
	}

	// Strict mode (default) - only manage resources with backplaneconfig label
	return false
}

// getAdoptionPolicy retrieves the resource adoption policy from MCE annotations.
// Valid values: "Strict" (default), "Adopt"
func (r *MultiClusterEngineReconciler) getAdoptionPolicy(mce *backplanev1.MultiClusterEngine) string {
	annotations := mce.GetAnnotations()
	if annotations == nil {
		return "Strict" // Default to strict mode
	}

	policy, exists := annotations[utils.AnnotationResourceAdoptionPolicy]
	if !exists || policy == "" {
		return "Strict" // Default to strict mode
	}

	// Validate policy value
	switch policy {
	case "Strict":
		return "Strict"
	case "Adopt":
		return "Adopt"
	default:
		r.Log.Info("Invalid resource adoption policy, defaulting to Strict",
			"ProvidedValue", policy,
			"ValidValues", "Strict, Adopt")
		return "Strict"
	}
}

func (r *MultiClusterEngineReconciler) applyTemplate(ctx context.Context,
	backplaneConfig *backplanev1.MultiClusterEngine, template *unstructured.Unstructured) (ctrl.Result, error) {

	if template.GetKind() == "APIService" {
		return r.ensureUnstructuredResource(ctx, backplaneConfig, template)

	} else {
		// Check if the namespace exists if the template specifies a namespace.
		if template.GetNamespace() != backplaneConfig.Spec.TargetNamespace && template.GetNamespace() != "" {
			ns := &corev1.Namespace{}
			if err := r.Client.Get(ctx, types.NamespacedName{Name: template.GetNamespace()}, ns); err != nil {
				if apierrors.IsNotFound(err) {
					r.Log.Info("Namespace does not exist; skipping resource creation",
						"Name", template.GetName(), "Kind", template.GetKind(), "Namespace", template.GetNamespace())

					// Skip further processing if the namespace does not exist.
					return ctrl.Result{}, nil
				}
				return ctrl.Result{}, err
			}
		}

		existing := template.DeepCopy()
		if err := r.Client.Get(ctx, types.NamespacedName{Name: existing.GetName(),
			Namespace: existing.GetNamespace()}, existing); err != nil {
			// Template resource does not exist

			if apierrors.IsNotFound(err) {
				// Set owner reference.
				// Don't set owner reference on hypershift-addon ManagedClusterAddOn. See ACM-2289
				if !(template.GetName() == "hypershift-addon" && template.GetKind() == "ManagedClusterAddOn") {
					// Ensure the controller reference is applied to the resource before proceeding.
					if err := r.ApplyControllerReference(backplaneConfig, template); err != nil {
						return ctrl.Result{}, err
					}
				}

				if err := r.Client.Create(ctx, template, &client.CreateOptions{}); err != nil {
					// Check if the error is because the CRD doesn't exist
					if apierrors.IsNotFound(err) {
						return r.logAndSetCondition(
							err,
							"failed to create resource -- CRD not installed",
							template,
							backplaneConfig,
						)
					}
					if !apierrors.IsAlreadyExists(err) {
						return r.logAndSetCondition(
							err,
							"failed to create resource -- Template already exists",
							template,
							backplaneConfig,
						)
					}
					// If already exists, that's fine - another reconcile may have created it
					log.V(1).Info("Resource already exists", "Kind", template.GetKind(), "Name", template.GetName())
				} else {
					log.Info("Creating resource", "Kind", template.GetKind(), "Name", template.GetName())
				}
			} else {
				return r.logAndSetCondition(err, "failed to get resource", existing, backplaneConfig)
			}
		} else {
			// Resource exists - ensure we should manage it (adds labels to template if adopting)
			if !r.ensureResourceOwnership(existing, template, backplaneConfig) {
				r.Log.Info("Skipping update of resource not managed by this operator",
					"Kind", existing.GetKind(),
					"Name", existing.GetName(),
					"Namespace", existing.GetNamespace())
				return ctrl.Result{}, nil
			}

			desiredVersion := os.Getenv("OPERATOR_VERSION")
			if desiredVersion == "" {
				log.Info("Warning: OPERATOR_VERSION environment variable is not set")
			}

			if !r.ensureResourceVersionAlignment(existing, desiredVersion) {
				r.StatusManager.AddCondition(
					status.NewCondition(
						backplanev1.MultiClusterEngineProgressing, metav1.ConditionTrue,
						status.ComponentsUpdatingReason, fmt.Sprintf("Updating %s/%s to target version: %s.",
							template.GetKind(), template.GetName(), desiredVersion)),
				)
			}

			if !utils.IsTemplateAnnotationTrue(template, utils.AnnotationEditable) {
				// Resource exists; use the original template for patching to avoid issues with managedFields
				// Apply the object data.
				force := true
				if err := r.Client.Patch(ctx, template, client.Apply, &client.PatchOptions{
					Force: &force, FieldManager: "backplane-operator"}); err != nil {
					return r.logAndSetCondition(err, "failed to update resource", template, backplaneConfig)
				}
			}
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureResourceVersionAlignment(template *unstructured.Unstructured,
	desiredVersion string) bool {
	if desiredVersion == "" {
		return false
	}

	// Check the release version annotation on the existing resource
	annotations := template.GetAnnotations()
	currentVersion, ok := annotations[utils.AnnotationReleaseVersion]
	if !ok {
		log.Info(fmt.Sprintf("Annotation '%v' not found on resource", utils.AnnotationReleaseVersion),
			"Kind", template.GetKind(), "Name", template.GetName())
		return false
	}

	if currentVersion != desiredVersion {
		log.Info("Resource version mismatch detected; attempting to update resource",
			"Kind", template.GetKind(), "Name", template.GetName(),
			"CurrentVersion", currentVersion, "DesiredVersion", desiredVersion)

		return false
	}

	return true // Resource is aligned with the desired version
}

func (r *MultiClusterEngineReconciler) logAndSetCondition(err error, message string,
	template *unstructured.Unstructured, m *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	log.Error(err, message, "Kind", template.GetKind(), "Name", template.GetName())
	wrappedError := pkgerrors.Wrapf(err, "%s Kind: %s Name: %s", message, template.GetName(), template.GetKind())

	condType := fmt.Sprintf("%v: %v (Kind:%v)", backplanev1.MultiClusterEngineComponentFailure, template.GetName(),
		template.GetKind())

	r.StatusManager.AddCondition(
		status.NewCondition(
			backplanev1.MultiClusterEngineConditionType(condType), metav1.ConditionTrue,
			status.ApplyFailedReason, wrappedError.Error()),
	)

	return ctrl.Result{}, wrappedError
}

// deleteTemplate return true if resource does not exist and returns an error if a GET or DELETE errors unexpectedly. A false response without error
// means the resource is in the process of deleting.
func (r *MultiClusterEngineReconciler) deleteTemplate(ctx context.Context,
	backplaneConfig *backplanev1.MultiClusterEngine, template *unstructured.Unstructured) (ctrl.Result, error) {

	// before := template.DeepCopy()
	err := r.Client.Get(ctx, types.NamespacedName{Name: template.GetName(), Namespace: template.GetNamespace()}, template)
	if err != nil && (apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err)) {
		return ctrl.Result{}, nil
	}

	// set status progressing condition
	if err != nil {
		log.Error(err, "Odd error delete template")
		return ctrl.Result{}, err
	}

	// Only delete resources managed by this MCE instance
	// In deleteTemplate, template is both existing and desired state
	if !r.ensureResourceOwnership(template, template, backplaneConfig) {
		r.Log.Info("Skipping deletion of resource not managed by this operator",
			"Kind", template.GetKind(),
			"Name", template.GetName(),
			"Namespace", template.GetNamespace())
		return ctrl.Result{}, nil
	}

	err = r.Client.Delete(ctx, template)
	if err != nil && !apierrors.IsNotFound(err) {
		log.Error(err, "Failed to delete template")
		return ctrl.Result{}, err
	} else {
		log.Info("Finalizing template... Deleting Resource", "Kind", template.GetKind(), "Name", template.GetName())
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureCustomResources(ctx context.Context,
	backplaneConfig *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	if foundation.CanInstallAddons(ctx, r.Client) {
		addonTemplates, err := foundation.GetAddons()
		if err != nil {
			return ctrl.Result{}, err
		}
		for _, addonTemplate := range addonTemplates {
			addonTemplate.SetNamespace(backplaneConfig.Spec.TargetNamespace)
			if err := ctrl.SetControllerReference(backplaneConfig, addonTemplate, r.Scheme); err != nil {
				return ctrl.Result{}, pkgerrors.Wrapf(err, "Error setting controller reference on resource %s", addonTemplate.GetName())
			}
			force := true
			err := r.Client.Patch(ctx, addonTemplate, client.Apply,
				&client.PatchOptions{Force: &force, FieldManager: "backplane-operator"})
			if err != nil {
				return ctrl.Result{}, pkgerrors.Wrapf(err, "error applying object Name: %s Kind: %s",
					addonTemplate.GetName(), addonTemplate.GetKind())
			}
		}
	} else {
		log.Info("ClusterManagementAddon API is not installed. Waiting to install addons.")
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureOpenShiftNamespaceLabel(ctx context.Context,
	backplaneConfig *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	existingNs := &corev1.Namespace{}

	err := r.Client.Get(ctx, types.NamespacedName{Name: backplaneConfig.Spec.TargetNamespace}, existingNs)
	if err != nil || apierrors.IsNotFound(err) {
		log.Error(err, fmt.Sprintf("Failed to find namespace for MultiClusterEngine: %s",
			backplaneConfig.Spec.TargetNamespace))
		return ctrl.Result{}, err
	}

	if existingNs.Labels == nil || len(existingNs.Labels) == 0 {
		existingNs.Labels = make(map[string]string)
	}

	if _, ok := existingNs.Labels[utils.OpenShiftClusterMonitoringLabel]; !ok {
		log.Info(fmt.Sprintf("Adding label: %s to namespace: %s", utils.OpenShiftClusterMonitoringLabel,
			backplaneConfig.Spec.TargetNamespace))
		existingNs.Labels[utils.OpenShiftClusterMonitoringLabel] = "true"

		err = r.Client.Update(ctx, existingNs)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to update namespace for MultiClusterEngine: %s with the label: %s",
				backplaneConfig.Spec.TargetNamespace, utils.OpenShiftClusterMonitoringLabel))
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoAllInternalEngineComponents(ctx context.Context,
	backplaneConfig *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	errs := map[string]error{}
	requeue := false

	components := []string{
		backplanev1.AssistedService,
		backplanev1.CertManagerAddonPreview,
		backplanev1.ClusterAPI,
		backplanev1.ClusterAPIProviderAWS,
		backplanev1.ClusterAPIProviderAzurePreview,
		backplanev1.ClusterAPIProviderKubeVirt,
		backplanev1.ClusterAPIProviderMetal,
		backplanev1.ClusterAPIProviderOA,
		backplanev1.ClusterLifecycle,
		backplanev1.ClusterManager,
		backplanev1.ClusterPermission,
		backplanev1.ClusterProxyAddon,
		backplanev1.ConsoleMCE,
		backplanev1.Discovery,
		backplanev1.FleetNavigation,
		backplanev1.Hive,
		backplanev1.HyperShift,
		backplanev1.ImageBasedInstallOperator,
		backplanev1.LocalCluster,
		backplanev1.ManagedServiceAccount,
		backplanev1.ServerFoundation,
	}

	for _, v := range components {
		result, err := r.ensureNoInternalEngineComponent(ctx, backplaneConfig, v)
		if result != (ctrl.Result{}) {
			requeue = true
		}
		if err != nil {
			errs[v] = err
		}
	}

	if len(errs) > 0 {
		errorMessages := []string{}
		for k, v := range errs {
			errorMessages = append(errorMessages, fmt.Sprintf("error ensuring %s: %s", k, v.Error()))
		}
		combinedError := fmt.Sprintf(": %s", strings.Join(errorMessages, "; "))
		return ctrl.Result{}, errors.New(combinedError)
	}
	if requeue {
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) finalizeBackplaneConfig(ctx context.Context,
	backplaneConfig *backplanev1.MultiClusterEngine) (reconcile.Result, error) {

	result, err := r.ensureNoAllInternalEngineComponents(ctx, backplaneConfig)
	if err != nil {
		return ctrl.Result{}, err
	}
	if result != (ctrl.Result{}) {
		return result, nil
	}

	if utils.DeployOnOCP() {
		ocpConsole, err := r.CheckConsole(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		if ocpConsole {
			_, err := r.removePluginFromConsoleResource(ctx)
			if err != nil {
				log.Info("Error ensuring plugin is removed from console resource")
				return ctrl.Result{}, err
			}
		}
	}

	// Remove hypershift-addon ManagedClusterAddOn if present
	hypershiftAddon, err := renderer.RenderHypershiftAddon(backplaneConfig)
	if err != nil {
		return ctrl.Result{}, err
	}

	err = r.Client.Get(ctx, types.NamespacedName{Name: hypershiftAddon.GetName(),
		Namespace: hypershiftAddon.GetNamespace()}, hypershiftAddon)

	if err != nil {
		if !(apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err)) {
			log.Error(err, "error while looking for hypershift-addon ManagedClusterAddOn")
			return ctrl.Result{}, err
		}
	} else {
		log.Info("finalizing hypershift-addon ManagedClusterAddOn")
		err := r.Client.Delete(ctx, hypershiftAddon)
		if err != nil {
			log.Error(err, "error deleting hypershift-addon ManagedClusterAddOn")
			return ctrl.Result{}, err
		}

		// If wait time exceeds expected then uninstall may not be able to progress
		if time.Since(backplaneConfig.DeletionTimestamp.Time) < 3*time.Minute {
			terminatingCondition := status.NewCondition(backplanev1.MultiClusterEngineConditionType(backplanev1.MultiClusterEngineProgressing), metav1.ConditionTrue, status.WaitingForResourceReason, "Waiting for ManagedClusterAddOn hypershift-addon to terminate.")
			r.StatusManager.AddCondition(terminatingCondition)
		} else {
			terminatingCondition := status.NewCondition(backplanev1.MultiClusterEngineConditionType(backplanev1.MultiClusterEngineProgressing), metav1.ConditionFalse, status.WaitingForResourceReason, "ManagedClusterAddOn hypershift-addon still exists.")
			r.StatusManager.AddCondition(terminatingCondition)
		}

		return ctrl.Result{}, fmt.Errorf("waiting for 'hypershift-addon' ManagedClusterAddOn to be terminated before proceeding with uninstallation")
	}

	localCluster := &unstructured.Unstructured{}
	localCluster.SetGroupVersionKind(
		schema.GroupVersionKind{
			Group:   "cluster.open-cluster-management.io",
			Version: "v1",
			Kind:    "ManagedCluster",
		},
	)

	if err = r.Client.Get(ctx, types.NamespacedName{Name: backplaneConfig.Spec.LocalClusterName}, localCluster); err == nil { // If resource exists, delete
		log.Info(fmt.Sprintf("finalizing %s ManagedCluster custom resource", backplaneConfig.Spec.LocalClusterName))

		if err := r.Client.Delete(ctx, localCluster); err != nil {
			log.Error(err, fmt.Sprintf("error deleting %v ManagedCluster CR", backplaneConfig.Spec.LocalClusterName))
			return ctrl.Result{}, err
		}

		// If wait time exceeds expected then uninstall may not be able to progress
		if time.Since(backplaneConfig.DeletionTimestamp.Time) < 10*time.Minute {
			terminatingCondition := status.NewCondition(
				backplanev1.MultiClusterEngineConditionType(backplanev1.MultiClusterEngineProgressing),
				metav1.ConditionTrue, status.WaitingForResourceReason,
				fmt.Sprintf("Waiting for ManagedCluster %v to terminate.", backplaneConfig.Spec.LocalClusterName))

			r.StatusManager.AddCondition(terminatingCondition)
		} else {
			terminatingCondition := status.NewCondition(
				backplanev1.MultiClusterEngineConditionType(backplanev1.MultiClusterEngineProgressing),
				metav1.ConditionFalse, status.WaitingForResourceReason, fmt.Sprintf("ManagedCluster %v still exists.", backplaneConfig.Spec.LocalClusterName))

			r.StatusManager.AddCondition(terminatingCondition)
		}

		return ctrl.Result{}, fmt.Errorf(
			"waiting for '%v' ManagedCluster to be terminated before proceeding with uninstallation", backplaneConfig.Spec.LocalClusterName)

	} else if !apierrors.IsNotFound(err) && !errors.Is(err, errors.New("no matches for kind \"ManagedCluster\" in version \"cluster.open-cluster-management.io/v1\"")) { // Return error, if error is not not found error
		log.Error(err, fmt.Sprintf("error while looking for %v ManagedCluster CR", backplaneConfig.Spec.LocalClusterName))
		return ctrl.Result{}, err
	}

	clusterManager := &unstructured.Unstructured{}
	clusterManager.SetGroupVersionKind(
		schema.GroupVersionKind{
			Group:   "operator.open-cluster-management.io",
			Version: "v1",
			Kind:    "ClusterManager",
		},
	)

	if err = r.Client.Get(ctx, types.NamespacedName{Name: "cluster-manager"}, clusterManager); err == nil { // If resource exists, delete
		log.Info("finalizing cluster-manager custom resource")
		if err := r.Client.Delete(ctx, clusterManager); err != nil {
			return ctrl.Result{}, err
		}

		// If wait time exceeds expected then uninstall may not be able to progress
		if time.Since(backplaneConfig.DeletionTimestamp.Time) < 10*time.Minute {
			terminatingCondition := status.NewCondition(
				backplanev1.MultiClusterEngineConditionType(backplanev1.MultiClusterEngineProgressing),
				metav1.ConditionTrue, status.WaitingForResourceReason,
				"Waiting for ClusterManager cluster-manager to terminate.")

			r.StatusManager.AddCondition(terminatingCondition)
		} else {
			terminatingCondition := status.NewCondition(
				backplanev1.MultiClusterEngineConditionType(backplanev1.MultiClusterEngineProgressing),
				metav1.ConditionFalse, status.WaitingForResourceReason, "ClusterManager cluster-manager still exists.")

			r.StatusManager.AddCondition(terminatingCondition)
		}

		return ctrl.Result{}, fmt.Errorf(
			"waiting for 'cluster-manager' ClusterManager to be terminated before proceeding with uninstallation")

	} else if !apierrors.IsNotFound(err) { // Return error, if error is not not found error
		return ctrl.Result{}, err
	}

	ocmHubNamespace := &corev1.Namespace{}

	if err = r.Client.Get(ctx, types.NamespacedName{Name: "open-cluster-management-hub"}, ocmHubNamespace); err == nil {
		// If wait time exceeds expected then uninstall may not be able to progress
		if time.Since(backplaneConfig.DeletionTimestamp.Time) < 10*time.Minute {
			terminatingCondition := status.NewCondition(
				backplanev1.MultiClusterEngineConditionType(
					backplanev1.MultiClusterEngineProgressing), metav1.ConditionTrue, status.WaitingForResourceReason,
				"Waiting for namespace open-cluster-management-hub to terminate.")

			r.StatusManager.AddCondition(terminatingCondition)
		} else {
			terminatingCondition := status.NewCondition(
				backplanev1.MultiClusterEngineConditionType(backplanev1.MultiClusterEngineProgressing),
				metav1.ConditionFalse, status.WaitingForResourceReason,
				"Namespace open-cluster-management-hub still exists.")

			r.StatusManager.AddCondition(terminatingCondition)
		}

		return ctrl.Result{}, fmt.Errorf(
			"waiting for 'open-cluster-management-hub' namespace to be terminated before proceeding with uninstallation")

	} else if !apierrors.IsNotFound(err) { // Return error, if error is not not found error
		return ctrl.Result{}, err
	}

	globalSetNamespace := &corev1.Namespace{}
	if err = r.Client.Get(ctx, types.NamespacedName{Name: "open-cluster-management-global-set"}, globalSetNamespace); err == nil {
		if err := r.Client.Delete(ctx, globalSetNamespace); err != nil {
			return ctrl.Result{}, err
		}

	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	localClusterNS := &corev1.Namespace{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: backplaneConfig.Spec.LocalClusterName}, localClusterNS); err == nil {
		// If wait time exceeds expected then uninstall may not be able to progress
		if backplaneConfig.GetDeletionTimestamp() != nil {
			deletionTime := backplaneConfig.GetDeletionTimestamp().Time
			if time.Since(deletionTime) < 10*time.Minute {
				terminatingCondition := status.NewCondition(
					backplanev1.MultiClusterEngineConditionType(
						backplanev1.MultiClusterEngineProgressing), metav1.ConditionTrue, status.WaitingForResourceReason,
					fmt.Sprintf("Waiting for namespace %v to terminate.", backplaneConfig.Spec.LocalClusterName))

				r.StatusManager.AddCondition(terminatingCondition)
			}
		} else {
			terminatingCondition := status.NewCondition(
				backplanev1.MultiClusterEngineConditionType(backplanev1.MultiClusterEngineProgressing),
				metav1.ConditionFalse, status.WaitingForResourceReason,
				fmt.Sprintf("Namespace %v still exists.", backplaneConfig.Spec.LocalClusterName))

			r.StatusManager.AddCondition(terminatingCondition)
		}

		return ctrl.Result{}, fmt.Errorf("waiting for '%v' namespace to be terminated before proceeding with uninstallation", backplaneConfig.Spec.LocalClusterName)

	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) getBackplaneConfig(ctx context.Context, req ctrl.Request) (
	*backplanev1.MultiClusterEngine, error) {
	backplaneConfig := &backplanev1.MultiClusterEngine{}
	err := r.Client.Get(ctx, req.NamespacedName, backplaneConfig)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			r.Log.Info("BackplaneConfig resource not found. Ignoring since object must be deleted")
			return nil, err
		}
		// Error reading the object - requeue the request.
		return nil, err
	}
	return backplaneConfig, nil
}

// ensureUnstructuredResource ensures that the unstructured resource is applied in the cluster properly
func (r *MultiClusterEngineReconciler) ensureUnstructuredResource(ctx context.Context,
	bpc *backplanev1.MultiClusterEngine, u *unstructured.Unstructured) (ctrl.Result, error) {

	found := &unstructured.Unstructured{}
	found.SetGroupVersionKind(u.GroupVersionKind())

	utils.AddBackplaneConfigLabels(u, bpc.Name)

	// Try to get API group instance
	err := r.Client.Get(ctx, types.NamespacedName{
		Name:      u.GetName(),
		Namespace: u.GetNamespace(),
	}, found)
	if err != nil && apierrors.IsNotFound(err) {
		// Ensure the controller reference is applied to the resource before proceeding.
		if err := r.ApplyControllerReference(bpc, u); err != nil {
			return ctrl.Result{}, err
		}

		// Resource doesn't exist so create it
		err := r.Client.Create(ctx, u)
		if err != nil {
			// Creation failed
			r.Log.Error(err, "Failed to create new instance")
			return ctrl.Result{}, err
		}
		// Creation was successful
		r.Log.Info("Creating resource", "Name", u.GetName(), "Kind", u.GetKind())
		return ctrl.Result{}, nil

	} else if err != nil {
		// Error that isn't due to the resource not existing
		r.Log.Error(err, "Failed to get resource")
		return ctrl.Result{}, err
	}

	// For CRDs, ensure labels from the template are applied to existing resources.
	// The CAPI conversion webhook requires contract version labels on provider CRDs,
	// and other controllers may strip them during reconciliation.
	if u.GetKind() == "CustomResourceDefinition" {
		desiredLabels := u.GetLabels()
		existingLabels := found.GetLabels()
		needsUpdate := false
		if existingLabels == nil {
			existingLabels = make(map[string]string)
		}
		for k, v := range desiredLabels {
			existingValue, exists := existingLabels[k]
			if !exists || existingValue != v {
				existingLabels[k] = v
				needsUpdate = true
			}
		}
		if needsUpdate {
			found.SetLabels(existingLabels)
			if err := r.Client.Update(ctx, found); err != nil {
				r.Log.Error(err, "Failed to update CRD labels", "Name", u.GetName())
				return ctrl.Result{}, err
			}
		}
	}

	return ctrl.Result{}, nil
}

// defaultAnnotations defines annotations that should be set on all MCE instances
// if not already present. Add new default annotations here.
var defaultAnnotations = map[string]string{
	utils.AnnotationResourceAdoptionPolicy: "Strict",
	// Future default annotations can be added here
}

// setDefaultAnnotations applies default values for any missing annotations
// Returns true if any annotations were added
func setDefaultAnnotations(m *backplanev1.MultiClusterEngine) bool {
	updated := false
	annotations := m.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}

	for key, defaultValue := range defaultAnnotations {
		if _, exists := annotations[key]; !exists {
			annotations[key] = defaultValue
			updated = true
			log.Info("Setting default annotation", "annotation", key, "value", defaultValue)
		}
	}

	if updated {
		m.SetAnnotations(annotations)
	}

	return updated
}

func (r *MultiClusterEngineReconciler) setDefaults(ctx context.Context, m *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	updateNecessary := false
	if !utils.AvailabilityConfigIsValid(m.Spec.AvailabilityConfig) {
		m.Spec.AvailabilityConfig = backplanev1.HAHigh
		updateNecessary = true
	}

	if len(m.Spec.TargetNamespace) == 0 {
		m.Spec.TargetNamespace = backplanev1.DefaultTargetNamespace
		updateNecessary = true
	}

	if m.Spec.NetworkPolicies == nil {
		m.Spec.NetworkPolicies = &backplanev1.NetworkPoliciesConfig{Enabled: true}
		updateNecessary = true
	}

	if utils.DeployOnOCP() {
		currentClusterVersion, err := r.getClusterVersion(ctx)
		if err != nil {
			return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to detect clusterversion")
		}
		os.Setenv("ACM_HUB_OCP_VERSION", currentClusterVersion)
	}

	if r.promoteEnabledPreviewComponents(m) {
		updateNecessary = true
	}

	if utils.SetDefaultComponents(m) {
		updateNecessary = true
	}

	clusterAPIDisabled, err := r.enforceClusterAPIExclusivity(ctx, m)
	if err != nil {
		return ctrl.Result{}, err
	}
	if clusterAPIDisabled {
		updateNecessary = true
	}

	// Set default annotations if not specified
	if setDefaultAnnotations(m) {
		updateNecessary = true
	}

	// Prune preview components after their preferences have been applied to the
	// stable components and defaults have been computed.
	for _, preview := range backplanev1.PreviewComponents {
		if m.Prune(preview) {
			log.Info("Pruning preview component", "preview", preview)
			updateNecessary = true
		}
	}

	// Automatically prune components that have been removed from MCE entirely.
	// This allows clusters upgrading from a version where the component still
	// existed to be cleanly migrated without requiring manual user intervention.
	for _, removed := range backplanev1.RemovedComponents {
		if m.Prune(removed) {
			log.Info("Pruning removed component", "component", removed)
			updateNecessary = true
		}
	}

	if utils.DeployOnOCP() {
		// Set and store cluster Ingress domain for use later
		clusterIngressDomain, err := r.getClusterIngressDomain(ctx, m)
		if err != nil {
			return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to detect cluster ingress domain")
		}

		// Set OCP version as env var, so that charts can render this value
		os.Setenv("ACM_CLUSTER_INGRESS_DOMAIN", clusterIngressDomain)

		consoleURL, err := r.getConsoleURL(ctx)
		if err != nil {
			log.Info("Failed to detect console URL, fleet-navigation link may be empty", "error", err)
		} else if err := os.Setenv("ACM_HUB_CONSOLE_URL", consoleURL); err != nil {
			return ctrl.Result{}, pkgerrors.Wrapf(err, "failed to set ACM_HUB_CONSOLE_URL")
		}

		currentClusterVersion := os.Getenv("ACM_HUB_OCP_VERSION")
		currentVersion, err := semver.NewVersion(currentClusterVersion)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to convert currentClusterVersion %s to semver compatible value for comparison", currentClusterVersion))
			return ctrl.Result{}, err
		}
		// -0 allows for prerelease builds to pass the validation.
		// If -0 is removed, developer/rc builds will not pass this check
		constraint, err := semver.NewConstraint(">= 4.10.0-0")
		if err != nil {
			log.Error(err, "Failed to set constraint of minimum supported version for plugins")
			return ctrl.Result{}, err
		}

		if constraint.Check(currentVersion) {
			// If ConsoleMCE config already exists, then don't overwrite it
			if !m.ComponentPresent(backplanev1.ConsoleMCE) {
				log.Info("Dynamic plugins are supported. ConsoleMCE Config is not detected. Enabling ConsoleMCE")
				m.Enable(backplanev1.ConsoleMCE)
				updateNecessary = true
			}
		} else {
			if m.Enabled(backplanev1.ConsoleMCE) {
				log.Info("Dynamic plugins are not supported. Disabling MCE console")
				m.Disable(backplanev1.ConsoleMCE)
				updateNecessary = true
			}
		}
	}

	// Apply defaults to server
	if updateNecessary {
		log.Info("Setting defaults")
		err := r.Client.Update(ctx, m)
		if err != nil {
			log.Error(err, "Failed to update MultiClusterEngine")
			return ctrl.Result{}, err
		}
		log.Info("MultiClusterEngine successfully updated")
		return ctrl.Result{Requeue: true}, nil
	} else {
		return ctrl.Result{}, nil
	}
}

func (r *MultiClusterEngineReconciler) promoteEnabledPreviewComponents(
	m *backplanev1.MultiClusterEngine,
) bool {
	updated := false
	for _, preview := range backplanev1.PreviewComponents {
		if !m.Enabled(preview) {
			continue
		}
		stable, exists := backplanev1.PreviewToStable[preview]
		if !exists || !utils.ShouldEnablePreviewStable(m, stable) {
			continue
		}
		_, stableExists := r.getComponentConfig(m.Spec.Overrides.Components, stable)
		if !m.Enabled(stable) {
			m.Enable(stable)
			updated = true
		}
		if preview == backplanev1.ClusterAPIProviderKubeVirtPreview &&
			!stableExists && r.transferCAPKPreviewOverrides(m) {
			updated = true
		}
	}
	return updated
}

func (r *MultiClusterEngineReconciler) transferCAPKPreviewOverrides(
	m *backplanev1.MultiClusterEngine,
) bool {
	previewConfig, exists := r.getComponentConfig(
		m.Spec.Overrides.Components,
		backplanev1.ClusterAPIProviderKubeVirtPreview,
	)
	if !exists {
		return false
	}
	for i := range m.Spec.Overrides.Components {
		if m.Spec.Overrides.Components[i].Name == backplanev1.ClusterAPIProviderKubeVirt {
			m.Spec.Overrides.Components[i].ConfigOverrides = previewConfig.ConfigOverrides
			return true
		}
	}
	return false
}

/*
EnsureDeprecatedResourceCleanup ensures that a given Kubernetes resource is deleted if it exists.
It first attempts to fetch the resource, logs if it is already being deleted, and then proceeds
with deletion if necessary.

Parameters:
  - ctx: The context for managing request deadlines and cancellations.
  - obj: The Kubernetes resource (client.Object) to check and delete.

Returns:
  - ctrl.Result: An empty result indicating no requeue is needed.
  - error: Any error encountered while fetching or deleting the resource.
*/
func (r *MultiClusterEngineReconciler) EnsureDeprecatedResourceCleanup(ctx context.Context, obj client.Object) (
	ctrl.Result, error) {
	/*
	   Resources can be either namespace-scoped or cluster-scoped.
	   To accommodate both cases, we first initialize `key` with only the resource name.
	   If the resource is namespace-scoped, we then set the namespace accordingly.
	*/
	key := types.NamespacedName{Name: obj.GetName()}

	// Only set the namespace if the resource is namespace-scoped
	if obj.GetNamespace() != "" {
		key.Namespace = obj.GetNamespace()
	}

	/*
		Since we are disabling the cache for specific resources, some of the data in the object structure is dropped.
		By converting the resource, we can get those fields back without needing to cache the resource kinds.
	*/
	resource := &unstructured.Unstructured{}
	if err := r.Scheme.Convert(obj, resource, nil); err != nil {
		log.Error(err, "failed to convert unstructured object")
	}

	// Fetch the deprecated resource
	if err := r.Client.Get(ctx, key, resource); err != nil {
		// Resource not found, no cleanup needed
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		// CRD does not exist (e.g., monitoring CRDs on non-OCP clusters), nothing to clean up
		if apimeta.IsNoMatchError(err) {
			return ctrl.Result{}, nil
		}

		log.Error(err, "Failed to get resource", "Kind", resource.GetKind(),
			"Name", resource.GetName(), "Namespace", resource.GetNamespace())
		return ctrl.Result{}, err
	}

	// Check if resource is already marked for deletion
	if obj.GetDeletionTimestamp() != nil {
		log.Info("Waiting for resource to be terminated", "Kind", resource.GetKind(),
			"Name", resource.GetName(), "Namespace", resource.GetNamespace(),
			"DeletionTimestamp", resource.GetDeletionTimestamp())

		return ctrl.Result{RequeueAfter: utils.FastRefreshInterval}, nil
	}

	// Delete the resource
	log.Info("Deleting deprecated resource", "Kind", resource.GetKind(), "Name", resource.GetName(),
		"Namespace", resource.GetNamespace())

	if err := r.Client.Delete(ctx, resource); err != nil {
		log.Error(err, "Failed to delete resource", "Kind", resource.GetKind(),
			"Name", resource.GetName(), "Namespace", resource.GetNamespace())
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) enforceClusterAPIExclusivity(
	ctx context.Context,
	m *backplanev1.MultiClusterEngine,
) (bool, error) {
	if !m.RequestsClusterAPI() {
		return false, nil
	}

	mceList := &backplanev1.MultiClusterEngineList{}
	if err := r.Client.List(ctx, mceList); err != nil {
		return false, fmt.Errorf("unable to list MultiClusterEngines: %w", err)
	}

	owner := m.DeepCopy()
	for i := range mceList.Items {
		candidate := &mceList.Items[i]
		if candidate.Name == m.Name && candidate.Namespace == m.Namespace {
			continue
		}
		if !candidate.RequestsClusterAPI() {
			continue
		}
		if clusterAPIOwnerPrecedes(candidate, owner) {
			owner = candidate.DeepCopy()
		}
	}

	if owner.Name == m.Name && owner.Namespace == m.Namespace {
		return false, nil
	}

	log.Info(
		"Disabling Cluster API because another MultiClusterEngine owns it",
		"owner", owner.Name,
	)
	for _, component := range []string{
		backplanev1.ClusterAPI,
		backplanev1.ClusterAPIPreview,
		backplanev1.ClusterAPIProviderOA,
		backplanev1.ClusterAPIProviderOAPreview,
		backplanev1.ClusterAPIProviderKubeVirt,
		backplanev1.ClusterAPIProviderKubeVirtPreview,
	} {
		m.Disable(component)
	}
	return true, nil
}

func clusterAPIOwnerPrecedes(candidate, owner *backplanev1.MultiClusterEngine) bool {
	if !candidate.CreationTimestamp.Equal(&owner.CreationTimestamp) {
		return candidate.CreationTimestamp.Before(&owner.CreationTimestamp)
	}
	if candidate.Namespace != owner.Namespace {
		return candidate.Namespace < owner.Namespace
	}
	return candidate.Name < owner.Name
}

func (r *MultiClusterEngineReconciler) validateNamespace(ctx context.Context, m *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	newNs := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: m.Spec.TargetNamespace,
		},
	}
	checkNs := &corev1.Namespace{}
	err := r.Client.Get(context.TODO(), types.NamespacedName{Name: m.Spec.TargetNamespace}, checkNs)
	if err != nil && apierrors.IsNotFound(err) {
		if err := ctrl.SetControllerReference(m, newNs, r.Scheme); err != nil {
			return ctrl.Result{}, pkgerrors.Wrapf(err, "Error setting controller reference on resource %s",
				m.Spec.TargetNamespace)
		}

		err = r.Client.Create(context.TODO(), newNs)
		if err != nil {
			log.Error(err, "Could not create namespace")
			return ctrl.Result{}, err
		}

		log.Info("Namespace created")
		return ctrl.Result{Requeue: true}, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// validateImagePullSecret returns an error if the namespace in spec.targetNamespace does not have a secret
// with the name in spec.imagePullSecret.
func (r *MultiClusterEngineReconciler) validateImagePullSecret(ctx context.Context, m *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {
	if m.Spec.ImagePullSecret == "" {
		return ctrl.Result{}, nil
	}

	pullSecret := &corev1.Secret{}
	err := r.Client.Get(context.TODO(), types.NamespacedName{
		Name:      m.Spec.ImagePullSecret,
		Namespace: m.Spec.TargetNamespace,
	}, pullSecret)
	if apierrors.IsNotFound(err) {
		missingPullSecret := status.NewCondition(
			backplanev1.MultiClusterEngineConditionType(backplanev1.MultiClusterEngineProgressing),
			metav1.ConditionFalse, status.RequirementsNotMetReason,
			fmt.Sprintf("Could not find imagePullSecret %s in namespace %s", m.Spec.ImagePullSecret,
				m.Spec.TargetNamespace))

		r.StatusManager.AddCondition(missingPullSecret)
		return ctrl.Result{}, err
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) getClusterVersion(ctx context.Context) (string, error) {
	// If Unit test
	if val, ok := os.LookupEnv("UNIT_TEST"); ok && val == "true" {
		if _, exists := os.LookupEnv("ACM_HUB_OCP_VERSION"); exists {
			return os.Getenv("ACM_HUB_OCP_VERSION"), nil
		}
		return "4.99.99", nil
	}

	clusterVersion := &configv1.ClusterVersion{}
	err := r.Client.Get(ctx, types.NamespacedName{Name: "version"}, clusterVersion)
	if err != nil {
		r.Log.Error(err, "Failed to detect clusterversion")
		return "", err
	}

	if len(clusterVersion.Status.History) == 0 {
		r.Log.Error(err, "Failed to detect status in clusterversion.status.history")
		return "", err
	}
	return clusterVersion.Status.History[0].Version, nil
}

// +kubebuilder:rbac:groups="config.openshift.io",resources="ingresses",verbs=get;list;watch

func (r *MultiClusterEngineReconciler) getConsoleURL(ctx context.Context) (string, error) {
	if val, ok := os.LookupEnv("UNIT_TEST"); ok && val == "true" {
		return "https://console-openshift-console.apps.installer-test-cluster.dev00.red-chesterfield.com", nil
	}

	console := &configv1.Console{}
	err := r.Client.Get(ctx, types.NamespacedName{Name: "cluster"}, console)
	if err != nil {
		r.Log.Error(err, "Failed to get console config")
		return "", err
	}

	if console.Status.ConsoleURL == "" {
		return "", fmt.Errorf("consoleURL not found or empty in Console config")
	}
	return console.Status.ConsoleURL, nil
}

func (r *MultiClusterEngineReconciler) getClusterIngressDomain(ctx context.Context, mce *backplanev1.MultiClusterEngine) (string, error) {
	// If Unit test
	if val, ok := os.LookupEnv("UNIT_TEST"); ok && val == "true" {
		return "apps.installer-test-cluster.dev00.red-chesterfield.com", nil
	}

	clusterIngress := &configv1.Ingress{}
	err := r.Client.Get(ctx, types.NamespacedName{Name: "cluster"}, clusterIngress)
	if err != nil {
		r.Log.Error(err, "Failed to detect cluster ingress")
		return "", err
	}

	if clusterIngress.Spec.Domain == "" {
		r.Log.Error(err, "Domain not found or empty in Ingress")
		return "", fmt.Errorf("Domain not found or empty in Ingress")
	}
	return clusterIngress.Spec.Domain, nil
}

// CheckDeprecatedFieldUsage inspects the annotations on m for deprecated keys
// (image overrides CM, image repo, kubeconfig, MCE pause, and ignore OCP
// version) and logs a warning the first time each is seen. Subsequent calls
// with the same key are silent because the warning is recorded in
// r.DeprecatedFields, which is lazily initialized on first call.
func (r *MultiClusterEngineReconciler) CheckDeprecatedFieldUsage(m *backplanev1.MultiClusterEngine) {
	a := m.GetAnnotations()
	df := []struct {
		name      string
		isPresent bool
	}{
		{utils.DeprecatedAnnotationIgnoreOCPVersion, a[utils.DeprecatedAnnotationIgnoreOCPVersion] != ""},
		{utils.DeprecatedAnnotationImageOverridesCM, a[utils.DeprecatedAnnotationImageOverridesCM] != ""},
		{utils.DeprecatedAnnotationImageRepo, a[utils.DeprecatedAnnotationImageRepo] != ""},
		{utils.DeprecatedAnnotationKubeconfig, a[utils.DeprecatedAnnotationKubeconfig] != ""},
		{utils.DeprecatedAnnotationMCEPause, a[utils.DeprecatedAnnotationMCEPause] != ""},
	}

	if r.DeprecatedFields == nil {
		r.DeprecatedFields = make(map[string]bool)
	}

	for _, f := range df {
		if f.isPresent && !r.DeprecatedFields[f.name] {
			r.Log.Info(fmt.Sprintf("Warning: %s field usage is deprecated in operator.", f.name))
			r.DeprecatedFields[f.name] = true
		}
	}
}

func ensureCRDWithRetry(ctx context.Context, c client.Client, crd *unstructured.Unstructured) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		return EnsureCRD(ctx, c, crd.DeepCopy())
	})
}

// EnsureCRD creates crd in the cluster via c, or updates it if it already
// exists. On update it preserves any existing caBundle in the conversion
// webhook's clientConfig (e.g. injected by cert-manager on vanilla K8s) and
// copies the existing resourceVersion into crd before writing. If the existing
// CRD carries the MCE-ignore annotation, the update is skipped entirely.
func EnsureCRD(ctx context.Context, c client.Client, crd *unstructured.Unstructured) error {
	existingCRD := &unstructured.Unstructured{}
	existingCRD.SetGroupVersionKind(crd.GroupVersionKind())
	if err := c.Get(ctx, types.NamespacedName{Name: crd.GetName()}, existingCRD); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Creating CRD", "Name", crd.GetName())
			if err = c.Create(ctx, crd); err != nil {
				return fmt.Errorf("error creating CRD '%s': %w", crd.GetName(), err)
			}
			return nil
		}
		return fmt.Errorf("error getting CRD '%s': %w", crd.GetName(), err)
	} else {
		// CRD already exists. Update and return
		if utils.AnnotationPresent(utils.AnnotationMCEIgnore, existingCRD) {
			log.Info("CRD has ignore label. Skipping update.", "Name", crd.GetName())
			return nil
		}

		preserveCRDMetadata(existingCRD, crd)

		// Preserve caBundle from existing CRD if it exists (injected by cert-manager in vanilla K8s)
		existingCABundle, found, err := unstructured.NestedString(existingCRD.Object, "spec", "conversion", "webhook", "clientConfig", "caBundle")
		if err == nil && found && existingCABundle != "" {
			// Set the caBundle in the new CRD to match the existing one
			if err := unstructured.SetNestedField(crd.Object, existingCABundle, "spec", "conversion", "webhook", "clientConfig", "caBundle"); err != nil {
				return fmt.Errorf("error preserving caBundle in CRD '%s': %w", crd.GetName(), err)
			}
			log.V(1).Info("Preserved caBundle in CRD update", "Name", crd.GetName())
		}

		// Set resource version for update
		crd.SetResourceVersion(existingCRD.GetResourceVersion())

		// log.Info("Updating CRD", "Name", crd.GetName())
		if err = c.Update(ctx, crd); err != nil {
			return fmt.Errorf("error updating CRD '%s': %w", crd.GetName(), err)
		}
	}

	return nil
}

// preserveCRDMetadata copies labels and annotations from an existing CRD into
// the desired CRD when the desired resource does not define those keys.
func preserveCRDMetadata(existingCRD, desiredCRD *unstructured.Unstructured) {
	desiredLabels := desiredCRD.GetLabels()
	if desiredLabels == nil {
		desiredLabels = map[string]string{}
	}
	for key, value := range existingCRD.GetLabels() {
		if _, found := desiredLabels[key]; !found {
			desiredLabels[key] = value
		}
	}
	desiredCRD.SetLabels(desiredLabels)

	desiredAnnotations := desiredCRD.GetAnnotations()
	if desiredAnnotations == nil {
		desiredAnnotations = map[string]string{}
	}
	for key, value := range existingCRD.GetAnnotations() {
		if _, found := desiredAnnotations[key]; !found {
			desiredAnnotations[key] = value
		}
	}
	desiredCRD.SetAnnotations(desiredAnnotations)
}

// GetDeprecatedResources returns a list of formerly-managed Kubernetes objects
// (Services, ClusterRoles, ClusterRoleBindings) that should be garbage-collected
// on upgrade. The returned objects carry only the metadata needed for deletion;
// namespace-scoped entries use m.Spec.TargetNamespace.
func (r *MultiClusterEngineReconciler) GetDeprecatedResources(m *backplanev1.MultiClusterEngine) []client.Object {
	return []client.Object{
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "webhook-service",
				Namespace: m.Spec.TargetNamespace,
			},
		},
		&rbacv1.ClusterRoleBinding{
			TypeMeta:   metav1.TypeMeta{Kind: "ClusterRoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: "open-cluster-management:hypershift-preview:hypershift-addon-manager"},
		},
		&rbacv1.ClusterRole{
			TypeMeta:   metav1.TypeMeta{Kind: "ClusterRole"},
			ObjectMeta: metav1.ObjectMeta{Name: "open-cluster-management:hypershift-preview:hypershift-addon-manager"},
		},
		// Deprecated: cluster-proxy RBAC resources renamed from cluster-proxy-addon to cluster-proxy
		// to align with upstream (open-cluster-management-io/cluster-proxy). Old resources must be
		// explicitly cleaned up on upgrade as the operator creates new-named resources and never
		// touches the old ones.
		&rbacv1.ClusterRole{
			TypeMeta:   metav1.TypeMeta{Kind: "ClusterRole"},
			ObjectMeta: metav1.ObjectMeta{Name: "open-cluster-management:cluster-proxy-addon:addon-manager"},
		},
		&rbacv1.ClusterRoleBinding{
			TypeMeta:   metav1.TypeMeta{Kind: "ClusterRoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: "open-cluster-management:cluster-proxy-addon:addon-manager"},
		},
		&rbacv1.Role{
			TypeMeta:   metav1.TypeMeta{Kind: "Role"},
			ObjectMeta: metav1.ObjectMeta{Name: "open-cluster-management:cluster-proxy-addon:addon-manager", Namespace: m.Spec.TargetNamespace},
		},
		&rbacv1.RoleBinding{
			TypeMeta:   metav1.TypeMeta{Kind: "RoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: "open-cluster-management:cluster-proxy-addon:addon-manager", Namespace: m.Spec.TargetNamespace},
		},
		// Console monitoring resources removed in MCE 2.7 / ACM 2.17
		&rbacv1.Role{
			TypeMeta:   metav1.TypeMeta{Kind: "Role"},
			ObjectMeta: metav1.ObjectMeta{Name: "console-metrics-monitor", Namespace: m.Spec.TargetNamespace},
		},
		&rbacv1.RoleBinding{
			TypeMeta:   metav1.TypeMeta{Kind: "RoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: "console-metrics-monitor", Namespace: m.Spec.TargetNamespace},
		},
		&monitorv1.PrometheusRule{
			ObjectMeta: metav1.ObjectMeta{Name: "acm-console-prometheus-rules", Namespace: m.Spec.TargetNamespace},
		},
		&monitorv1.ServiceMonitor{
			ObjectMeta: metav1.ObjectMeta{Name: "console-mce-monitor", Namespace: m.Spec.TargetNamespace},
		},
	}
}

/*
CleanupVersionedAddOnTemplates removes old versioned managed-serviceaccount AddOnTemplates.
Starting in MCE 2.17, managed-serviceaccount uses an unversioned AddOnTemplate name.
This function cleans up any old versioned AddOnTemplates (e.g., managed-serviceaccount-2.11)
that may exist from earlier MCE versions to prevent accumulation after upgrades.
Only templates owned by the current MultiClusterEngine instance are cleaned up.
*/
func (r *MultiClusterEngineReconciler) CleanupVersionedAddOnTemplates(ctx context.Context, mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	log := log.WithValues("Cleanup", "VersionedAddOnTemplates")

	// Pattern to match versioned AddOnTemplate names like "managed-serviceaccount-2.11"
	versionedPattern := regexp.MustCompile(`^managed-serviceaccount-2\.\d+$`)

	// List all AddOnTemplates
	addOnTemplateList := &addonv1alpha1.AddOnTemplateList{}
	if err := r.Client.List(ctx, addOnTemplateList); err != nil {
		if apimeta.IsNoMatchError(err) {
			// AddOnTemplate CRD does not exist yet, this can happen during a fresh install
			log.Info("AddOnTemplate CRD not available yet, skipping cleanup")
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to list AddOnTemplates")
		return ctrl.Result{}, err
	}

	// Find and delete versioned managed-serviceaccount AddOnTemplates owned by this MCE
	for _, template := range addOnTemplateList.Items {
		if versionedPattern.MatchString(template.Name) {
			// Skip if already being deleted
			if template.DeletionTimestamp != nil {
				log.Info("AddOnTemplate is already being deleted", "name", template.Name)
				continue
			}

			// Check if the template is owned by the current MultiClusterEngine instance
			isOwnedByMCE := false
			for _, ownerRef := range template.GetOwnerReferences() {
				if ownerRef.Kind == "MultiClusterEngine" && ownerRef.Name == mce.Name {
					isOwnedByMCE = true
					break
				}
			}

			if !isOwnedByMCE {
				log.Info("Skipping AddOnTemplate not owned by this MultiClusterEngine",
					"name", template.Name,
					"mce", mce.Name)
				continue
			}

			log.Info("Deleting old versioned AddOnTemplate", "name", template.Name)
			if err := r.Client.Delete(ctx, &template); err != nil {
				log.Error(err, "Failed to delete versioned AddOnTemplate", "name", template.Name)
				return ctrl.Result{}, err
			}
		}
	}

	return ctrl.Result{}, nil
}
