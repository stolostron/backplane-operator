// Copyright Contributors to the Open Cluster Management project

// Package toggle manages component enable/disable functionality.
//
// This package controls which MCE components are deployed based on
// configuration and cluster capabilities.
package toggle

import (
	"context"

	"fmt"

	bpv1 "github.com/stolostron/backplane-operator/api/v1"
	"github.com/stolostron/backplane-operator/pkg/status"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	AssistedServiceChartDir            = "pkg/templates/charts/toggle/assisted-service"
	CertManagerAddonChartDir           = "pkg/templates/charts/toggle/cert-manager-addon"
	ClusterAPIChartDir                 = "pkg/templates/charts/toggle/cluster-api"
	ClusterAPIK8SChartDir              = "pkg/templates/charts/toggle/cluster-api-k8s"
	ClusterAPIProviderAWSChartDir      = "pkg/templates/charts/toggle/cluster-api-provider-aws"
	ClusterAPIProviderAzureChartDir    = "pkg/templates/charts/toggle/cluster-api-provider-azure"
	ClusterAPIProviderAzureK8SChartDir = "pkg/templates/charts/toggle/cluster-api-provider-azure-k8s"
	ClusterAPIProviderKubeVirtChartDir = "pkg/templates/charts/toggle/cluster-api-provider-kubevirt"
	ClusterAPIProviderMetalChartDir    = "pkg/templates/charts/toggle/cluster-api-provider-metal3"
	ClusterAPIProviderMetalK8SChartDir = "pkg/templates/charts/toggle/cluster-api-provider-metal3-k8s"
	ClusterAPIProviderOAChartDir       = "pkg/templates/charts/toggle/cluster-api-provider-openshift-assisted"
	ClusterAPIProviderOAK8SChartDir    = "pkg/templates/charts/toggle/cluster-api-provider-openshift-assisted-k8s"
	ClusterLifecycleChartDir           = "pkg/templates/charts/toggle/cluster-lifecycle"
	ClusterManagerChartDir             = "pkg/templates/charts/toggle/cluster-manager"
	ClusterPermissionChartDir          = "pkg/templates/charts/toggle/cluster-permission"
	ClusterProxyAddonDir               = "pkg/templates/charts/toggle/cluster-proxy-addon"
	ConsoleMCEChartsDir                = "pkg/templates/charts/toggle/console-mce"
	DiscoveryChartDir                  = "pkg/templates/charts/toggle/discovery-operator"
	FleetNavigationChartDir            = "pkg/templates/charts/toggle/fleet-navigation"
	HiveChartDir                       = "pkg/templates/charts/toggle/hive-operator"
	HostedImportChartDir               = "pkg/templates/charts/hosted/server-foundation"
	HostingImportChartDir              = "pkg/templates/charts/hosting/server-foundation"
	HyperShiftChartDir                 = "pkg/templates/charts/toggle/hypershift"
	ImageBasedInstallOperatorChartDir  = "pkg/templates/charts/toggle/image-based-install-operator"
	ManagedServiceAccountChartDir      = "pkg/templates/charts/toggle/managed-serviceaccount"
	ServerFoundationChartDir           = "pkg/templates/charts/toggle/server-foundation"
)

// EnabledStatus returns a DeploymentStatus StatusReporter that monitors the
// Deployment identified by namespacedName to determine whether the enabled
// component is available.
func EnabledStatus(namespacedName types.NamespacedName) status.StatusReporter {
	return status.DeploymentStatus{
		NamespacedName: namespacedName,
	}
}

// DisabledStatus returns a ToggledOffStatus StatusReporter that verifies every
// resource in resourceList has been removed from the cluster. Each resource is
// identified by its name, namespace, and GVK from the original unstructured
// objects. The component itself is identified by namespacedName.
//
// Callers must include every resource they want checked in resourceList; any
// resource not in the list is not verified. An empty list causes the reporter
// to report success without checking any resources.
func DisabledStatus(namespacedName types.NamespacedName, resourceList []*unstructured.Unstructured) status.StatusReporter {
	removals := []*unstructured.Unstructured{}
	for _, u := range resourceList {
		removals = append(removals, newUnstructured(
			types.NamespacedName{Name: u.GetName(), Namespace: u.GetNamespace()},
			u.GroupVersionKind(),
		))
	}

	return ToggledOffStatus{
		NamespacedName: namespacedName,
		resources:      removals,
	}
}

// ToggledOffStatus fulfills the StatusReporter interface for a toggleable component. It ensures all resources are removed
type ToggledOffStatus struct {
	types.NamespacedName
	resources []*unstructured.Unstructured
}

// GetName returns the name of the toggled-off component, satisfying the
// StatusReporter interface.
func (ts ToggledOffStatus) GetName() string {
	return ts.Name
}

// GetNamespace returns the namespace of the toggled-off component, satisfying
// the StatusReporter interface.
func (ts ToggledOffStatus) GetNamespace() string {
	return ts.Namespace
}

// GetKind returns the fixed string "Component" as the kind for a toggled-off
// component, satisfying the StatusReporter interface.
func (ts ToggledOffStatus) GetKind() string {
	return "Component"
}

// Converts this component's status to a backplane component status
func (ts ToggledOffStatus) Status(k8sClient client.Client) bpv1.ComponentCondition {
	present := []*unstructured.Unstructured{}
	presentString := ""
	for _, u := range ts.resources {
		err := k8sClient.Get(context.TODO(), types.NamespacedName{
			Name:      u.GetName(),
			Namespace: u.GetNamespace(),
		}, u)

		if errors.IsNotFound(err) {
			continue
		}

		if err != nil {
			return bpv1.ComponentCondition{
				Name:               ts.GetName(),
				Kind:               ts.GetKind(),
				Type:               "Unknown",
				Status:             metav1.ConditionUnknown,
				LastUpdateTime:     metav1.Now(),
				LastTransitionTime: metav1.Now(),
				Reason:             "Error checking status",
				Message:            "Error getting resource",
				Available:          false,
			}
		}

		present = append(present, u)
		resourceName := u.GetName()
		if u.GetNamespace() != "" {
			resourceName = fmt.Sprintf("%s/%s", u.GetNamespace(), resourceName)
		}
		presentString = fmt.Sprintf("%s <%s %s>", presentString, u.GetKind(), resourceName)
	}

	if len(present) == 0 {
		// The good ending
		return bpv1.ComponentCondition{
			Name:               ts.GetName(),
			Kind:               ts.GetKind(),
			Type:               "NotPresent",
			Status:             metav1.ConditionTrue,
			LastUpdateTime:     metav1.Now(),
			LastTransitionTime: metav1.Now(),
			Reason:             "ComponentDisabled",
			Message:            "No resources present",
			Available:          true,
		}
	} else {
		conditionMessage := fmt.Sprintf("The following resources remain:%s", presentString)
		return bpv1.ComponentCondition{
			Name:               ts.GetName(),
			Kind:               ts.GetKind(),
			Type:               "Uninstalled",
			Status:             metav1.ConditionFalse,
			LastUpdateTime:     metav1.Now(),
			LastTransitionTime: metav1.Now(),
			Reason:             "ResourcesPresent",
			Message:            conditionMessage,
			Available:          false,
		}
	}
}

func newUnstructured(nn types.NamespacedName, gvk schema.GroupVersionKind) *unstructured.Unstructured {
	u := unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetName(nn.Name)
	u.SetNamespace((nn.Namespace))
	return &u
}
