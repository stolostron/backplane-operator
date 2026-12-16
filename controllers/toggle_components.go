package controllers

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"

	semver "github.com/Masterminds/semver"
	configv1 "github.com/openshift/api/config/v1"

	backplanev1 "github.com/stolostron/backplane-operator/api/v1"
	"github.com/stolostron/backplane-operator/pkg/foundation"
	"github.com/stolostron/backplane-operator/pkg/hive"
	renderer "github.com/stolostron/backplane-operator/pkg/rendering"
	"github.com/stolostron/backplane-operator/pkg/status"
	"github.com/stolostron/backplane-operator/pkg/toggle"
	"github.com/stolostron/backplane-operator/pkg/utils"
	"github.com/stolostron/backplane-operator/pkg/version"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	operatorv1 "github.com/openshift/api/operator/v1"

	"github.com/pkg/errors"
)

// handleRenderErrors logs render errors, sets a ComponentFailure status condition on the MCE,
// and returns a non-nil error to trigger controller-runtime exponential backoff.
func (r *MultiClusterEngineReconciler) handleRenderErrors(
	errs []error, component string, mce *backplanev1.MultiClusterEngine,
) (ctrl.Result, error) {
	renderErr := fmt.Errorf("failed to render chart for %s: %w", component, stderrors.Join(errs...))
	log.Error(renderErr, "Template render failed", "component", component)

	condType := fmt.Sprintf("%v: %v", backplanev1.MultiClusterEngineComponentFailure, component)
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

var clusterManagementAddOnGVK = schema.GroupVersionKind{
	Group:   "addon.open-cluster-management.io",
	Version: "v1alpha1",
	Kind:    "ClusterManagementAddOn",
}

func (r *MultiClusterEngineReconciler) ensureConsoleMCE(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "console-mce-console", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ConsoleMCE); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ConsoleMCE)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides,
		r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ConsoleMCE), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ConsoleMCE); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	// Check console-mce deployment health before adding plugin
	consoleDeployment := &appsv1.Deployment{}
	err := r.Client.Get(ctx, namespacedName, consoleDeployment)
	if err != nil {
		log.Error(err, "Failed to get console-mce deployment for addon. Requeuing.")
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}

	for _, dc := range consoleDeployment.Status.Conditions {
		if dc.Type == appsv1.DeploymentAvailable && dc.Status == corev1.ConditionTrue {
			return r.addPluginToConsoleResource(ctx)
		}
	}

	log.Info("MCE console is not yet available. Waiting to enable console plugin")
	return ctrl.Result{RequeueAfter: requeuePeriod}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoConsoleMCE(ctx context.Context, mce *backplanev1.MultiClusterEngine,
	ocpConsole bool) (ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "console-mce-console", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ConsoleMCE); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	if !ocpConsole {
		// If Openshift console is disabled then no cleanup to be done, because MCE console cannot be installed
		r.StatusManager.AddComponent(status.ConsoleUnavailableStatus{
			NamespacedName: types.NamespacedName{Name: "console-mce-console", Namespace: mce.Spec.TargetNamespace},
		})
		return ctrl.Result{}, nil
	}
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	result, err := r.removePluginFromConsoleResource(ctx)
	if err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ConsoleMCE)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ConsoleMCE), mce)
	}

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete Console MCE template: %s || %s || %s", template.GetName(),
				template.GetAPIVersion(), template.GetNamespace()))

			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureManagedServiceAccount(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	r.StatusManager.RemoveComponent(toggle.DisabledStatus(types.NamespacedName{Name: "managedservice",
		Namespace: mce.Spec.TargetNamespace}, []*unstructured.Unstructured{}))

	// from 2.9, we change the managed-serviceaccount to a template type addon, so the agent will be managed by the
	// global addon manager, no need to add the managed-serviceaccount-addon-manager deployment as a component here
	r.StatusManager.AddComponent(status.NewPresentStatus(types.NamespacedName{Name: "managed-serviceaccount"},
		clusterManagementAddOnGVK))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ManagedServiceAccount); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ManagedServiceAccount)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ManagedServiceAccount), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ManagedServiceAccount); err != nil {
		return result, err
	}

	// Applies all templates
	missingCRDErrorOccured := false
	for _, template := range templates {
		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			if apimeta.IsNoMatchError(errors.Unwrap(err)) || apierrors.IsNotFound(err) {
				// addon CRD does not yet exist. Replace status.
				log.Info("Couldn't apply template for managed-serviceaccount due to missing CRD", "error is", err.Error())

				missingCRDErrorOccured = true
				r.StatusManager.AddComponent(clusterManagementAddOnNotFoundStatus("managed-serviceaccount",
					mce.Spec.TargetNamespace))
			} else {
				return result, err
			}
		}
	}

	if missingCRDErrorOccured {
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoManagedServiceAccount(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ManagedServiceAccount); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ManagedServiceAccount)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)
	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ManagedServiceAccount), mce)
	}

	r.StatusManager.AddComponent(toggle.DisabledStatus(types.NamespacedName{Name: "managedservice",
		Namespace: mce.Spec.TargetNamespace}, []*unstructured.Unstructured{}))

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		if template.GetKind() == foundation.ClusterManagementAddonKind && !foundation.CanInstallAddons(ctx, r.Client) {
			// Can't delete ClusterManagementAddon if Kind doesn't exists
			continue
		}
		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, "Failed to delete MSA template")
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureFleetNavigation(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	r.StatusManager.RemoveComponent(toggle.DisabledStatus(types.NamespacedName{Name: backplanev1.FleetNavigation,
		Namespace: mce.Spec.TargetNamespace}, []*unstructured.Unstructured{}))

	r.StatusManager.AddComponent(status.NewPresentStatus(types.NamespacedName{Name: backplanev1.FleetNavigation},
		clusterManagementAddOnGVK))

	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.FleetNavigation); err != nil {
		return result, err
	}

	chartPath := r.fetchChartOrCRDPath(backplanev1.FleetNavigation)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.FleetNavigation), mce)
	}

	missingCRDErrorOccured := false
	for _, template := range templates {
		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			if apimeta.IsNoMatchError(errors.Unwrap(err)) || apierrors.IsNotFound(err) {
				log.Info("Couldn't apply template for fleet-navigation due to missing CRD", "error is", err.Error())
				missingCRDErrorOccured = true
				r.StatusManager.AddComponent(clusterManagementAddOnNotFoundStatus(backplanev1.FleetNavigation,
					mce.Spec.TargetNamespace))
			} else {
				return result, err
			}
		}
	}

	if missingCRDErrorOccured {
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoFleetNavigation(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.FleetNavigation); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	chartPath := r.fetchChartOrCRDPath(backplanev1.FleetNavigation)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)
	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.FleetNavigation), mce)
	}

	r.StatusManager.AddComponent(toggle.DisabledStatus(types.NamespacedName{Name: backplanev1.FleetNavigation,
		Namespace: mce.Spec.TargetNamespace}, []*unstructured.Unstructured{}))

	for _, template := range templates {
		if template.GetKind() == foundation.ClusterManagementAddonKind && !foundation.CanInstallAddons(ctx, r.Client) {
			continue
		}
		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, "Failed to delete fleet-navigation template")
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureCertManagerAddonPreview(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	r.StatusManager.RemoveComponent(toggle.DisabledStatus(types.NamespacedName{Name: backplanev1.CertManagerAddonPreview,
		Namespace: mce.Spec.TargetNamespace}, []*unstructured.Unstructured{}))

	// No hub Deployment ships with this component (AddOnTemplate / ClusterManagementAddOn /
	// AddOnDeploymentConfig only), so status is reported via presence of the ClusterManagementAddOn,
	// matching the fleet-navigation and managed-serviceaccount components.
	r.StatusManager.AddComponent(status.NewPresentStatus(types.NamespacedName{Name: "cert-manager-addon"},
		clusterManagementAddOnGVK))

	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.CertManagerAddonPreview); err != nil {
		return result, err
	}

	chartPath := r.fetchChartOrCRDPath(backplanev1.CertManagerAddonPreview)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.CertManagerAddonPreview), mce)
	}

	missingCRDErrorOccured := false
	for _, template := range templates {
		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			if apimeta.IsNoMatchError(errors.Unwrap(err)) || apierrors.IsNotFound(err) {
				log.Info("Couldn't apply template for cert-manager-addon due to missing CRD", "error is", err.Error())
				missingCRDErrorOccured = true
				r.StatusManager.AddComponent(clusterManagementAddOnNotFoundStatus("cert-manager-addon",
					mce.Spec.TargetNamespace))
			} else {
				return result, err
			}
		}
	}

	if missingCRDErrorOccured {
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoCertManagerAddonPreview(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.CertManagerAddonPreview); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	chartPath := r.fetchChartOrCRDPath(backplanev1.CertManagerAddonPreview)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)
	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.CertManagerAddonPreview), mce)
	}

	r.StatusManager.AddComponent(toggle.DisabledStatus(types.NamespacedName{Name: backplanev1.CertManagerAddonPreview,
		Namespace: mce.Spec.TargetNamespace}, []*unstructured.Unstructured{}))

	for _, template := range templates {
		if template.GetKind() == foundation.ClusterManagementAddonKind && !foundation.CanInstallAddons(ctx, r.Client) {
			continue
		}
		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, "Failed to delete cert-manager-addon template")
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

// addPluginToConsoleResource ...
func (r *MultiClusterEngineReconciler) addPluginToConsoleResource(ctx context.Context) (ctrl.Result, error) {
	console := &operatorv1.Console{}

	// If trying to check this resource from the CLI run - `oc get consoles.operator.openshift.io cluster`.
	// The default `console` is not the correct resource
	err := r.Client.Get(ctx, types.NamespacedName{Name: "cluster"}, console)
	if err != nil {
		log.Info("Failed to find console: cluster")
		return ctrl.Result{}, err
	}

	if console.Spec.Plugins == nil {
		console.Spec.Plugins = []string{}
	}

	// Add mce to the plugins list if it is not already there
	if !utils.Contains(console.Spec.Plugins, "mce") {
		log.Info("Ready to add plugin")
		console.Spec.Plugins = append(console.Spec.Plugins, "mce")
		err = r.Client.Update(ctx, console)
		if err != nil {
			log.Info("Failed to add mce consoleplugin to console")
			return ctrl.Result{}, err
		} else {
			log.Info("Added mce consoleplugin to console")
		}
	}

	return ctrl.Result{}, nil
}

// removePluginFromConsoleResource ...
func (r *MultiClusterEngineReconciler) removePluginFromConsoleResource(ctx context.Context) (ctrl.Result, error) {
	if val, ok := os.LookupEnv("UNIT_TEST"); ok && val == "true" {
		return ctrl.Result{}, nil
	}

	console := &operatorv1.Console{}
	// If trying to check this resource from the CLI run - `oc get consoles.operator.openshift.io cluster`.
	// The default `console` is not the correct resource
	err := r.Client.Get(ctx, types.NamespacedName{Name: "cluster"}, console)
	if err != nil {
		log.Info("Failed to find console: cluster")
		return ctrl.Result{}, err
	}

	// If No plugins, it is already removed
	if console.Spec.Plugins == nil {
		return ctrl.Result{}, nil
	}

	// Remove mce to the plugins list if it is not already there
	if utils.Contains(console.Spec.Plugins, "mce") {
		console.Spec.Plugins = utils.Remove(console.Spec.Plugins, "mce")
		err = r.Client.Update(ctx, console)
		if err != nil {
			log.Info("Failed to remove mce consoleplugin to console")
			return ctrl.Result{}, err
		} else {
			log.Info("Removed mce consoleplugin to console")
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureDiscovery(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "discovery-operator", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.Discovery); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.Discovery)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.Discovery), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.Discovery); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoDiscovery(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	namespacedName := types.NamespacedName{Name: "discovery-operator", Namespace: mce.Spec.TargetNamespace}

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.Discovery); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.Discovery)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.Discovery), mce)
	}

	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureClusterAPI(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "capi-controller-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ClusterAPI); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPI)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterAPI), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ClusterAPI); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoClusterAPI(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	namespacedName := types.NamespacedName{Name: "capi-controller-manager", Namespace: mce.Spec.TargetNamespace}

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ClusterAPI); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPI)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterAPI), mce)
	}

	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureClusterAPIProviderAWS(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "capa-controller-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ClusterAPIProviderAWS); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPIProviderAWS)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterAPIProviderAWS), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ClusterAPIProviderAWS); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoClusterAPIProviderAWS(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	namespacedName := types.NamespacedName{Name: "capa-controller-manager", Namespace: mce.Spec.TargetNamespace}

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ClusterAPIProviderAWS); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPIProviderAWS)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterAPIProviderAWS), mce)
	}

	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureClusterAPIProviderAzure(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "azureserviceoperator-controller-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	namespacedName = types.NamespacedName{Name: "capz-controller-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ClusterAPIProviderAzurePreview); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPIProviderAzurePreview)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterAPIProviderAzurePreview), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ClusterAPIProviderAzurePreview); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoClusterAPIProviderAzure(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "azureserviceoperator-controller-manager",
		Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	namespacedName = types.NamespacedName{Name: "capz-controller-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ClusterAPIProviderAzurePreview); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPIProviderAzurePreview)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterAPIProviderAzurePreview), mce)
	}

	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureClusterAPIProviderMetal(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "mce-capm3-controller-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ClusterAPIProviderMetal); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPIProviderMetal)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterAPIProviderMetal), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ClusterAPIProviderMetal); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoClusterAPIProviderMetal(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	namespacedName := types.NamespacedName{Name: "mce-capm3-controller-manager", Namespace: mce.Spec.TargetNamespace}

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ClusterAPIProviderMetal); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPIProviderMetal)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterAPIProviderMetal), mce)
	}

	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

// ensureClusterAPIProviderKubeVirt installs and continuously reconciles the
// cluster-wide CAPK controller and its supporting resources.
func (r *MultiClusterEngineReconciler) ensureClusterAPIProviderKubeVirt(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "mce-capk-controller-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ClusterAPIProviderKubeVirtPreview); err != nil {
		return result, err
	}

	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPIProviderKubeVirtPreview)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		for _, err := range errs {
			log.Info(err.Error())
		}
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}

	if result, err := r.applyComponentDeploymentOverrides(
		mce, templates, backplanev1.ClusterAPIProviderKubeVirtPreview); err != nil {
		return result, err
	}

	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}
		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

// ensureNoClusterAPIProviderKubeVirt removes the CAPK controller and its
// supporting resources while preserving externally managed NetworkPolicies.
func (r *MultiClusterEngineReconciler) ensureNoClusterAPIProviderKubeVirt(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	namespacedName := types.NamespacedName{Name: "mce-capk-controller-manager", Namespace: mce.Spec.TargetNamespace}

	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ClusterAPIProviderKubeVirtPreview); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPIProviderKubeVirtPreview)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		for _, err := range errs {
			log.Info(err.Error())
		}
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}

	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}
		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureClusterAPIProviderOA(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "capoa-bootstrap-controller-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
	namespacedName = types.NamespacedName{Name: "capoa-controlplane-controller-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ClusterAPIProviderOA); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPIProviderOA)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterAPIProviderOA), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ClusterAPIProviderOA); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoClusterAPIProviderOA(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	namespacedName := types.NamespacedName{Name: "capoa-bootstrap-controller-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	namespacedName = types.NamespacedName{Name: "capoa-controlplane-controller-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ClusterAPIProviderOA); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterAPIProviderOA)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterAPIProviderOA), mce)
	}

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureHive(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "hive-operator", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.Hive); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.Hive)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.Hive), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.Hive); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	hiveTemplate := hive.HiveConfig(mce)
	return r.ensureUnstructuredResource(ctx, mce, hiveTemplate)
}

func (r *MultiClusterEngineReconciler) ensureNoHive(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "hive-operator", Namespace: mce.Spec.TargetNamespace}

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.Hive); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.Hive)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.Hive), mce)
	}

	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Delete hivconfig
	hiveConfig := hive.HiveConfig(mce)
	err := r.Client.Get(ctx, types.NamespacedName{Name: "hive"}, hiveConfig)
	if err == nil { // If resource exists, delete
		err := r.Client.Delete(ctx, hiveConfig)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}

	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureAssistedService(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	targetNamespace := mce.Spec.TargetNamespace
	if mce.Spec.Overrides != nil && mce.Spec.Overrides.InfrastructureCustomNamespace != "" {
		targetNamespace = mce.Spec.Overrides.InfrastructureCustomNamespace
	}

	namespacedName := types.NamespacedName{Name: "infrastructure-operator", Namespace: targetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.AssistedService); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.AssistedService)
	templates, errs := renderer.RenderChartWithNamespace(chartPath, mce,
		r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides, targetNamespace)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.AssistedService), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.AssistedService); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoAssistedService(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	targetNamespace := mce.Spec.TargetNamespace
	if mce.Spec.Overrides != nil && mce.Spec.Overrides.InfrastructureCustomNamespace != "" {
		targetNamespace = mce.Spec.Overrides.InfrastructureCustomNamespace
	}
	namespacedName := types.NamespacedName{Name: "infrastructure-operator", Namespace: targetNamespace}

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.AssistedService); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.AssistedService)
	templates, errs := renderer.RenderChartWithNamespace(chartPath, mce, r.CacheSpec.ImageOverrides,
		r.CacheSpec.TemplateOverrides, targetNamespace)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.AssistedService), mce)
	}

	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureServerFoundation(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "ocm-controller", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
	if utils.DeployOnOCP() {
		namespacedName = types.NamespacedName{Name: "ocm-proxyserver", Namespace: mce.Spec.TargetNamespace}
		r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
		r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
	}

	namespacedName = types.NamespacedName{Name: "ocm-webhook", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	namespacedName = types.NamespacedName{Name: "managedcluster-import-controller-v2", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ServerFoundation); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ServerFoundation)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ServerFoundation), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ServerFoundation); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoServerFoundation(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ServerFoundation); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ServerFoundation)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ServerFoundation), mce)
	}

	namespacedName := types.NamespacedName{Name: "ocm-controller", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	if utils.DeployOnOCP() {
		namespacedName = types.NamespacedName{Name: "ocm-proxyserver", Namespace: mce.Spec.TargetNamespace}
		r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
		r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	}

	namespacedName = types.NamespacedName{Name: "ocm-webhook", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	namespacedName = types.NamespacedName{Name: "managedcluster-import-controller-v2", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureImageBasedInstallOperator(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "image-based-install-operator", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ImageBasedInstallOperator); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ImageBasedInstallOperator)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ImageBasedInstallOperator), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates,
		backplanev1.ImageBasedInstallOperator); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoImageBasedInstallOperator(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	targetNamespace := mce.Spec.TargetNamespace
	namespacedName := types.NamespacedName{Name: "image-based-install-operator", Namespace: targetNamespace}

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ImageBasedInstallOperator); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ImageBasedInstallOperator)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ImageBasedInstallOperator), mce)
	}

	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureClusterLifecycle(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	if utils.DeployOnOCP() {
		namespacedName := types.NamespacedName{Name: "cluster-curator-controller", Namespace: mce.Spec.TargetNamespace}
		r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
		r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
		namespacedName = types.NamespacedName{Name: "clusterclaims-controller", Namespace: mce.Spec.TargetNamespace}
		r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
		r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
		namespacedName = types.NamespacedName{Name: "provider-credential-controller", Namespace: mce.Spec.TargetNamespace}
		r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
		r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
		namespacedName = types.NamespacedName{Name: "cluster-image-set-controller", Namespace: mce.Spec.TargetNamespace}
		r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
		r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
	}
	namespacedName := types.NamespacedName{Name: "clusterlifecycle-state-metrics-v2", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ClusterLifecycle); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterLifecycle)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides,
		r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterLifecycle), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ClusterLifecycle); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoClusterLifecycle(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ClusterLifecycle); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterLifecycle)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterLifecycle), mce)
	}

	if utils.DeployOnOCP() {
		namespacedName := types.NamespacedName{Name: "cluster-curator-controller", Namespace: mce.Spec.TargetNamespace}
		r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
		r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
		namespacedName = types.NamespacedName{Name: "clusterclaims-controller", Namespace: mce.Spec.TargetNamespace}
		r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
		r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
		namespacedName = types.NamespacedName{Name: "provider-credential-controller", Namespace: mce.Spec.TargetNamespace}
		r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
		r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
		namespacedName = types.NamespacedName{Name: "cluster-image-set-controller", Namespace: mce.Spec.TargetNamespace}
		r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
		r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	}

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureClusterManager(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "cluster-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(status.ClusterManagerStatus{
		NamespacedName: types.NamespacedName{Name: "cluster-manager"},
	})

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ClusterManager); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterManager)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterManager), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ClusterManager); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	// Apply clustermanager
	cmTemplate := foundation.ClusterManager(mce, r.CacheSpec.ImageOverrides)
	if err := ctrl.SetControllerReference(mce, cmTemplate, r.Scheme); err != nil {
		return ctrl.Result{}, errors.Wrapf(err, "Error setting controller reference on resource %s", cmTemplate.GetName())
	}
	// Snapshot registration feature gates before SSA. The previous operator
	// version owned registrationConfiguration.featureGates, so omitting that
	// field from the new apply can prune gates that other components added
	// (e.g. ManagedClusterAutoApproval). Restore them after the patch.
	priorGates, err := r.snapshotClusterManagerFeatureGates(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	force := true
	patchOpts := &client.PatchOptions{Force: &force, FieldManager: "backplane-operator"}
	err = r.Client.Patch(ctx, cmTemplate, client.Apply, patchOpts)
	if err != nil {
		return ctrl.Result{}, errors.Wrapf(err, "error applying object Name: %s Kind: %s", cmTemplate.GetName(), cmTemplate.GetKind())
	}

	// Manage the NetworkPolicies feature gate via a targeted read-modify-write so
	// that SSA does not claim ownership of the entire registrationConfiguration
	// featureGates array and inadvertently strip gates set by other components
	// (e.g. ManagedClusterAutoApproval added by the Global Hub migration agent).
	// Use the SSA Patch response (cmTemplate) instead of a cached Get so a
	// just-created ClusterManager is visible on first reconcile.
	if err := r.ensureNetworkPoliciesFeatureGate(ctx, mce, cmTemplate, priorGates); err != nil {
		return ctrl.Result{}, err
	}

	// Enable ManifestWorkReplicaSet by default with the same targeted update, so a
	// mode the user already set and any other work feature gates are kept.
	if err := r.ensureManifestWorkReplicaSetFeatureGate(ctx, cmTemplate); err != nil {
		return ctrl.Result{}, err
	}

	// Ensure TLS profile ConfigMap exists in operator namespace where cluster-manager runs
	clusterManagerNamespaces := []string{
		mce.Spec.TargetNamespace, // Operator namespace (multicluster-engine)
	}
	if err := renderer.EnsureTLSProfileConfigMaps(ctx, r.Client, mce, clusterManagerNamespaces, r.Scheme); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// snapshotClusterManagerFeatureGates returns the current
// spec.registrationConfiguration.featureGates from the live ClusterManager.
// A missing ClusterManager is treated as an empty snapshot (new install).
func (r *MultiClusterEngineReconciler) snapshotClusterManagerFeatureGates(
	ctx context.Context) ([]interface{}, error) {

	cm := &unstructured.Unstructured{}
	cm.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "operator.open-cluster-management.io",
		Version: "v1",
		Kind:    "ClusterManager",
	})
	err := r.Client.Get(ctx, types.NamespacedName{Name: "cluster-manager"}, cm)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read existing ClusterManager")
	}

	gates, _, err := unstructured.NestedSlice(cm.Object, "spec", "registrationConfiguration", "featureGates")
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read existing feature gates")
	}
	return gates, nil
}

// mergeFeatureGates appends any prior gates whose feature name is not already
// present in current. Current entries win when both lists contain the same feature.
func mergeFeatureGates(current, prior []interface{}) []interface{} {
	seen := make(map[string]struct{}, len(current)+len(prior))
	out := make([]interface{}, 0, len(current)+len(prior))
	for _, g := range current {
		if gate, ok := g.(map[string]interface{}); ok {
			if feat, ok := gate["feature"].(string); ok && feat != "" {
				seen[feat] = struct{}{}
			}
		}
		out = append(out, g)
	}
	for _, g := range prior {
		gate, ok := g.(map[string]interface{})
		if !ok {
			continue
		}
		feat, _ := gate["feature"].(string)
		if feat == "" {
			continue
		}
		if _, exists := seen[feat]; exists {
			continue
		}
		out = append(out, g)
		seen[feat] = struct{}{}
	}
	return out
}

// ensureNetworkPoliciesFeatureGate updates only the NetworkPolicies feature gate
// on the ClusterManager returned by SSA Patch (cm), restoring any priorGates
// that SSA pruned and leaving all other gates untouched.
func (r *MultiClusterEngineReconciler) ensureNetworkPoliciesFeatureGate(
	ctx context.Context,
	mce *backplanev1.MultiClusterEngine,
	cm *unstructured.Unstructured,
	priorGates []interface{},
) error {

	if cm == nil {
		return errors.New("ClusterManager object is nil")
	}

	desiredMode := string(foundation.NetworkPoliciesFeatureGateMode(mce))

	originalGates, _, _ := unstructured.NestedSlice(cm.Object, "spec", "registrationConfiguration", "featureGates")
	gates := mergeFeatureGates(originalGates, priorGates)
	needsUpdate := len(gates) != len(originalGates)

	found := false
	for i, g := range gates {
		gate, ok := g.(map[string]interface{})
		if !ok {
			continue
		}
		if gate["feature"] == "NetworkPolicies" {
			found = true
			if gate["mode"] != desiredMode {
				gates[i] = map[string]interface{}{
					"feature": "NetworkPolicies",
					"mode":    desiredMode,
				}
				needsUpdate = true
			}
			break
		}
	}
	if !found {
		gates = append(gates, map[string]interface{}{
			"feature": "NetworkPolicies",
			"mode":    desiredMode,
		})
		needsUpdate = true
	}

	if !needsUpdate {
		return nil
	}

	if err := unstructured.SetNestedSlice(cm.Object, gates,
		"spec", "registrationConfiguration", "featureGates"); err != nil {
		return errors.Wrapf(err, "failed to set registrationConfiguration.featureGates on ClusterManager")
	}
	if err := r.Client.Update(ctx, cm); err != nil {
		return errors.Wrapf(err, "failed to update ClusterManager registrationConfiguration.featureGates")
	}
	log.Info("Updated ClusterManager registrationConfiguration.featureGates",
		"NetworkPolicies", desiredMode)
	return nil
}

// ensureManifestWorkReplicaSetFeatureGate enables the ManifestWorkReplicaSet
// feature gate in spec.workConfiguration.featureGates of the ClusterManager (cm)
// when the gate is not set. An existing entry is left as it is, so users can
// still turn the feature off by setting its mode to Disable. Other work feature
// gates are not changed.
func (r *MultiClusterEngineReconciler) ensureManifestWorkReplicaSetFeatureGate(
	ctx context.Context,
	cm *unstructured.Unstructured,
) error {

	if cm == nil {
		return errors.New("ClusterManager object is nil")
	}

	gates, _, err := unstructured.NestedSlice(cm.Object, "spec", "workConfiguration", "featureGates")
	if err != nil {
		return errors.Wrapf(err, "failed to read workConfiguration.featureGates on ClusterManager")
	}
	for _, g := range gates {
		if gate, ok := g.(map[string]interface{}); ok && gate["feature"] == foundation.ManifestWorkReplicaSetFeatureGate {
			return nil
		}
	}

	gates = append(gates, map[string]interface{}{
		"feature": foundation.ManifestWorkReplicaSetFeatureGate,
		"mode":    string(foundation.ManifestWorkReplicaSetDefaultMode),
	})
	if err := unstructured.SetNestedSlice(cm.Object, gates,
		"spec", "workConfiguration", "featureGates"); err != nil {
		return errors.Wrapf(err, "failed to set workConfiguration.featureGates on ClusterManager")
	}
	if err := r.Client.Update(ctx, cm); err != nil {
		return errors.Wrapf(err, "failed to update ClusterManager workConfiguration.featureGates")
	}
	log.Info("Updated ClusterManager workConfiguration.featureGates",
		foundation.ManifestWorkReplicaSetFeatureGate, string(foundation.ManifestWorkReplicaSetDefaultMode))
	return nil
}

func (r *MultiClusterEngineReconciler) ensureNoClusterManager(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	namespacedName := types.NamespacedName{Name: "cluster-manager", Namespace: mce.Spec.TargetNamespace}

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ClusterManager); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterManager)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterManager), mce)
	}

	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.RemoveComponent(status.ClusterManagerStatus{
		NamespacedName: types.NamespacedName{Name: "cluster-manager"},
	})

	// Delete clustermanager
	clusterManager := &unstructured.Unstructured{}
	clusterManager.SetGroupVersionKind(
		schema.GroupVersionKind{
			Group:   "operator.open-cluster-management.io",
			Version: "v1",
			Kind:    "ClusterManager",
		},
	)
	err := r.Client.Get(ctx, types.NamespacedName{Name: "cluster-manager"}, clusterManager)
	if err == nil { // If resource exists, delete
		err := r.Client.Delete(ctx, clusterManager)
		if err != nil {
			return ctrl.Result{}, err
		}
	} else if err != nil && !apierrors.IsNotFound(err) { // Return error, if error is not not found error
		return ctrl.Result{}, err
	}

	// Verify clustermanager namespace deleted
	ocmHubNamespace := &corev1.Namespace{}
	err = r.Client.Get(ctx, types.NamespacedName{Name: "open-cluster-management-hub"}, ocmHubNamespace)
	if err == nil {
		return ctrl.Result{}, fmt.Errorf("waiting for 'open-cluster-management-hub' namespace to be terminated before proceeding with clustermanager cleanup")

	} else if !apierrors.IsNotFound(err) { // Return error, if error is not not found error
		return ctrl.Result{}, err
	}

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureClusterPermission(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "cluster-permission", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ClusterPermission); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterPermission)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterPermission), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ClusterPermission); err != nil {
		return result, err
	}

	// Applies all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoClusterPermission(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "cluster-permission", Namespace: mce.Spec.TargetNamespace}

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ClusterPermission); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterPermission)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterPermission), mce)
	}

	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureHyperShift(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "hypershift-addon-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(status.NewPresentStatus(types.NamespacedName{Name: "hypershift-addon"}, clusterManagementAddOnGVK))

	namespacedName = types.NamespacedName{Name: "hcp-cli-download", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.HyperShift); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.HyperShift)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.HyperShift), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.HyperShift); err != nil {
		return result, err
	}

	// Applies all templates
	missingCRDErrorOccured := false
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			if apimeta.IsNoMatchError(errors.Unwrap(err)) || apierrors.IsNotFound(errors.Unwrap(err)) {
				// addon CRD does not yet exist. Replace status.
				log.Info("Couldn't apply template for hypershift due to missing CRD", "error is", err.Error())

				missingCRDErrorOccured = true
				r.StatusManager.AddComponent(clusterManagementAddOnNotFoundStatus("hypershift", mce.Spec.TargetNamespace))
			} else {
				return result, err
			}
		}
	}

	if missingCRDErrorOccured {
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoHyperShift(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.HyperShift); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	namespacedName := types.NamespacedName{Name: "hypershift-addon-manager", Namespace: mce.Spec.TargetNamespace}

	// Ensure hypershift-addon is removed first
	waitingForHypershiftAddon := status.StaticStatus{
		NamespacedName: namespacedName,
		Kind:           "Component",
		Condition: backplanev1.ComponentCondition{
			Type:      "Uninstalled",
			Name:      "hypershift",
			Status:    metav1.ConditionFalse,
			Reason:    status.WaitingForResourceReason,
			Kind:      "Component",
			Available: false,
			Message:   "Waiting for 'hypershift-addon' ManagedClusterAddOn to be removed",
		},
	}
	hypershiftAddon, err := renderer.RenderHypershiftAddon(mce)
	if err != nil {
		return ctrl.Result{}, err
	}
	err = r.Client.Get(ctx, types.NamespacedName{Name: hypershiftAddon.GetName(), Namespace: hypershiftAddon.GetNamespace()}, hypershiftAddon)
	if err != nil {
		if !(apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err)) {
			// Unexpected error getting addon
			log.Error(err, "error while looking for hypershift-addon ManagedClusterAddOn")
			r.StatusManager.AddComponent(waitingForHypershiftAddon)
			return ctrl.Result{RequeueAfter: requeuePeriod}, nil
		}
	} else {
		// Resource still present
		r.StatusManager.AddComponent(waitingForHypershiftAddon)
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}

	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	namespacedName = types.NamespacedName{Name: "hcp-cli-download", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.HyperShift)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.HyperShift), mce)
	}

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) reconcileHypershiftLocalHosting(ctx context.Context, mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	addon, err := renderer.RenderHypershiftAddon(mce)
	if err != nil {
		return ctrl.Result{}, err
	}

	if !mce.Enabled(backplanev1.HypershiftLocalHosting) {
		r.StatusManager.AddComponent(status.NewDisabledStatus(
			types.NamespacedName{Name: addon.GetName(), Namespace: addon.GetNamespace()},
			"Component is disabled",
			[]*unstructured.Unstructured{addon},
		))
		return r.removeHypershiftLocalHosting(ctx, mce)
	}

	if !mce.Enabled(backplanev1.HyperShift) {
		// report that hypershift must be enabled
		r.StatusManager.AddComponent(status.NewDisabledStatus(
			types.NamespacedName{Name: addon.GetName(), Namespace: addon.GetNamespace()},
			"Local hosting only available when hypershift is enabled",
			[]*unstructured.Unstructured{addon},
		))
		return r.removeHypershiftLocalHosting(ctx, mce)
	}

	if !mce.Enabled(backplanev1.LocalCluster) {
		// report that local-cluster must be enabled
		r.StatusManager.AddComponent(status.NewDisabledStatus(
			types.NamespacedName{Name: addon.GetName(), Namespace: addon.GetNamespace()},
			"Local hosting only available when local-cluster is enabled",
			[]*unstructured.Unstructured{addon},
		))
		return r.removeHypershiftLocalHosting(ctx, mce)
	}

	localNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: mce.Spec.LocalClusterName}}
	err = r.Client.Get(context.TODO(), types.NamespacedName{Name: localNS.GetName()}, localNS)
	if apierrors.IsNotFound(err) {
		// wait for local-cluster namespace (may be renamed)
		r.StatusManager.AddComponent(status.StaticStatus{
			NamespacedName: types.NamespacedName{Name: addon.GetName(), Namespace: addon.GetNamespace()},
			Kind:           addon.GetKind(),
			Condition: backplanev1.ComponentCondition{
				Type:      "Available",
				Name:      addon.GetName(),
				Status:    metav1.ConditionFalse,
				Reason:    status.WaitingForResourceReason,
				Kind:      addon.GetKind(),
				Available: false,
				Message:   fmt.Sprintf("Waiting for namespace '%v'", mce.Spec.LocalClusterName),
			},
		})
		log.Info(fmt.Sprintf("Can't apply hypershift-addon, waiting for %v namespace", mce.Spec.LocalClusterName))
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}
	r.StatusManager.AddComponent(status.ManagedClusterAddOnStatus{
		NamespacedName: types.NamespacedName{Name: addon.GetName(), Namespace: addon.GetNamespace()},
	})
	return r.applyHypershiftLocalHosting(ctx, mce)
}

func (r *MultiClusterEngineReconciler) applyHypershiftLocalHosting(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	addon, err := renderer.RenderHypershiftAddon(mce)
	if err != nil {
		return ctrl.Result{}, err
	}
	applyReleaseVersionAnnotation(addon)
	result, err := r.applyTemplate(ctx, mce, addon)
	if err != nil {
		if apimeta.IsNoMatchError(errors.Unwrap(err)) || apierrors.IsNotFound(errors.Unwrap(err)) {
			// addon CRD does not yet exist. Replace status.
			log.Info("Couldn't apply template for hypershiftlocalhosting due to missing CRD", "error is", err.Error())

			r.StatusManager.RemoveComponent(status.ManagedClusterAddOnStatus{
				NamespacedName: types.NamespacedName{Name: addon.GetName(), Namespace: addon.GetNamespace()},
			})
			r.StatusManager.AddComponent(status.StaticStatus{
				NamespacedName: types.NamespacedName{Name: addon.GetName(), Namespace: addon.GetNamespace()},
				Kind:           addon.GetKind(),
				Condition: backplanev1.ComponentCondition{
					Type:      "Available",
					Name:      addon.GetName(),
					Status:    metav1.ConditionFalse,
					Reason:    status.WaitingForResourceReason,
					Kind:      addon.GetKind(),
					Available: false,
					Message:   "Waiting for ManagedClusterAddOn CRD to be available",
				},
			})
			return ctrl.Result{RequeueAfter: requeuePeriod}, nil
		}
		if apierrors.IsInternalError(errors.Unwrap(err)) {
			// likely failed to call webhook
			log.Info("Couldn't apply template for hypershiftlocalhosting likely due to webhook not ready", "error is",
				err.Error())

			r.StatusManager.RemoveComponent(status.ManagedClusterAddOnStatus{
				NamespacedName: types.NamespacedName{Name: addon.GetName(), Namespace: addon.GetNamespace()},
			})
			r.StatusManager.AddComponent(status.StaticStatus{
				NamespacedName: types.NamespacedName{Name: addon.GetName(), Namespace: addon.GetNamespace()},
				Kind:           addon.GetKind(),
				Condition: backplanev1.ComponentCondition{
					Type:      "Available",
					Name:      addon.GetName(),
					Status:    metav1.ConditionUnknown,
					Reason:    status.WaitingForResourceReason,
					Kind:      addon.GetKind(),
					Available: false,
					Message:   err.Error(),
				},
			})
			return ctrl.Result{RequeueAfter: requeuePeriod}, nil
		}
		return result, err
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) removeHypershiftLocalHosting(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {
	addon, err := renderer.RenderHypershiftAddon(mce)
	if err != nil {
		return ctrl.Result{}, err
	}
	result, err := r.deleteTemplate(ctx, mce, addon)
	if err != nil {
		return result, err
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureClusterProxyAddon(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "cluster-proxy-addon-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	namespacedName = types.NamespacedName{Name: "cluster-proxy-addon-user", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	namespacedName = types.NamespacedName{Name: "cluster-proxy", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.AddComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.RemoveComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Ensure that the InternalHubComponent CR instance is created for component in MCE.
	if result, err := r.ensureInternalEngineComponent(ctx, mce, backplanev1.ClusterProxyAddon); err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterProxyAddon)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterProxyAddon), mce)
	}

	// Apply deployment config overrides
	if result, err := r.applyComponentDeploymentOverrides(mce, templates, backplanev1.ClusterProxyAddon); err != nil {
		return result, err
	}

	// Applies all templates
	missingCRDErrorOccured := false
	for _, template := range templates {
		applyReleaseVersionAnnotation(template)
		result, err := r.applyTemplate(ctx, mce, template)
		if err != nil {
			if apimeta.IsNoMatchError(errors.Unwrap(err)) || apierrors.IsNotFound(errors.Unwrap(err)) {
				missingCRDErrorOccured = true
				r.StatusManager.AddComponent(clusterManagementAddOnNotFoundStatus("cluster-proxy-addon", mce.Spec.TargetNamespace))
			} else {
				return result, err
			}
		}
	}

	if missingCRDErrorOccured {
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}
	return ctrl.Result{}, nil
}

func (r *MultiClusterEngineReconciler) ensureNoClusterProxyAddon(ctx context.Context,
	mce *backplanev1.MultiClusterEngine) (ctrl.Result, error) {

	namespacedName := types.NamespacedName{Name: "cluster-proxy-addon-manager", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	namespacedName = types.NamespacedName{Name: "cluster-proxy-addon-user", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))
	namespacedName = types.NamespacedName{Name: "cluster-proxy", Namespace: mce.Spec.TargetNamespace}
	r.StatusManager.RemoveComponent(toggle.EnabledStatus(namespacedName))
	r.StatusManager.AddComponent(toggle.DisabledStatus(namespacedName, []*unstructured.Unstructured{}))

	// Ensure that the InternalHubComponent CR instance is deleted for component in MCE.
	if result, err := r.ensureNoInternalEngineComponent(ctx, mce,
		backplanev1.ClusterProxyAddon); (result != ctrl.Result{}) || err != nil {
		return result, err
	}

	// Renders all templates from charts
	chartPath := r.fetchChartOrCRDPath(backplanev1.ClusterProxyAddon)
	templates, errs := renderer.RenderChart(chartPath, mce, r.CacheSpec.ImageOverrides, r.CacheSpec.TemplateOverrides)

	if len(errs) > 0 {
		return r.handleRenderErrors(errs, string(backplanev1.ClusterProxyAddon), mce)
	}

	// Deletes all templates
	for _, template := range templates {
		// Skip NetworkPolicy resources - they are managed by ensureNetworkPolicies with create-once pattern
		if template.GetKind() == "NetworkPolicy" {
			continue
		}

		result, err := r.deleteTemplate(ctx, mce, template)
		if err != nil {
			log.Error(err, fmt.Sprintf("Failed to delete template: %s", template.GetName()))
			return result, err
		}
	}
	return ctrl.Result{}, nil
}

// Checks if OCP Console is enabled and return true if so. If <OCP v4.12, always return true
// Otherwise check in the EnabledCapabilities spec for OCP console
func (r *MultiClusterEngineReconciler) CheckConsole(ctx context.Context) (bool, error) {
	versionStatus := &configv1.ClusterVersion{}
	err := r.Client.Get(ctx, types.NamespacedName{Name: "version"}, versionStatus)
	if err != nil {
		return false, err
	}
	ocpVersion, err := r.getClusterVersion(ctx)
	if err != nil {
		return false, err
	}
	if hubOCPVersion, ok := os.LookupEnv("ACM_HUB_OCP_VERSION"); ok {
		ocpVersion = hubOCPVersion
	}
	semverVersion, err := semver.NewVersion(ocpVersion)
	if err != nil {
		return false, fmt.Errorf("failed to convert ocp version to semver compatible value: %w", err)
	}
	// -0 allows for prerelease builds to pass the validation.
	// If -0 is removed, developer/rc builds will not pass this check
	// OCP Console can only be disabled in OCP 4.12+
	constraint, err := semver.NewConstraint(">= 4.12.0-0")
	if err != nil {
		return false, fmt.Errorf("failed to set ocp version constraint: %w", err)
	}
	if !constraint.Check(semverVersion) {
		return true, nil
	}
	for _, v := range versionStatus.Status.Capabilities.EnabledCapabilities {
		if v == "Console" {
			return true, nil
		}
	}
	return false, nil
}

func (r *MultiClusterEngineReconciler) ensureLocalCluster(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	if utils.IsUnitTest() {
		log.Info("skipping local cluster creation in unit tests")
		return ctrl.Result{}, nil
	}

	nsn := types.NamespacedName{Name: mce.Spec.LocalClusterName, Namespace: mce.Spec.TargetNamespace}
	lcs := status.LocalClusterStatus{NamespacedName: nsn, Enabled: true}
	r.StatusManager.RemoveComponent(lcs)
	r.StatusManager.AddComponent(lcs)

	log.Info("Check if ManagedCluster CR exists")
	managedCluster := utils.NewManagedCluster(mce.Spec.LocalClusterName)
	err := r.Client.Get(ctx, types.NamespacedName{Name: mce.Spec.LocalClusterName}, managedCluster)
	if apierrors.IsNotFound(err) {
		log.Info("ManagedCluster CR does not exist, need to create it")
		log.Info(fmt.Sprintf("Check if local cluster namespace %q exists", mce.Spec.LocalClusterName))
		localNS := utils.NewLocalNamespace(mce.Spec.LocalClusterName)
		err := r.Client.Get(ctx, types.NamespacedName{Name: localNS.GetName()}, localNS)
		if err == nil {
			log.Info(fmt.Sprintf("Waiting on local cluster namespace '%v' to be removed before creating ManagedCluster CR", mce.Spec.LocalClusterName),
				"Namespace", localNS.GetName())

			return ctrl.Result{RequeueAfter: requeuePeriod}, nil
		} else if apierrors.IsNotFound(err) {
			log.Info(fmt.Sprintf("Local cluster namespace '%v' does not exist. Creating ManagedCluster CR", mce.Spec.LocalClusterName))
			managedCluster = utils.NewManagedCluster(mce.Spec.LocalClusterName)
			err := r.Client.Create(ctx, managedCluster)
			if err != nil {
				if apierrors.IsInternalError(err) {
					// webhook not available
					log.Info("ManagedCluster webhook not available, waiting for controller")
					r.StatusManager.RemoveComponent(lcs)
					r.StatusManager.AddComponent(status.StaticStatus{
						NamespacedName: types.NamespacedName{Name: mce.Spec.LocalClusterName, Namespace: mce.Spec.TargetNamespace},
						Kind:           "local-cluster",
						Condition: backplanev1.ComponentCondition{
							Type:      "Available",
							Name:      mce.Spec.LocalClusterName,
							Status:    metav1.ConditionFalse,
							Reason:    status.WaitingForResourceReason,
							Kind:      "local-cluster",
							Available: false,
							Message:   "Waiting for ManagedCluster webhook",
						},
					})
					return ctrl.Result{RequeueAfter: requeuePeriod}, nil
				} else if apimeta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
					log.Info("ManagedCluster CRD not available while creating ManagedCluster CR")
					return ctrl.Result{RequeueAfter: requeuePeriod}, nil
				} else {
					log.Error(err, "Failed to create ManagedCluster CR")
					return ctrl.Result{}, err
				}
			}
			log.Info("Created ManagedCluster CR")
		} else {
			log.Error(err, fmt.Sprintf("Failed to get local cluster namespace, %v", mce.Spec.LocalClusterName))
			return ctrl.Result{}, err
		}
	} else if apimeta.IsNoMatchError(err) {
		// managedCluster CRD does not yet exist. Replace status.
		r.StatusManager.RemoveComponent(lcs)
		r.StatusManager.AddComponent(status.StaticStatus{
			NamespacedName: types.NamespacedName{Name: mce.Spec.LocalClusterName, Namespace: mce.Spec.TargetNamespace},
			Kind:           "local-cluster",
			Condition: backplanev1.ComponentCondition{
				Type:      "Available",
				Name:      mce.Spec.LocalClusterName,
				Status:    metav1.ConditionFalse,
				Reason:    status.WaitingForResourceReason,
				Kind:      "local-cluster",
				Available: false,
				Message:   "Waiting for ManagedCluster CRD to be available",
			},
		})
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	} else if apierrors.IsInternalError(err) {
		// webhook not available
		log.Info("ManagedCluster webhook not available, waiting for controller")
		r.StatusManager.RemoveComponent(lcs)
		r.StatusManager.AddComponent(status.StaticStatus{
			NamespacedName: types.NamespacedName{Name: mce.Spec.LocalClusterName, Namespace: mce.Spec.TargetNamespace},
			Kind:           "local-cluster",
			Condition: backplanev1.ComponentCondition{
				Type:      "Available",
				Name:      mce.Spec.LocalClusterName,
				Status:    metav1.ConditionFalse,
				Reason:    status.WaitingForResourceReason,
				Kind:      "local-cluster",
				Available: false,
				Message:   "Waiting for ManagedCluster webhook",
			},
		})
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	} else if err != nil {
		log.Error(err, "Failed to get ManagedCluster CR")
		return ctrl.Result{}, err
	}

	log.Info("Setting annotations on ManagedCluster CR")
	annotations := managedCluster.GetAnnotations()

	err = annotateManagedCluster(mce, &annotations)
	if err != nil {
		log.Error(err, "Failed to Annotate ManagedCluster")
		return ctrl.Result{}, err
	}
	managedCluster.SetAnnotations(annotations)
	applyReleaseVersionAnnotation(managedCluster)

	log.Info("Updating ManagedCluster CR")
	err = r.Client.Update(ctx, managedCluster)
	if err != nil {
		log.Error(err, "Failed to update ManagedCluster CR")
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, err
}

func annotateManagedCluster(mce *backplanev1.MultiClusterEngine, annotations *map[string]string) error {
	if *annotations == nil {
		*annotations = make(map[string]string)
	}

	if len(mce.Spec.NodeSelector) > 0 {
		log.Info("Adding NodeSelector annotation")
		nodeSelector, err := json.Marshal(mce.Spec.NodeSelector)
		if err != nil {
			log.Error(err, "Failed to json marshal MCE NodeSelector")
			return err
		}
		(*annotations)[utils.AnnotationNodeSelector] = string(nodeSelector)
	} else {
		log.Info("Removing NodeSelector annotation")
		delete(*annotations, utils.AnnotationNodeSelector)
	}

	if len(mce.Spec.Tolerations) > 0 {
		log.Info("Adding Tolerations annotation")
		tolerations, err := json.Marshal(mce.Spec.Tolerations)
		if err != nil {
			log.Error(err, "Failed to json marshal MCE Tolerations")
			return err
		}
		(*annotations)[utils.AnnotationTolerations] = string(tolerations)
	} else {
		log.Info("Removing Tolerations annotation")
		delete(*annotations, utils.AnnotationTolerations)
	}
	return nil
}

func (r *MultiClusterEngineReconciler) ensureNoLocalCluster(ctx context.Context, mce *backplanev1.MultiClusterEngine) (
	ctrl.Result, error) {

	if utils.IsUnitTest() {
		log.Info("skipping local cluster removal in unit tests")
		return ctrl.Result{}, nil
	}

	nsn := types.NamespacedName{Name: mce.Spec.LocalClusterName, Namespace: mce.Spec.TargetNamespace}
	lcs := status.LocalClusterStatus{
		NamespacedName: nsn,
		Enabled:        false,
	}
	r.StatusManager.RemoveComponent(lcs)
	r.StatusManager.AddComponent(lcs)

	log.Info("Check if ManagedCluster CR exists")
	managedCluster := utils.NewManagedCluster(mce.Spec.LocalClusterName)
	err := r.Client.Get(ctx, types.NamespacedName{Name: mce.Spec.LocalClusterName}, managedCluster)
	if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
		log.Info("ManagedCluster CR is not present")
	} else if err != nil {
		return ctrl.Result{}, err
	} else {
		log.Info("Deleting ManagedCluster CR")
		managedCluster = utils.NewManagedCluster(mce.Spec.LocalClusterName)
		utils.AddBackplaneConfigLabels(managedCluster, mce.GetName())
		err = r.Client.Delete(ctx, managedCluster)
		if err != nil && !apierrors.IsNotFound(err) {
			log.Error(err, "Error deleting ManagedCluster CR")
			return ctrl.Result{}, err
		}
		log.Info("ManagedCluster CR has been deleted")

		msg := "Waiting for local managed cluster to terminate."
		condition := status.NewCondition(
			backplanev1.MultiClusterEngineProgressing,
			metav1.ConditionTrue,
			status.ManagedClusterTerminatingReason,
			msg,
		)
		r.StatusManager.AddCondition(condition)
		log.Info(msg)
		return ctrl.Result{RequeueAfter: requeuePeriod}, nil
	}

	log.Info("Check if managed cluster namespace exists")
	ns := utils.NewLocalNamespace(mce.Spec.LocalClusterName)
	err = r.Client.Get(ctx, types.NamespacedName{Name: ns.GetName()}, ns)
	if apierrors.IsNotFound(err) {
		log.Info("Managed cluster namespace has been removed")
		return ctrl.Result{}, nil
	} else if err != nil {
		log.Error(err, "Failed to get managed cluster namespace")
		return ctrl.Result{}, err
	}
	log.Info("Managed cluster namespace still exists")

	log.Info("Deleting managed cluster namespace")
	ns = utils.NewLocalNamespace(mce.Spec.LocalClusterName)
	err = r.Client.Delete(ctx, ns)
	if err != nil && !apierrors.IsNotFound(err) {
		log.Error(err, "Error deleting managed cluster ns")
		return ctrl.Result{}, err
	}

	log.Info("Managed cluster namespace has been deleted")
	msg := "Waiting for local managed cluster namespace to terminate."
	condition := status.NewCondition(
		backplanev1.MultiClusterEngineProgressing,
		metav1.ConditionTrue,
		status.NamespaceTerminatingReason,
		msg,
	)
	r.StatusManager.AddCondition(condition)
	log.Info(msg)
	return ctrl.Result{RequeueAfter: requeuePeriod}, nil
}

// clusterManagementAddOnNotFoundStatus reports that a component is not available because
// the ClusterManagementAddOn CRD is not present on the cluster
func clusterManagementAddOnNotFoundStatus(name, namespace string) status.StatusReporter {
	return status.StaticStatus{
		NamespacedName: types.NamespacedName{Name: name, Namespace: namespace},
		Kind:           "Component",
		Condition: backplanev1.ComponentCondition{
			Type:      "Available",
			Name:      name,
			Status:    metav1.ConditionFalse,
			Reason:    status.WaitingForResourceReason,
			Kind:      "Component",
			Available: false,
			Message:   "Waiting for ClusterManagementAddOn CRD to be available",
		},
	}
}

// applyReleaseVersionAnnotation applies the semver version the operator is reconciling
// towards annotation to the resource template
func applyReleaseVersionAnnotation(template *unstructured.Unstructured) {
	annotations := template.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[utils.AnnotationReleaseVersion] = version.Version
	template.SetAnnotations(annotations)
}
