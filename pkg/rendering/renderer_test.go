// Copyright (c) 2021 Red Hat, Inc.
// Copyright Contributors to the Open Cluster Management project

package renderer

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	backplane "github.com/stolostron/backplane-operator/api/v1"
	"github.com/stolostron/backplane-operator/pkg/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/scheme"
	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	chartsDir  = "pkg/templates/charts/toggle"
	chartsPath = "pkg/templates/charts/toggle/managed-serviceaccount"
	crdsDir    = "../../hack/unit-test-crds"
)

func TestRender(t *testing.T) {

	os.Setenv("DIRECTORY_OVERRIDE", "../../")
	defer os.Unsetenv("DIRECTORY_OVERRIDE")

	availabilityList := []string{"clusterclaims-controller", "cluster-curator-controller", "managedcluster-import-controller-v2", "ocm-controller", "ocm-proxyserver", "ocm-webhook"}
	backplaneNodeSelector := map[string]string{"select": "test", "select2": "test2"}
	backplaneImagePullSecret := "test"
	backplaneNamespace := "default"
	backplaneAvailability := backplane.HAHigh
	backplaneTolerations := []corev1.Toleration{
		{
			Key:      "dedicated",
			Operator: "Exists",
			Effect:   "NoSchedule",
			Value:    "test",
		},
		{
			Key:      "node.ocs.openshift.io/storage",
			Operator: "Equal",
			Value:    "true",
			Effect:   "NoSchedule",
		},
		{
			Key:      "false",
			Operator: "false",
			Value:    "true",
			Effect:   "true",
		},
		{
			Key:      "22",
			Operator: "23",
			Value:    "24",
			Effect:   "25",
		},
		{
			Key:      "22.0",
			Operator: "23.1",
			Value:    "24.2",
			Effect:   "25.3",
		},
	}
	testBackplane := &backplane.MultiClusterEngine{
		ObjectMeta: metav1.ObjectMeta{
			Name: "testBackplane",
		},
		Spec: backplane.MultiClusterEngineSpec{
			AvailabilityConfig: backplaneAvailability,
			NodeSelector:       backplaneNodeSelector,
			ImagePullSecret:    backplaneImagePullSecret,
			Tolerations:        backplaneTolerations,
			TargetNamespace:    backplaneNamespace,
			NetworkPolicies:    &backplane.NetworkPoliciesConfig{Enabled: true},
		},
		Status: backplane.MultiClusterEngineStatus{
			Phase: "",
		},
	}
	containsHTTP := false
	containsHTTPS := false
	containsNO := false
	os.Setenv("POD_NAMESPACE", "default")
	os.Setenv("HTTP_PROXY", "test1")
	os.Setenv("HTTPS_PROXY", "test2")
	os.Setenv("NO_PROXY", "test3")
	os.Setenv("ACM_HUB_OCP_VERSION", "4.10.0")

	testImages := map[string]string{}
	for _, v := range utils.GetTestImages() {
		testImages[v] = "quay.io/test/test:Test"
	}
	templateOverrides := map[string]string{}

	// multiple charts
	chartsDir := chartsDir
	templates, errs := RenderCharts(chartsDir, testBackplane, testImages, templateOverrides)
	if len(errs) > 0 {
		for _, err := range errs {
			t.Log(err.Error())
		}
		t.Fatalf("failed to retrieve templates")
		if len(templates) == 0 {
			t.Fatalf("Unable to render templates")
		}
	}
	for _, template := range templates {
		if template.GetKind() == "Deployment" {
			deployment := &appsv1.Deployment{}
			err := runtime.DefaultUnstructuredConverter.FromUnstructured(template.Object, deployment)
			if err != nil {
				fmt.Println("KV Pair: ", template)
				t.Fatal(err.Error())
			}

			selectorEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.NodeSelector, backplaneNodeSelector)
			if !selectorEquality {
				t.Fatalf("Node Selector did not propagate to the deployments use")
			}
			secretEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.ImagePullSecrets[0].Name, backplaneImagePullSecret)
			if !secretEquality {
				t.Fatalf("Image Pull Secret did not propagate to the deployments use")
			}
			tolerationEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.Tolerations, backplaneTolerations)
			if !tolerationEquality {
				t.Fatalf("Toleration did not propagate to the deployments use")
			}
			if deployment.ObjectMeta.Namespace != backplaneNamespace {
				t.Fatalf("Namespace did not propagate to the deployments use")
			}

			if deployment.Spec.Template.Spec.SecurityContext == nil {
				t.Logf("SecurityContext doesn't exist %s", deployment.Name)
			} else if profile := deployment.Spec.Template.Spec.SecurityContext.SeccompProfile; profile == nil || profile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Logf("Seccomp does not have runtime default type on deployment %s", deployment.Name)
			} else {
				t.Fatalf("Seccomp should not have runtime default type on deployment in 4.10 %s", deployment.Name)
			}

			if utils.Contains(availabilityList, deployment.ObjectMeta.Name) && *deployment.Spec.Replicas != 2 {
				t.Fatalf("AvailabilityConfig did not propagate to the %s deployment", deployment.ObjectMeta.Name)
			}

			for _, proxyVar := range deployment.Spec.Template.Spec.Containers[0].Env {
				switch proxyVar.Name {
				case "HTTP_PROXY":
					containsHTTP = true
					if proxyVar.Value != "test1" {
						t.Fatalf("HTTP_PROXY not propagated")
					}
				case "HTTPS_PROXY":
					containsHTTPS = true
					if proxyVar.Value != "test2" {
						t.Fatalf("HTTPS_PROXY not propagated")
					}
				case "NO_PROXY":
					containsNO = true
					if proxyVar.Value != "test3" {
						t.Fatalf("NO_PROXY not propagated")
					}
				}

			}

			if !containsHTTP || !containsHTTPS || !containsNO {
				t.Fatalf("proxy variables not set in %s", deployment.ObjectMeta.Name)
			}
			containsHTTP = false
			containsHTTPS = false
			containsNO = false
		}
		if template.GetKind() == "AddOnDeploymentConfig" {
			addonDep := &addonv1alpha1.AddOnDeploymentConfig{}
			err := runtime.DefaultUnstructuredConverter.FromUnstructured(template.Object, addonDep)
			if err != nil {
				fmt.Println("KV Pair: ", template)
				t.Fatal(err.Error())
			}
			// NodePlacement is optional on AddOnDeploymentConfig (a *NodePlacement pointer); not
			// every chart propagates MCE's NodeSelector/Tolerations into it (e.g.
			// cert-manager-addon-config has none, since it doesn't customize per-cluster
			// scheduling). Only assert propagation for charts that actually set it, rather than
			// assuming every AddOnDeploymentConfig does.
			if addonDep.Spec.NodePlacement != nil {
				if nodePlacement := addonDep.Spec.NodePlacement.NodeSelector; !reflect.DeepEqual(nodePlacement, backplaneNodeSelector) {
					t.Fatalf("NodeSelector did not propagate to the template %s: expected %#v, got %#v", addonDep.Name, backplaneNodeSelector, nodePlacement)
				}
				if tolerationPlacement := addonDep.Spec.NodePlacement.Tolerations; !reflect.DeepEqual(tolerationPlacement, backplaneTolerations) {
					t.Fatalf("Toleration did not propagate to the template %s: expected %v, got %v", addonDep.Name, backplaneTolerations, tolerationPlacement)
				}
			}
		}

	}

	// single chart
	singleChartTestImages := map[string]string{}
	for _, v := range utils.GetTestImages() {
		singleChartTestImages[v] = "quay.io/test/test:Test"
	}

	chartsPath := chartsPath
	singleChartTemplates, errs := RenderChart(chartsPath, testBackplane, singleChartTestImages, templateOverrides)

	if len(errs) > 0 {
		for _, err := range errs {
			t.Log(err.Error())
		}
		t.Fatalf("failed to retrieve templates")
		if len(singleChartTemplates) == 0 {
			t.Fatalf("Unable to render templates")
		}
	}
	for _, template := range singleChartTemplates {
		if template.GetKind() == "Deployment" {
			deployment := &appsv1.Deployment{}
			err := runtime.DefaultUnstructuredConverter.FromUnstructured(template.Object, deployment)
			if err != nil {
				t.Fatal(err.Error())
			}

			selectorEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.NodeSelector, backplaneNodeSelector)
			if !selectorEquality {
				t.Fatalf("Node Selector did not propagate to the deployments use")
			}
			secretEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.ImagePullSecrets[0].Name, backplaneImagePullSecret)
			if !secretEquality {
				t.Fatalf("Image Pull Secret did not propagate to the deployments use")
			}
			tolerationEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.Tolerations, backplaneTolerations)
			if !tolerationEquality {
				t.Fatalf("Toleration did not propagate to the deployments use")
			}
			if deployment.ObjectMeta.Namespace != backplaneNamespace {
				t.Fatalf("Namespace did not propagate to the deployments use")
			}

			if utils.Contains(availabilityList, deployment.ObjectMeta.Name) && *deployment.Spec.Replicas != 1 {
				t.Fatalf("AvailabilityConfig did not propagate to the deployments use")
			}

			for _, proxyVar := range deployment.Spec.Template.Spec.Containers[0].Env {
				switch proxyVar.Name {
				case "HTTP_PROXY":
					containsHTTP = true
					if proxyVar.Value != "test1" {
						t.Fatalf("HTTP_PROXY not propagated")
					}
				case "HTTPS_PROXY":
					containsHTTPS = true
					if proxyVar.Value != "test2" {
						t.Fatalf("HTTPS_PROXY not propagated")
					}
				case "NO_PROXY":
					containsNO = true
					if proxyVar.Value != "test3" {
						t.Fatalf("NO_PROXY not propagated")
					}
				}
			}

			if !containsHTTP || !containsHTTPS || !containsNO {
				t.Fatalf("proxy variables not set")
			}
			containsHTTP = false
			containsHTTPS = false
			containsNO = false
		}

	}

	os.Unsetenv("HTTP_PROXY")
	os.Unsetenv("HTTPS_PROXY")
	os.Unsetenv("NO_PROXY")
	os.Unsetenv("POD_NAMESPACE")
	os.Unsetenv("ACM_HUB_OCP_VERSION")

}

func TestClusterProxyManagedProxyConfigurationArgs(t *testing.T) {
	t.Setenv("DIRECTORY_OVERRIDE", "../../")
	t.Setenv("ACM_HUB_OCP_VERSION", "4.12.0")
	t.Setenv("ACM_CLUSTER_INGRESS_DOMAIN", "example.com")

	testImages := map[string]string{}
	for _, image := range utils.GetTestImages() {
		testImages[image] = "quay.io/test/test:Test"
	}

	tests := []struct {
		name           string
		availability   backplane.AvailabilityType
		proxyAgentArgs []string
	}{
		{
			name:           "basic availability",
			availability:   backplane.HABasic,
			proxyAgentArgs: []string{"--keepalive-time=30s"},
		},
		{
			name:           "high availability",
			availability:   backplane.HAHigh,
			proxyAgentArgs: []string{"--sync-forever", "--keepalive-time=30s"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mce := &backplane.MultiClusterEngine{
				ObjectMeta: metav1.ObjectMeta{Name: "testBackplane"},
				Spec: backplane.MultiClusterEngineSpec{
					AvailabilityConfig: tt.availability,
					TargetNamespace:    "default",
				},
			}

			templates, errs := RenderChart(
				"pkg/templates/charts/toggle/cluster-proxy-addon",
				mce,
				testImages,
				map[string]string{},
			)
			if len(errs) > 0 {
				t.Fatalf("failed to render cluster-proxy-addon: %v", errs)
			}

			var managedProxy *unstructured.Unstructured
			for _, template := range templates {
				if template.GetKind() == "ManagedProxyConfiguration" && template.GetName() == "cluster-proxy" {
					managedProxy = template
					break
				}
			}
			if managedProxy == nil {
				t.Fatal("ManagedProxyConfiguration cluster-proxy was not rendered")
			}

			proxyAgentArgs, found, err := unstructured.NestedStringSlice(
				managedProxy.Object, "spec", "proxyAgent", "additionalArgs")
			if err != nil {
				t.Fatalf("read proxy-agent additionalArgs: %v", err)
			}
			if !found {
				t.Fatal("proxy-agent additionalArgs were not rendered")
			}
			if !reflect.DeepEqual(proxyAgentArgs, tt.proxyAgentArgs) {
				t.Fatalf("proxy-agent additionalArgs = %v, want %v", proxyAgentArgs, tt.proxyAgentArgs)
			}

			proxyServerArgs, found, err := unstructured.NestedStringSlice(
				managedProxy.Object, "spec", "proxyServer", "additionalArgs")
			if err != nil {
				t.Fatalf("read proxy-server additionalArgs: %v", err)
			}
			if !found {
				t.Fatal("proxy-server additionalArgs were not rendered")
			}
			wantProxyServerArgs := []string{"--keepalive-time=30s"}
			if !reflect.DeepEqual(proxyServerArgs, wantProxyServerArgs) {
				t.Fatalf("proxy-server additionalArgs = %v, want %v", proxyServerArgs, wantProxyServerArgs)
			}
		})
	}
}

func TestNonOCPRender(t *testing.T) {

	os.Setenv("DIRECTORY_OVERRIDE", "../../")
	defer os.Unsetenv("DIRECTORY_OVERRIDE")
	originalDeployOnOCP := utils.DeployOnOCP()
	defer utils.SetDeployOnOCP(originalDeployOnOCP)
	utils.SetDeployOnOCP(false)
	availabilityList := []string{"clusterclaims-controller", "cluster-curator-controller", "managedcluster-import-controller-v2", "ocm-controller", "ocm-proxyserver", "ocm-webhook"}
	backplaneNodeSelector := map[string]string{"select": "test", "select2": "test2"}
	backplaneImagePullSecret := "test"
	backplaneNamespace := "default"
	backplaneAvailability := backplane.HAHigh
	backplaneTolerations := []corev1.Toleration{
		{
			Key:      "dedicated",
			Operator: "Exists",
			Effect:   "NoSchedule",
			Value:    "test",
		},
		{
			Key:      "node.ocs.openshift.io/storage",
			Operator: "Equal",
			Value:    "true",
			Effect:   "NoSchedule",
		},
		{
			Key:      "false",
			Operator: "false",
			Value:    "true",
			Effect:   "true",
		},
		{
			Key:      "22",
			Operator: "23",
			Value:    "24",
			Effect:   "25",
		},
		{
			Key:      "22.0",
			Operator: "23.1",
			Value:    "24.2",
			Effect:   "25.3",
		},
	}
	testBackplane := &backplane.MultiClusterEngine{
		ObjectMeta: metav1.ObjectMeta{
			Name: "testBackplane",
		},
		Spec: backplane.MultiClusterEngineSpec{
			AvailabilityConfig: backplaneAvailability,
			NodeSelector:       backplaneNodeSelector,
			ImagePullSecret:    backplaneImagePullSecret,
			Tolerations:        backplaneTolerations,
			TargetNamespace:    backplaneNamespace,
			NetworkPolicies:    &backplane.NetworkPoliciesConfig{Enabled: true},
		},
		Status: backplane.MultiClusterEngineStatus{
			Phase: "",
		},
	}
	containsHTTP := false
	containsHTTPS := false
	containsNO := false
	os.Setenv("POD_NAMESPACE", "default")
	os.Setenv("HTTP_PROXY", "test1")
	os.Setenv("HTTPS_PROXY", "test2")
	os.Setenv("NO_PROXY", "test3")
	os.Setenv("ACM_HUB_OCP_VERSION", "4.10.0")

	testImages := map[string]string{}
	for _, v := range utils.GetTestImages() {
		testImages[v] = "quay.io/test/test:Test"
	}
	templateOverrides := map[string]string{}

	// multiple charts
	chartsDir := chartsDir
	templates, errs := RenderCharts(chartsDir, testBackplane, testImages, templateOverrides)
	if len(errs) > 0 {
		for _, err := range errs {
			t.Log(err.Error())
		}
		t.Fatalf("failed to retrieve templates")
		if len(templates) == 0 {
			t.Fatalf("Unable to render templates")
		}
	}
	for _, template := range templates {
		if template.GetKind() == "Deployment" {
			deployment := &appsv1.Deployment{}
			err := runtime.DefaultUnstructuredConverter.FromUnstructured(template.Object, deployment)
			if err != nil {
				fmt.Println("KV Pair: ", template)
				t.Fatal(err.Error())
			}

			selectorEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.NodeSelector, backplaneNodeSelector)
			if !selectorEquality {
				t.Fatalf("Node Selector did not propagate to the deployments use")
			}
			secretEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.ImagePullSecrets[0].Name, backplaneImagePullSecret)
			if !secretEquality {
				t.Fatalf("Image Pull Secret did not propagate to the deployments use")
			}
			tolerationEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.Tolerations, backplaneTolerations)
			if !tolerationEquality {
				t.Fatalf("Toleration did not propagate to the deployments use")
			}
			if deployment.ObjectMeta.Namespace != backplaneNamespace {
				t.Fatalf("Namespace did not propagate to the deployments use")
			}

			if deployment.Spec.Template.Spec.SecurityContext == nil {
				t.Logf("SecurityContext doesn't exist %s", deployment.Name)
			} else if profile := deployment.Spec.Template.Spec.SecurityContext.SeccompProfile; profile == nil || profile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Logf("Seccomp does not have runtime default type on deployment %s", deployment.Name)
			} else {
				t.Fatalf("Seccomp should not have runtime default type on deployment in 4.10 %s", deployment.Name)
			}

			if utils.Contains(availabilityList, deployment.ObjectMeta.Name) && *deployment.Spec.Replicas != 2 {
				t.Fatalf("AvailabilityConfig did not propagate to the %s deployment", deployment.ObjectMeta.Name)
			}

			for _, proxyVar := range deployment.Spec.Template.Spec.Containers[0].Env {
				switch proxyVar.Name {
				case "HTTP_PROXY":
					containsHTTP = true
					if proxyVar.Value != "test1" {
						t.Fatalf("HTTP_PROXY not propagated")
					}
				case "HTTPS_PROXY":
					containsHTTPS = true
					if proxyVar.Value != "test2" {
						t.Fatalf("HTTPS_PROXY not propagated")
					}
				case "NO_PROXY":
					containsNO = true
					if proxyVar.Value != "test3" {
						t.Fatalf("NO_PROXY not propagated")
					}
				}

			}

			if !containsHTTP || !containsHTTPS || !containsNO {
				t.Fatalf("proxy variables not set in %s", deployment.ObjectMeta.Name)
			}
			containsHTTP = false
			containsHTTPS = false
			containsNO = false
		}
		if template.GetKind() == "AddOnDeploymentConfig" {
			addonDep := &addonv1alpha1.AddOnDeploymentConfig{}
			err := runtime.DefaultUnstructuredConverter.FromUnstructured(template.Object, addonDep)
			if err != nil {
				fmt.Println("KV Pair: ", template)
				t.Fatal(err.Error())
			}
			// NodePlacement is optional on AddOnDeploymentConfig (a *NodePlacement pointer); not
			// every chart propagates MCE's NodeSelector/Tolerations into it (e.g.
			// cert-manager-addon-config has none, since it doesn't customize per-cluster
			// scheduling). Only assert propagation for charts that actually set it, rather than
			// assuming every AddOnDeploymentConfig does.
			if addonDep.Spec.NodePlacement != nil {
				if nodePlacement := addonDep.Spec.NodePlacement.NodeSelector; !reflect.DeepEqual(nodePlacement, backplaneNodeSelector) {
					t.Fatalf("NodeSelector did not propagate to the template %s: expected %#v, got %#v", addonDep.Name, backplaneNodeSelector, nodePlacement)
				}
				if tolerationPlacement := addonDep.Spec.NodePlacement.Tolerations; !reflect.DeepEqual(tolerationPlacement, backplaneTolerations) {
					t.Fatalf("Toleration did not propagate to the template %s: expected %v, got %v", addonDep.Name, backplaneTolerations, tolerationPlacement)
				}
			}
		}

	}

	// single chart
	singleChartTestImages := map[string]string{}
	for _, v := range utils.GetTestImages() {
		singleChartTestImages[v] = "quay.io/test/test:Test"
	}

	chartsPath := chartsPath
	singleChartTemplates, errs := RenderChart(chartsPath, testBackplane, singleChartTestImages, templateOverrides)

	if len(errs) > 0 {
		for _, err := range errs {
			t.Log(err.Error())
		}
		t.Fatalf("failed to retrieve templates")
		if len(singleChartTemplates) == 0 {
			t.Fatalf("Unable to render templates")
		}
	}
	for _, template := range singleChartTemplates {
		if template.GetKind() == "Deployment" {
			deployment := &appsv1.Deployment{}
			err := runtime.DefaultUnstructuredConverter.FromUnstructured(template.Object, deployment)
			if err != nil {
				t.Fatal(err.Error())
			}

			selectorEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.NodeSelector, backplaneNodeSelector)
			if !selectorEquality {
				t.Fatalf("Node Selector did not propagate to the deployments use")
			}
			secretEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.ImagePullSecrets[0].Name, backplaneImagePullSecret)
			if !secretEquality {
				t.Fatalf("Image Pull Secret did not propagate to the deployments use")
			}
			tolerationEquality := reflect.DeepEqual(deployment.Spec.Template.Spec.Tolerations, backplaneTolerations)
			if !tolerationEquality {
				t.Fatalf("Toleration did not propagate to the deployments use")
			}
			if deployment.ObjectMeta.Namespace != backplaneNamespace {
				t.Fatalf("Namespace did not propagate to the deployments use")
			}

			if utils.Contains(availabilityList, deployment.ObjectMeta.Name) && *deployment.Spec.Replicas != 1 {
				t.Fatalf("AvailabilityConfig did not propagate to the deployments use")
			}

			for _, proxyVar := range deployment.Spec.Template.Spec.Containers[0].Env {
				switch proxyVar.Name {
				case "HTTP_PROXY":
					containsHTTP = true
					if proxyVar.Value != "test1" {
						t.Fatalf("HTTP_PROXY not propagated")
					}
				case "HTTPS_PROXY":
					containsHTTPS = true
					if proxyVar.Value != "test2" {
						t.Fatalf("HTTPS_PROXY not propagated")
					}
				case "NO_PROXY":
					containsNO = true
					if proxyVar.Value != "test3" {
						t.Fatalf("NO_PROXY not propagated")
					}
				}
			}

			if !containsHTTP || !containsHTTPS || !containsNO {
				t.Fatalf("proxy variables not set")
			}
			containsHTTP = false
			containsHTTPS = false
			containsNO = false
		}

	}

	os.Unsetenv("HTTP_PROXY")
	os.Unsetenv("HTTPS_PROXY")
	os.Unsetenv("NO_PROXY")
	os.Unsetenv("POD_NAMESPACE")
	os.Unsetenv("ACM_HUB_OCP_VERSION")

}

func TestRenderCoreCRDs(t *testing.T) {
	tests := []struct {
		name   string
		crdDir string
		want   []error
	}{
		{
			name:   "Render CRDs directory",
			crdDir: crdsDir,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var backplaneConfig *backplane.MultiClusterEngine
			got, errs := RenderCRDs(tt.crdDir, backplaneConfig, []string{})
			if errs != nil && len(errs) > 1 {
				t.Errorf("RenderCRDs() got = %v, want %v", errs, nil)
			}

			for _, u := range got {
				kind := "CustomResourceDefinition"
				apiVersion := "apiextensions.k8s.io/v1"
				if u.GetKind() != kind {
					t.Errorf("RenderCRDs() got Kind = %v, want Kind %v", errs, kind)
				}

				if u.GetAPIVersion() != apiVersion {
					t.Errorf("RenderCRDs() got apiversion = %v, want apiversion %v", errs, apiVersion)
				}
			}
		})
	}
}
func TestRenderCRDs(t *testing.T) {
	testBackplane := &backplane.MultiClusterEngine{
		ObjectMeta: metav1.ObjectMeta{
			Name: "testBackplane",
		},
		Spec: backplane.MultiClusterEngineSpec{},
		Status: backplane.MultiClusterEngineStatus{
			Phase: "",
		},
	}
	tests := []struct {
		name   string
		crdDir string
		want   []error
	}{
		{
			name:   "Render CRDs directory",
			crdDir: crdsDir,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, errs := RenderCRDs(tt.crdDir, testBackplane, []string{})
			if errs != nil && len(errs) > 1 {
				t.Errorf("RenderCRDs() got = %v, want %v", errs, nil)
			}

			for _, u := range got {
				kind := "CustomResourceDefinition"
				apiVersion := "apiextensions.k8s.io/v1"
				if u.GetKind() != kind {
					t.Errorf("RenderCRDs() got Kind = %v, want Kind %v", errs, kind)
				}

				if u.GetAPIVersion() != apiVersion {
					t.Errorf("RenderCRDs() got apiversion = %v, want apiversion %v", errs, apiVersion)
				}

				namespace, conversion, _ := unstructured.NestedString(u.Object, "spec", "conversion", "webhook", "clientConfig", "service", "namespace")
				if conversion && namespace != "" {
					t.Errorf("did not properly set namespace")
				}

			}
		})
	}
}

func TestRenderCRDsSkipDirectories(t *testing.T) {
	// Test that "cluster-api" skip doesn't affect "cluster-api-provider-aws"
	tests := []struct {
		name         string
		crdDir       string
		skipDirs     []string
		expectedCRDs map[string]bool // CRD names that should be rendered
	}{
		{
			name:     "Skip cluster-api but not cluster-api-provider-aws",
			crdDir:   "../../test/unit-test-crds",
			skipDirs: []string{"cluster-api"},
			expectedCRDs: map[string]bool{
				// CAPA CRDs should still be rendered
				"awsclusters.infrastructure.cluster.x-k8s.io": true,
				// CAPI CRDs should be skipped
				"clusters.cluster.x-k8s.io": false,
			},
		},
		{
			name:     "Skip cluster-api-provider-aws but not cluster-api",
			crdDir:   "../../test/unit-test-crds",
			skipDirs: []string{"cluster-api-provider-aws"},
			expectedCRDs: map[string]bool{
				// CAPI CRDs should be rendered
				"clusters.cluster.x-k8s.io": true,
				// CAPA CRDs should be skipped
				"awsclusters.infrastructure.cluster.x-k8s.io": false,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, errs := RenderCRDs(tt.crdDir, nil, tt.skipDirs)
			if len(errs) > 0 {
				t.Errorf("RenderCRDs() errors = %v", errs)
			}

			// Create map of rendered CRD names
			renderedCRDs := make(map[string]bool)
			for _, crd := range got {
				renderedCRDs[crd.GetName()] = true
			}

			// Check expectations
			for expectedCRD, shouldBeRendered := range tt.expectedCRDs {
				_, wasRendered := renderedCRDs[expectedCRD]
				if shouldBeRendered && !wasRendered {
					t.Errorf("Expected CRD %s to be rendered but it was skipped", expectedCRD)
				}
				if !shouldBeRendered && wasRendered {
					t.Errorf("Expected CRD %s to be skipped but it was rendered", expectedCRD)
				}
			}
		})
	}
}

func TestNetworkPoliciesValueInjection(t *testing.T) {
	os.Setenv("DIRECTORY_OVERRIDE", "../../")
	defer os.Unsetenv("DIRECTORY_OVERRIDE")
	os.Setenv("POD_NAMESPACE", "default")
	defer os.Unsetenv("POD_NAMESPACE")
	os.Setenv("ACM_HUB_OCP_VERSION", "4.12.0")
	defer os.Unsetenv("ACM_HUB_OCP_VERSION")

	testImages := map[string]string{}
	for _, v := range utils.GetTestImages() {
		testImages[v] = "quay.io/test/test:Test"
	}

	t.Run("NetworkPolicies enabled renders NP template", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: true},
			},
		}

		templates, errs := RenderChart("pkg/templates/charts/toggle/hypershift", mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		expectedNPs := map[string]bool{
			"hypershift-addon-manager-network-policy": false,
			"hcp-cli-download-network-policy":         false,
		}
		for _, tmpl := range templates {
			if tmpl.GetKind() == "NetworkPolicy" {
				if _, ok := expectedNPs[tmpl.GetName()]; ok {
					expectedNPs[tmpl.GetName()] = true
				} else {
					t.Errorf("unexpected NetworkPolicy name: %s", tmpl.GetName())
				}
			}
		}
		for name, found := range expectedNPs {
			if !found {
				t.Errorf("expected NetworkPolicy %s when networkPolicies.enabled=true", name)
			}
		}
	})

	t.Run("NetworkPolicies disabled excludes NP template", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: false},
			},
		}

		templates, errs := RenderChart("pkg/templates/charts/toggle/hypershift", mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		for _, tmpl := range templates {
			if tmpl.GetKind() == "NetworkPolicy" {
				t.Error("NetworkPolicy should not be rendered when networkPolicies.enabled=false")
			}
		}
	})
}

func TestClusterLifecycleStateMetricsNetworkPolicies(t *testing.T) {
	t.Setenv("DIRECTORY_OVERRIDE", "../../")
	t.Setenv("POD_NAMESPACE", "default")
	t.Setenv("ACM_HUB_OCP_VERSION", "4.12.0")

	testImages := map[string]string{}
	for _, v := range utils.GetTestImages() {
		testImages[v] = "quay.io/test/test:Test"
	}

	clcChart := "pkg/templates/charts/toggle/cluster-lifecycle"
	const npName = "clusterlifecycle-state-metrics-network-policy"

	t.Run("NetworkPolicies enabled renders CLSM NP", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: true},
			},
		}

		templates, errs := RenderChart(clcChart, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		// The cluster-lifecycle chart renders a NetworkPolicy per controller from a
		// single multi-document networkpolicy.yaml, plus a separate CLSM policy file.
		// Assert all of them are present to guard against the renderer only decoding
		// the first document in a multi-document template file.
		wantNames := map[string]bool{
			npName:                                  false, // clusterlifecycle-state-metrics-network-policy
			"cluster-curator-controller-policy":     false,
			"clusterclaims-controller-policy":       false,
			"cluster-image-set-controller-policy":   false,
			"provider-credential-controller-policy": false,
		}
		var np *unstructured.Unstructured
		for _, tmpl := range templates {
			if tmpl.GetKind() != "NetworkPolicy" {
				continue
			}
			name := tmpl.GetName()
			if _, ok := wantNames[name]; ok {
				wantNames[name] = true
			}
			if name == npName {
				np = tmpl
			}
		}
		for name, found := range wantNames {
			if !found {
				t.Errorf("expected NetworkPolicy %s when networkPolicies.enabled=true", name)
			}
		}
		if np == nil {
			t.Fatalf("expected NetworkPolicy %s when networkPolicies.enabled=true", npName)
		}

		podSelector, found, err := unstructured.NestedStringMap(np.Object, "spec", "podSelector", "matchLabels")
		if err != nil || !found {
			t.Fatalf("podSelector NestedStringMap: found=%v err=%v", found, err)
		}
		if podSelector["app"] != "clusterlifecycle-state-metrics-v2" {
			t.Errorf("unexpected podSelector: %v", podSelector)
		}

		ingress, found, err := unstructured.NestedSlice(np.Object, "spec", "ingress")
		if err != nil || !found || len(ingress) == 0 {
			t.Fatalf("expected ingress rules, found=%v err=%v len=%d", found, err, len(ingress))
		}
		rule, ok := ingress[0].(map[string]interface{})
		if !ok {
			t.Fatal("ingress[0] is not a map")
		}
		from, found, err := unstructured.NestedSlice(rule, "from")
		if err != nil || !found || len(from) == 0 {
			t.Fatalf("expected ingress from openshift-monitoring, found=%v err=%v", found, err)
		}
		peer, ok := from[0].(map[string]interface{})
		if !ok {
			t.Fatal("ingress from[0] is not a map")
		}
		nsLabels, found, err := unstructured.NestedStringMap(peer, "namespaceSelector", "matchLabels")
		if err != nil || !found {
			t.Fatalf("namespaceSelector NestedStringMap: found=%v err=%v", found, err)
		}
		if nsLabels["kubernetes.io/metadata.name"] != "openshift-monitoring" {
			t.Errorf("unexpected ingress namespaceSelector: %v", nsLabels)
		}
	})

	t.Run("NetworkPolicies disabled excludes CLSM NP", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: false},
			},
		}

		templates, errs := RenderChart(clcChart, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		for _, tmpl := range templates {
			if tmpl.GetKind() == "NetworkPolicy" {
				t.Errorf("NetworkPolicy should not be rendered when networkPolicies.enabled=false: %s", tmpl.GetName())
			}
		}
	})
}

func TestManagedServiceAccountNetworkPolicies(t *testing.T) {
	os.Setenv("DIRECTORY_OVERRIDE", "../../")
	defer os.Unsetenv("DIRECTORY_OVERRIDE")
	os.Setenv("POD_NAMESPACE", "default")
	defer os.Unsetenv("POD_NAMESPACE")
	os.Setenv("ACM_HUB_OCP_VERSION", "4.12.0")
	defer os.Unsetenv("ACM_HUB_OCP_VERSION")

	testImages := map[string]string{}
	for _, v := range utils.GetTestImages() {
		testImages[v] = "quay.io/test/test:Test"
	}

	addonTemplateContainsAgentNP := func(templates []*unstructured.Unstructured) bool {
		for _, tmpl := range templates {
			if tmpl.GetKind() != "AddOnTemplate" {
				continue
			}
			manifests, found, err := unstructured.NestedSlice(tmpl.Object, "spec", "agentSpec", "workload", "manifests")
			if err != nil || !found {
				continue
			}
			for _, m := range manifests {
				manifest, ok := m.(map[string]interface{})
				if !ok {
					continue
				}
				if manifest["kind"] == "NetworkPolicy" {
					meta, _ := manifest["metadata"].(map[string]interface{})
					if meta != nil && meta["name"] == "managed-serviceaccount-addon-agent-network-policy" {
						return true
					}
				}
			}
		}
		return false
	}

	t.Run("NetworkPolicies enabled embeds agent NP in AddOnTemplate", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: true},
			},
		}

		templates, errs := RenderChart(chartsPath, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}
		if !addonTemplateContainsAgentNP(templates) {
			t.Error("expected managed-serviceaccount-addon-agent-network-policy in AddOnTemplate when networkPolicies.enabled=true")
		}
		// Spoke NP is nested in AddOnTemplate; ensure it is not applied as a hub NetworkPolicy.
		for _, tmpl := range templates {
			if tmpl.GetKind() == "NetworkPolicy" {
				t.Errorf("unexpected top-level NetworkPolicy %s (MSA has no hub manager Deployment)", tmpl.GetName())
			}
		}
	})

	t.Run("NetworkPolicies disabled omits agent NP from AddOnTemplate", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: false},
			},
		}

		templates, errs := RenderChart(chartsPath, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}
		if addonTemplateContainsAgentNP(templates) {
			t.Error("NetworkPolicy should not be embedded in AddOnTemplate when networkPolicies.enabled=false")
		}
	})
}

func TestServerFoundationNetworkPolicies(t *testing.T) {
	os.Setenv("DIRECTORY_OVERRIDE", "../../")
	defer os.Unsetenv("DIRECTORY_OVERRIDE")
	os.Setenv("POD_NAMESPACE", "default")
	defer os.Unsetenv("POD_NAMESPACE")
	os.Setenv("ACM_HUB_OCP_VERSION", "4.12.0")
	defer os.Unsetenv("ACM_HUB_OCP_VERSION")
	// ocm-proxyserver (and its NetworkPolicy) are OCP-only; pin deployOnOCP so
	// earlier tests that flip the package-level flag cannot flake this assertion.
	originalDeployOnOCP := utils.DeployOnOCP()
	defer utils.SetDeployOnOCP(originalDeployOnOCP)
	utils.SetDeployOnOCP(true)

	testImages := map[string]string{}
	for _, v := range utils.GetTestImages() {
		testImages[v] = "quay.io/test/test:Test"
	}

	sfChart := "pkg/templates/charts/toggle/server-foundation"
	expectedNPNames := map[string]bool{
		"managedcluster-import-controller-network-policy": false,
		"ocm-controller-network-policy":                   false,
		"ocm-webhook-network-policy":                      false,
		"ocm-proxyserver-network-policy":                  false,
	}

	t.Run("NetworkPolicies enabled renders hub NPs and controller flag", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: true},
			},
		}

		templates, errs := RenderChart(sfChart, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		found := map[string]bool{}
		for name := range expectedNPNames {
			found[name] = false
		}
		ocmControllerFlag := false
		importControllerFlag := false
		for _, tmpl := range templates {
			if tmpl.GetKind() == "NetworkPolicy" {
				if _, ok := found[tmpl.GetName()]; ok {
					found[tmpl.GetName()] = true
					assertServerFoundationNetworkPolicy(t, tmpl)
				} else {
					t.Errorf("unexpected NetworkPolicy name: %s", tmpl.GetName())
				}
			}
			if tmpl.GetKind() == "Deployment" && tmpl.GetName() == "ocm-controller" {
				containers, foundContainers, err := unstructured.NestedSlice(tmpl.Object, "spec", "template", "spec", "containers")
				if err != nil {
					t.Fatalf("ocm-controller containers NestedSlice: %v", err)
				}
				if !foundContainers {
					t.Fatal("ocm-controller missing spec.template.spec.containers")
				}
				for i, c := range containers {
					container, ok := c.(map[string]interface{})
					if !ok {
						t.Fatalf("ocm-controller containers[%d] is not a map", i)
					}
					args, foundArgs, err := unstructured.NestedStringSlice(container, "args")
					if err != nil {
						t.Fatalf("ocm-controller containers[%d] args NestedStringSlice: %v", i, err)
					}
					if !foundArgs {
						t.Fatalf("ocm-controller containers[%d] missing args", i)
					}
					for _, arg := range args {
						if arg == "--enable-network-policies=true" {
							ocmControllerFlag = true
						}
					}
				}
			}
			if tmpl.GetKind() == "Deployment" && tmpl.GetName() == "managedcluster-import-controller-v2" {
				containers, foundContainers, err := unstructured.NestedSlice(tmpl.Object, "spec", "template", "spec", "containers")
				if err != nil {
					t.Fatalf("managedcluster-import-controller-v2 containers NestedSlice: %v", err)
				}
				if !foundContainers {
					t.Fatal("managedcluster-import-controller-v2 missing spec.template.spec.containers")
				}
				for i, c := range containers {
					container, ok := c.(map[string]interface{})
					if !ok {
						t.Fatalf("managedcluster-import-controller-v2 containers[%d] is not a map", i)
					}
					args, foundArgs, err := unstructured.NestedStringSlice(container, "args")
					if err != nil {
						t.Fatalf("managedcluster-import-controller-v2 containers[%d] args NestedStringSlice: %v", i, err)
					}
					if !foundArgs {
						t.Fatalf("managedcluster-import-controller-v2 containers[%d] missing args", i)
					}
					for _, arg := range args {
						if arg == "--enable-klusterlet-network-policies=true" {
							importControllerFlag = true
						}
					}
				}
			}
		}
		for name, ok := range found {
			if !ok {
				t.Errorf("expected NetworkPolicy %s when networkPolicies.enabled=true", name)
			}
		}
		if !ocmControllerFlag {
			t.Error("expected ocm-controller --enable-network-policies=true when networkPolicies.enabled=true")
		}
		if !importControllerFlag {
			t.Error("expected managedcluster-import-controller-v2 --enable-klusterlet-network-policies=true when networkPolicies.enabled=true")
		}
	})

	t.Run("NetworkPolicies disabled excludes hub NPs and sets flag false", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: false},
			},
		}

		templates, errs := RenderChart(sfChart, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		foundOCMController := false
		foundDisabledFlag := false
		foundImportController := false
		foundImportDisabledFlag := false
		for _, tmpl := range templates {
			if tmpl.GetKind() == "NetworkPolicy" {
				t.Errorf("NetworkPolicy should not be rendered when networkPolicies.enabled=false: %s", tmpl.GetName())
			}
			if tmpl.GetKind() == "Deployment" && tmpl.GetName() == "ocm-controller" {
				foundOCMController = true
				containers, foundContainers, err := unstructured.NestedSlice(tmpl.Object, "spec", "template", "spec", "containers")
				if err != nil {
					t.Fatalf("ocm-controller containers NestedSlice: %v", err)
				}
				if !foundContainers {
					t.Fatal("ocm-controller missing spec.template.spec.containers")
				}
				for i, c := range containers {
					container, ok := c.(map[string]interface{})
					if !ok {
						t.Fatalf("ocm-controller containers[%d] is not a map", i)
					}
					args, foundArgs, err := unstructured.NestedStringSlice(container, "args")
					if err != nil {
						t.Fatalf("ocm-controller containers[%d] args NestedStringSlice: %v", i, err)
					}
					if !foundArgs {
						t.Fatalf("ocm-controller containers[%d] missing args", i)
					}
					for _, arg := range args {
						if arg == "--enable-network-policies=true" {
							t.Error("ocm-controller should not have --enable-network-policies=true when disabled")
						}
						if arg == "--enable-network-policies=false" {
							foundDisabledFlag = true
						}
					}
				}
			}
			if tmpl.GetKind() == "Deployment" && tmpl.GetName() == "managedcluster-import-controller-v2" {
				foundImportController = true
				containers, foundContainers, err := unstructured.NestedSlice(tmpl.Object, "spec", "template", "spec", "containers")
				if err != nil {
					t.Fatalf("managedcluster-import-controller-v2 containers NestedSlice: %v", err)
				}
				if !foundContainers {
					t.Fatal("managedcluster-import-controller-v2 missing spec.template.spec.containers")
				}
				for i, c := range containers {
					container, ok := c.(map[string]interface{})
					if !ok {
						t.Fatalf("managedcluster-import-controller-v2 containers[%d] is not a map", i)
					}
					args, foundArgs, err := unstructured.NestedStringSlice(container, "args")
					if err != nil {
						t.Fatalf("managedcluster-import-controller-v2 containers[%d] args NestedStringSlice: %v", i, err)
					}
					if !foundArgs {
						t.Fatalf("managedcluster-import-controller-v2 containers[%d] missing args", i)
					}
					for _, arg := range args {
						if arg == "--enable-klusterlet-network-policies=true" {
							t.Error("managedcluster-import-controller-v2 should not have --enable-klusterlet-network-policies=true when disabled")
						}
						if arg == "--enable-klusterlet-network-policies=false" {
							foundImportDisabledFlag = true
						}
					}
				}
			}
		}
		if !foundOCMController {
			t.Error("expected ocm-controller Deployment when rendering server-foundation chart")
		}
		if !foundDisabledFlag {
			t.Error("expected ocm-controller --enable-network-policies=false when networkPolicies.enabled=false")
		}
		if !foundImportController {
			t.Error("expected managedcluster-import-controller-v2 Deployment when rendering server-foundation chart")
		}
		if !foundImportDisabledFlag {
			t.Error("expected managedcluster-import-controller-v2 --enable-klusterlet-network-policies=false when networkPolicies.enabled=false")
		}
	})

	t.Run("non-OCP omits proxyserver Deployment and NetworkPolicy", func(t *testing.T) {
		utils.SetDeployOnOCP(false)
		defer utils.SetDeployOnOCP(true)

		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: true},
			},
		}

		templates, errs := RenderChart(sfChart, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		expectedNonOCP := map[string]bool{
			"managedcluster-import-controller-network-policy": false,
			"ocm-controller-network-policy":                   false,
			"ocm-webhook-network-policy":                      false,
		}
		importControllerFlag := false
		for _, tmpl := range templates {
			if tmpl.GetKind() == "Deployment" && tmpl.GetName() == "ocm-proxyserver" {
				t.Error("ocm-proxyserver Deployment should not render when deployOnOCP=false")
			}
			if tmpl.GetKind() == "Deployment" && tmpl.GetName() == "managedcluster-import-controller-v2" {
				containers, foundContainers, err := unstructured.NestedSlice(tmpl.Object, "spec", "template", "spec", "containers")
				if err != nil {
					t.Fatalf("managedcluster-import-controller-v2 containers NestedSlice: %v", err)
				}
				if !foundContainers {
					t.Fatal("managedcluster-import-controller-v2 missing spec.template.spec.containers")
				}
				for i, c := range containers {
					container, ok := c.(map[string]interface{})
					if !ok {
						t.Fatalf("managedcluster-import-controller-v2 containers[%d] is not a map", i)
					}
					args, foundArgs, err := unstructured.NestedStringSlice(container, "args")
					if err != nil {
						t.Fatalf("managedcluster-import-controller-v2 containers[%d] args NestedStringSlice: %v", i, err)
					}
					if !foundArgs {
						t.Fatalf("managedcluster-import-controller-v2 containers[%d] missing args", i)
					}
					for _, arg := range args {
						if arg == "--enable-klusterlet-network-policies=true" {
							importControllerFlag = true
						}
					}
				}
			}
			if tmpl.GetKind() != "NetworkPolicy" {
				continue
			}
			if tmpl.GetName() == "ocm-proxyserver-network-policy" {
				t.Error("ocm-proxyserver-network-policy should not render when deployOnOCP=false")
				continue
			}
			if _, ok := expectedNonOCP[tmpl.GetName()]; ok {
				expectedNonOCP[tmpl.GetName()] = true
				assertServerFoundationNetworkPolicy(t, tmpl)
			} else {
				t.Errorf("unexpected NetworkPolicy name: %s", tmpl.GetName())
			}
		}
		for name, ok := range expectedNonOCP {
			if !ok {
				t.Errorf("expected NetworkPolicy %s when networkPolicies.enabled=true on non-OCP", name)
			}
		}
		if !importControllerFlag {
			t.Error("expected managedcluster-import-controller-v2 --enable-klusterlet-network-policies=true on non-OCP path")
		}
	})

	t.Run("non-OCP sets klusterlet network policies flag false when disabled", func(t *testing.T) {
		utils.SetDeployOnOCP(false)
		defer utils.SetDeployOnOCP(true)

		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: false},
			},
		}

		templates, errs := RenderChart(sfChart, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		foundImportController := false
		foundDisabledFlag := false
		for _, tmpl := range templates {
			if tmpl.GetKind() != "Deployment" || tmpl.GetName() != "managedcluster-import-controller-v2" {
				continue
			}
			foundImportController = true
			containers, found, err := unstructured.NestedSlice(tmpl.Object, "spec", "template", "spec", "containers")
			if err != nil || !found {
				t.Fatalf("managedcluster-import-controller-v2 missing containers: %v", err)
			}
			for i, c := range containers {
				container, ok := c.(map[string]interface{})
				if !ok {
					t.Fatalf("managedcluster-import-controller-v2 containers[%d] is not a map", i)
				}
				args, foundArgs, err := unstructured.NestedStringSlice(container, "args")
				if err != nil || !foundArgs {
					t.Fatalf("managedcluster-import-controller-v2 containers[%d] missing args: %v", i, err)
				}
				for _, arg := range args {
					if arg == "--enable-klusterlet-network-policies=true" {
						t.Error("managedcluster-import-controller-v2 should not have --enable-klusterlet-network-policies=true when disabled on non-OCP")
					}
					if arg == "--enable-klusterlet-network-policies=false" {
						foundDisabledFlag = true
					}
				}
			}
		}
		if !foundImportController {
			t.Error("expected managedcluster-import-controller-v2 Deployment on non-OCP path")
		}
		if !foundDisabledFlag {
			t.Error("expected managedcluster-import-controller-v2 --enable-klusterlet-network-policies=false on non-OCP path when disabled")
		}
	})

	hostingChart := "pkg/templates/charts/hosting/server-foundation"

	t.Run("Hosting chart passes ENABLE_KLUSTERLET_NETWORK_POLICIES env var when enabled", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: true},
			},
		}

		templates, errs := RenderChart(hostingChart, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		foundEnvVar := false
		for _, tmpl := range templates {
			if tmpl.GetKind() != "Deployment" || tmpl.GetName() != "managedcluster-import-controller-v2" {
				continue
			}
			containers, found, err := unstructured.NestedSlice(tmpl.Object, "spec", "template", "spec", "containers")
			if err != nil || !found {
				t.Fatalf("hosting import controller missing containers: %v", err)
			}
			for i, c := range containers {
				container, ok := c.(map[string]interface{})
				if !ok {
					t.Fatalf("hosting import controller containers[%d] is not a map", i)
				}
				envList, found, err := unstructured.NestedSlice(container, "env")
				if err != nil || !found {
					t.Fatalf("hosting import controller missing env: %v", err)
				}
				for j, e := range envList {
					env, ok := e.(map[string]interface{})
					if !ok {
						t.Fatalf("hosting import controller env[%d] is not a map", j)
					}
					if env["name"] == "ENABLE_KLUSTERLET_NETWORK_POLICIES" && env["value"] == "true" {
						foundEnvVar = true
					}
				}
			}
		}
		if !foundEnvVar {
			t.Error("expected ENABLE_KLUSTERLET_NETWORK_POLICIES=true env var in hosting import controller when networkPolicies.enabled=true")
		}
	})

	t.Run("Hosting chart passes ENABLE_KLUSTERLET_NETWORK_POLICIES env var when disabled", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "default",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: false},
			},
		}

		templates, errs := RenderChart(hostingChart, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		foundEnvVar := false
		for _, tmpl := range templates {
			if tmpl.GetKind() != "Deployment" || tmpl.GetName() != "managedcluster-import-controller-v2" {
				continue
			}
			containers, found, err := unstructured.NestedSlice(tmpl.Object, "spec", "template", "spec", "containers")
			if err != nil || !found {
				t.Fatalf("hosting import controller missing containers: %v", err)
			}
			for i, c := range containers {
				container, ok := c.(map[string]interface{})
				if !ok {
					t.Fatalf("hosting import controller containers[%d] is not a map", i)
				}
				envList, found, err := unstructured.NestedSlice(container, "env")
				if err != nil || !found {
					t.Fatalf("hosting import controller missing env: %v", err)
				}
				for j, e := range envList {
					env, ok := e.(map[string]interface{})
					if !ok {
						t.Fatalf("hosting import controller env[%d] is not a map", j)
					}
					if env["name"] == "ENABLE_KLUSTERLET_NETWORK_POLICIES" {
						if env["value"] == "true" {
							t.Error("hosting import controller should not have ENABLE_KLUSTERLET_NETWORK_POLICIES=true when disabled")
						}
						if env["value"] == "false" {
							foundEnvVar = true
						}
					}
				}
			}
		}
		if !foundEnvVar {
			t.Error("expected ENABLE_KLUSTERLET_NETWORK_POLICIES=false env var in hosting import controller when networkPolicies.enabled=false")
		}
	})
}

func TestClusterManagerNetworkPolicies(t *testing.T) {
	os.Setenv("DIRECTORY_OVERRIDE", "../../")
	defer os.Unsetenv("DIRECTORY_OVERRIDE")
	os.Setenv("POD_NAMESPACE", "default")
	defer os.Unsetenv("POD_NAMESPACE")
	os.Setenv("ACM_HUB_OCP_VERSION", "4.12.0")
	defer os.Unsetenv("ACM_HUB_OCP_VERSION")

	testImages := map[string]string{}
	for _, v := range utils.GetTestImages() {
		testImages[v] = "quay.io/test/test:Test"
	}

	cmChart := "pkg/templates/charts/toggle/cluster-manager"
	const npName = "cluster-manager-network-policy"

	t.Run("NetworkPolicies enabled renders registration-operator NP", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "multicluster-engine",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: true},
			},
		}

		templates, errs := RenderChart(cmChart, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		var np *unstructured.Unstructured
		for _, tmpl := range templates {
			if tmpl.GetKind() == "NetworkPolicy" {
				if tmpl.GetName() != npName {
					t.Errorf("unexpected NetworkPolicy name: %s", tmpl.GetName())
					continue
				}
				np = tmpl
			}
		}
		if np == nil {
			t.Fatalf("expected NetworkPolicy %s when networkPolicies.enabled=true", npName)
		}
		if np.GetNamespace() != "multicluster-engine" {
			t.Errorf("NetworkPolicy namespace = %s, want multicluster-engine", np.GetNamespace())
		}
		assertServerFoundationNetworkPolicy(t, np)
	})

	t.Run("NetworkPolicies disabled excludes registration-operator NP", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
			Spec: backplane.MultiClusterEngineSpec{
				TargetNamespace: "multicluster-engine",
				NetworkPolicies: &backplane.NetworkPoliciesConfig{Enabled: false},
			},
		}

		templates, errs := RenderChart(cmChart, mce, testImages, map[string]string{})
		if len(errs) > 0 {
			t.Fatalf("RenderChart failed: %v", errs)
		}

		for _, tmpl := range templates {
			if tmpl.GetKind() == "NetworkPolicy" {
				t.Errorf("NetworkPolicy should not be rendered when networkPolicies.enabled=false: %s", tmpl.GetName())
			}
		}
	})
}

func npPort(proto corev1.Protocol, port int32) networkingv1.NetworkPolicyPort {
	p := port
	protocol := proto
	return networkingv1.NetworkPolicyPort{
		Protocol: &protocol,
		Port:     &intstr.IntOrString{Type: intstr.Int, IntVal: p},
	}
}

func sfDNSEgress() networkingv1.NetworkPolicyEgressRule {
	return networkingv1.NetworkPolicyEgressRule{
		Ports: []networkingv1.NetworkPolicyPort{
			npPort(corev1.ProtocolUDP, 53),
			npPort(corev1.ProtocolTCP, 53),
			npPort(corev1.ProtocolUDP, 5353),
			npPort(corev1.ProtocolTCP, 5353),
		},
	}
}

func sfAPIEgress() networkingv1.NetworkPolicyEgressRule {
	return networkingv1.NetworkPolicyEgressRule{
		Ports: []networkingv1.NetworkPolicyPort{
			npPort(corev1.ProtocolTCP, 443),
			npPort(corev1.ProtocolTCP, 6443),
		},
	}
}

func expectedServerFoundationNetworkPolicySpec(name string) (networkingv1.NetworkPolicySpec, bool) {
	defaultDenyTypes := []networkingv1.PolicyType{
		networkingv1.PolicyTypeIngress,
		networkingv1.PolicyTypeEgress,
	}
	switch name {
	case "managedcluster-import-controller-network-policy":
		return networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
				"app": "managedcluster-import-controller-v2",
			}},
			PolicyTypes: defaultDenyTypes,
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{
					From: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
							"policy-group.network.openshift.io/ingress": "",
						}},
						PodSelector: &metav1.LabelSelector{},
					}},
					Ports: []networkingv1.NetworkPolicyPort{npPort(corev1.ProtocolTCP, 9091)},
				},
				{Ports: []networkingv1.NetworkPolicyPort{npPort(corev1.ProtocolTCP, 8383)}},
			},
			Egress: []networkingv1.NetworkPolicyEgressRule{sfDNSEgress(), sfAPIEgress()},
		}, true
	case "ocm-controller-network-policy":
		return networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
				"control-plane": "ocm-controller",
			}},
			PolicyTypes: defaultDenyTypes,
			Egress:      []networkingv1.NetworkPolicyEgressRule{sfDNSEgress(), sfAPIEgress()},
		}, true
	case "ocm-webhook-network-policy":
		return networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
				"control-plane": "ocm-webhook",
			}},
			PolicyTypes: defaultDenyTypes,
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{Ports: []networkingv1.NetworkPolicyPort{npPort(corev1.ProtocolTCP, 8000)}},
			},
			Egress: []networkingv1.NetworkPolicyEgressRule{sfDNSEgress(), sfAPIEgress()},
		}, true
	case "ocm-proxyserver-network-policy":
		return networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
				"control-plane": "ocm-proxyserver",
			}},
			PolicyTypes: defaultDenyTypes,
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{Ports: []networkingv1.NetworkPolicyPort{npPort(corev1.ProtocolTCP, 6443)}},
			},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				sfDNSEgress(),
				sfAPIEgress(),
				{
					To: []networkingv1.NetworkPolicyPeer{{
						PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
							"component": "cluster-proxy-addon-user",
						}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{npPort(corev1.ProtocolTCP, 9092)},
				},
				{
					Ports: []networkingv1.NetworkPolicyPort{npPort(corev1.ProtocolTCP, 3010)},
				},
			},
		}, true
	case "cluster-manager-network-policy":
		return networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
				"app": "cluster-manager",
			}},
			PolicyTypes: defaultDenyTypes,
			Egress:      []networkingv1.NetworkPolicyEgressRule{sfDNSEgress(), sfAPIEgress()},
		}, true
	default:
		return networkingv1.NetworkPolicySpec{}, false
	}
}

// assertServerFoundationNetworkPolicy checks podSelector, default-deny policyTypes,
// and exact ingress/egress peers/ports. Also rejects allow-all rules and health-probe
// ports that must stay closed (ocm-controller :8000).
func assertServerFoundationNetworkPolicy(t *testing.T, tmpl *unstructured.Unstructured) {
	t.Helper()
	expected, ok := expectedServerFoundationNetworkPolicySpec(tmpl.GetName())
	if !ok {
		t.Errorf("no expected NetworkPolicy spec for %s", tmpl.GetName())
		return
	}

	var np networkingv1.NetworkPolicy
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(tmpl.Object, &np); err != nil {
		t.Fatalf("convert NetworkPolicy %s: %v", tmpl.GetName(), err)
	}

	if !reflect.DeepEqual(np.Spec.PodSelector, expected.PodSelector) {
		t.Errorf("%s podSelector = %#v, want %#v", tmpl.GetName(), np.Spec.PodSelector, expected.PodSelector)
	}
	if !reflect.DeepEqual(np.Spec.PolicyTypes, expected.PolicyTypes) {
		t.Errorf("%s policyTypes = %#v, want %#v", tmpl.GetName(), np.Spec.PolicyTypes, expected.PolicyTypes)
	}
	if !reflect.DeepEqual(np.Spec.Ingress, expected.Ingress) {
		t.Errorf("%s ingress = %#v, want %#v", tmpl.GetName(), np.Spec.Ingress, expected.Ingress)
	}
	if !reflect.DeepEqual(np.Spec.Egress, expected.Egress) {
		t.Errorf("%s egress = %#v, want %#v", tmpl.GetName(), np.Spec.Egress, expected.Egress)
	}

	for i, rule := range np.Spec.Ingress {
		if len(rule.Ports) == 0 {
			t.Errorf("%s ingress[%d] has no ports (overly broad allow-all ingress)", tmpl.GetName(), i)
		}
	}
	for i, rule := range np.Spec.Egress {
		if len(rule.Ports) == 0 {
			t.Errorf("%s egress[%d] has no ports (overly broad allow-all egress)", tmpl.GetName(), i)
		}
	}

	// ocm-controller serves health on :8000; default-deny ingress must not open that port.
	if tmpl.GetName() == "ocm-controller-network-policy" {
		for i, rule := range np.Spec.Ingress {
			for _, p := range rule.Ports {
				if p.Port != nil && p.Port.IntVal == 8000 {
					t.Errorf("%s ingress[%d] exposes health-probe port 8000", tmpl.GetName(), i)
				}
			}
		}
	}
}

func TestRenderChartInvalidPath(t *testing.T) {
	os.Setenv("DIRECTORY_OVERRIDE", "../../")
	defer os.Unsetenv("DIRECTORY_OVERRIDE")

	mce := &backplane.MultiClusterEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
		Spec: backplane.MultiClusterEngineSpec{
			TargetNamespace: "default",
		},
	}

	_, errs := RenderChart("pkg/templates/charts/toggle/nonexistent", mce, map[string]string{}, map[string]string{})
	if len(errs) == 0 {
		t.Error("expected error for invalid chart path")
	}
}

// TestRenderChartNilOverrideMaps is a regression test: nil images/templates maps must not
// break rendering for any chart whose templates dot-access .Values.global.imageOverrides or
// .Values.global.templateOverrides. A nil map marshals to JSON `null`, which (unlike an
// absent key) is not backfilled by the chart's own values.yaml default during
// CoalesceValues, so a chart referencing either key -- via `index`, dot-notation, or `hasKey`
// -- fails to render with "map has no entry for key ...". injectValuesOverrides defaults
// both to an empty map to avoid this regardless of which pattern a chart's templates use.
func TestRenderChartNilOverrideMaps(t *testing.T) {
	os.Setenv("DIRECTORY_OVERRIDE", "../../")
	defer os.Unsetenv("DIRECTORY_OVERRIDE")

	mce := &backplane.MultiClusterEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mce"},
		Spec: backplane.MultiClusterEngineSpec{
			TargetNamespace: "default",
		},
	}

	tests := []struct {
		name     string
		images   map[string]string
		template map[string]string
	}{
		{name: "nil images and templates", images: nil, template: nil},
		{name: "nil images only", images: nil, template: map[string]string{}},
		{name: "nil templates only", images: map[string]string{}, template: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, errs := RenderChart("pkg/templates/charts/toggle/cert-manager-addon", mce, tt.images, tt.template)
			if len(errs) > 0 {
				t.Errorf("expected no render errors, got: %v", errs)
			}
		})
	}
}

func TestParseProbeConfigFromAnnotations(t *testing.T) {
	t.Run("No annotations returns nil", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-mce",
			},
		}

		result := parseProbeConfigFromAnnotations(mce)
		if result != nil {
			t.Error("Expected nil when no annotations present")
		}
	})

	t.Run("All three annotations are parsed correctly", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-mce",
				Annotations: map[string]string{
					utils.AnnotationProbeTimeoutSeconds:   "10",
					utils.AnnotationProbeFailureThreshold: "5",
					utils.AnnotationProbeSuccessThreshold: "2",
				},
			},
		}

		result := parseProbeConfigFromAnnotations(mce)
		if result == nil {
			t.Fatal("Expected ProbeConfig, got nil")
		}

		if result.TimeoutSeconds == nil || *result.TimeoutSeconds != 10 {
			t.Errorf("Expected TimeoutSeconds=10, got %v", result.TimeoutSeconds)
		}
		if result.FailureThreshold == nil || *result.FailureThreshold != 5 {
			t.Errorf("Expected FailureThreshold=5, got %v", result.FailureThreshold)
		}
		if result.SuccessThreshold == nil || *result.SuccessThreshold != 2 {
			t.Errorf("Expected SuccessThreshold=2, got %v", result.SuccessThreshold)
		}
	})

	t.Run("Partial annotations are parsed correctly", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-mce",
				Annotations: map[string]string{
					utils.AnnotationProbeTimeoutSeconds: "15",
				},
			},
		}

		result := parseProbeConfigFromAnnotations(mce)
		if result == nil {
			t.Fatal("Expected ProbeConfig, got nil")
		}

		if result.TimeoutSeconds == nil || *result.TimeoutSeconds != 15 {
			t.Errorf("Expected TimeoutSeconds=15, got %v", result.TimeoutSeconds)
		}
		if result.FailureThreshold != nil {
			t.Errorf("Expected FailureThreshold=nil, got %v", *result.FailureThreshold)
		}
		if result.SuccessThreshold != nil {
			t.Errorf("Expected SuccessThreshold=nil, got %v", *result.SuccessThreshold)
		}
	})

	t.Run("Invalid values are ignored", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-mce",
				Annotations: map[string]string{
					utils.AnnotationProbeTimeoutSeconds:   "not-a-number",
					utils.AnnotationProbeFailureThreshold: "10",
				},
			},
		}

		result := parseProbeConfigFromAnnotations(mce)
		if result == nil {
			t.Fatal("Expected ProbeConfig, got nil")
		}

		if result.TimeoutSeconds != nil {
			t.Errorf("Expected TimeoutSeconds=nil (invalid value), got %v", *result.TimeoutSeconds)
		}
		if result.FailureThreshold == nil || *result.FailureThreshold != 10 {
			t.Errorf("Expected FailureThreshold=10, got %v", result.FailureThreshold)
		}
	})

	t.Run("Zero and negative values are ignored", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-mce",
				Annotations: map[string]string{
					utils.AnnotationProbeTimeoutSeconds:   "0",
					utils.AnnotationProbeFailureThreshold: "-5",
					utils.AnnotationProbeSuccessThreshold: "3",
				},
			},
		}

		result := parseProbeConfigFromAnnotations(mce)
		if result == nil {
			t.Fatal("Expected ProbeConfig, got nil")
		}

		if result.TimeoutSeconds != nil {
			t.Errorf("Expected TimeoutSeconds=nil (zero value), got %v", *result.TimeoutSeconds)
		}
		if result.FailureThreshold != nil {
			t.Errorf("Expected FailureThreshold=nil (negative value), got %v", *result.FailureThreshold)
		}
		if result.SuccessThreshold == nil || *result.SuccessThreshold != 3 {
			t.Errorf("Expected SuccessThreshold=3, got %v", result.SuccessThreshold)
		}
	})

	t.Run("Other annotations don't interfere", func(t *testing.T) {
		mce := &backplane.MultiClusterEngine{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-mce",
				Annotations: map[string]string{
					"installer.multicluster.openshift.io/pause": "true",
					utils.AnnotationProbeTimeoutSeconds:         "20",
					"some-other-annotation":                     "value",
				},
			},
		}

		result := parseProbeConfigFromAnnotations(mce)
		if result == nil {
			t.Fatal("Expected ProbeConfig, got nil")
		}

		if result.TimeoutSeconds == nil || *result.TimeoutSeconds != 20 {
			t.Errorf("Expected TimeoutSeconds=20, got %v", result.TimeoutSeconds)
		}
	})
}

func TestEnsureTLSProfileConfigMaps(t *testing.T) {
	os.Setenv("UNIT_TEST", "true")
	defer os.Unsetenv("UNIT_TEST")

	tests := []struct {
		name       string
		namespaces []string
		wantErr    bool
	}{
		{
			name:       "single namespace",
			namespaces: []string{"test-namespace"},
			wantErr:    false,
		},
		{
			name:       "multiple namespaces",
			namespaces: []string{"namespace1", "namespace2", "namespace3"},
			wantErr:    false,
		},
		{
			name:       "empty namespace list",
			namespaces: []string{},
			wantErr:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set up scheme
			s := runtime.NewScheme()
			_ = scheme.AddToScheme(s)
			_ = backplane.AddToScheme(s)

			// Create test MCE object
			mce := &backplane.MultiClusterEngine{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-mce",
					UID:  "test-uid-12345",
				},
				Spec: backplane.MultiClusterEngineSpec{
					TargetNamespace: "multicluster-engine",
				},
			}

			// Create namespaces
			var initObjs []client.Object
			initObjs = append(initObjs, mce)
			for _, ns := range tt.namespaces {
				initObjs = append(initObjs, &corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: ns,
					},
				})
			}

			// Create fake client
			fakeClient := fake.NewClientBuilder().
				WithScheme(s).
				WithObjects(initObjs...).
				Build()

			ctx := context.Background()

			// Call function under test
			err := EnsureTLSProfileConfigMaps(ctx, fakeClient, mce, tt.namespaces, s)

			// Check error
			if (err != nil) != tt.wantErr {
				t.Errorf("EnsureTLSProfileConfigMaps() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if err != nil {
				return
			}

			// Verify ConfigMaps were created in each namespace
			for _, ns := range tt.namespaces {
				cm := &corev1.ConfigMap{}
				err := fakeClient.Get(ctx, types.NamespacedName{
					Name:      "ocm-tls-profile",
					Namespace: ns,
				}, cm)

				if err != nil {
					t.Errorf("Failed to get ConfigMap in namespace %s: %v", ns, err)
					continue
				}

				// Verify ConfigMap data
				if cm.Data == nil {
					t.Errorf("ConfigMap in namespace %s has nil data", ns)
					continue
				}

				minVersion, ok := cm.Data["minTLSVersion"]
				if !ok {
					t.Errorf("ConfigMap in namespace %s missing minTLSVersion key", ns)
				}
				if minVersion == "" {
					t.Errorf("ConfigMap in namespace %s has empty minTLSVersion", ns)
				}

				ciphers, ok := cm.Data["cipherSuites"]
				if !ok {
					t.Errorf("ConfigMap in namespace %s missing cipherSuites key", ns)
				}
				// In unit test mode, we use Intermediate profile which has ciphers
				if ciphers == "" {
					t.Errorf("ConfigMap in namespace %s has empty cipherSuites", ns)
				}

				groups, ok := cm.Data["groups"]
				if !ok {
					t.Errorf("ConfigMap in namespace %s missing groups key", ns)
				}
				if groups != "" {
					t.Errorf("ConfigMap in namespace %s groups = %q, want empty Go-default value", ns, groups)
				}

				// Verify cipherSuites is comma-separated
				cipherList := strings.Split(ciphers, ",")
				if len(cipherList) == 0 {
					t.Errorf("ConfigMap in namespace %s has no cipher suites", ns)
				}

				// Verify owner reference is set
				if len(cm.OwnerReferences) == 0 {
					t.Errorf("ConfigMap in namespace %s has no owner references", ns)
					continue
				}

				ownerRef := cm.OwnerReferences[0]
				if ownerRef.Kind != "MultiClusterEngine" {
					t.Errorf("ConfigMap in namespace %s owner reference kind = %s, want MultiClusterEngine", ns, ownerRef.Kind)
				}
				if ownerRef.Name != mce.Name {
					t.Errorf("ConfigMap in namespace %s owner reference name = %s, want %s", ns, ownerRef.Name, mce.Name)
				}
				if !*ownerRef.Controller {
					t.Errorf("ConfigMap in namespace %s owner reference controller = false, want true", ns)
				}
			}
		})
	}
}

func TestBuildTLSProfileConfigMapData(t *testing.T) {
	tests := []struct {
		name       string
		profile    *configv1.TLSProfileSpec
		wantGroups string
	}{
		{
			name:       "predefined profile groups are serialized as IANA names",
			profile:    configv1.TLSProfiles[configv1.TLSProfileIntermediateType],
			wantGroups: "X25519MLKEM768,X25519,secp256r1,secp384r1",
		},
		{
			name: "custom groups preserve configured order",
			profile: &configv1.TLSProfileSpec{
				MinTLSVersion: configv1.VersionTLS12,
				Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
				Groups: []configv1.TLSGroup{
					configv1.TLSGroupSecP384r1,
					configv1.TLSGroupX25519,
				},
			},
			wantGroups: "secp384r1,X25519",
		},
		{
			name: "omitted custom groups are represented by an empty key value",
			profile: &configv1.TLSProfileSpec{
				MinTLSVersion: configv1.VersionTLS12,
				Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
			},
			wantGroups: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := buildTLSProfileConfigMapData(tt.profile)
			if err != nil {
				t.Fatalf("buildTLSProfileConfigMapData() error = %v", err)
			}
			groups, ok := data["groups"]
			if !ok {
				t.Fatal("ConfigMap data is missing groups key")
			}
			if groups != tt.wantGroups {
				t.Errorf("groups = %q, want %q", groups, tt.wantGroups)
			}
		})
	}
}

func TestEnsureTLSProfileConfigMapsUpdatesGroups(t *testing.T) {
	t.Setenv("UNIT_TEST", "true")
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("failed to add Kubernetes scheme: %v", err)
	}
	if err := backplane.AddToScheme(s); err != nil {
		t.Fatalf("failed to add backplane scheme: %v", err)
	}

	mce := &backplane.MultiClusterEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mce", UID: "test-uid-12345"},
		Spec:       backplane.MultiClusterEngineSpec{TargetNamespace: "multicluster-engine"},
	}
	existingConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "ocm-tls-profile", Namespace: "multicluster-engine"},
		Data: map[string]string{
			"minTLSVersion": "VersionTLS12",
			"cipherSuites":  "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
			"groups":        "X25519,secp256r1",
		},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(
		mce,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "multicluster-engine"}},
		existingConfigMap,
	).Build()

	if err := EnsureTLSProfileConfigMaps(context.Background(), cl, mce, []string{"multicluster-engine"}, s); err != nil {
		t.Fatalf("EnsureTLSProfileConfigMaps() error = %v", err)
	}

	updated := &corev1.ConfigMap{}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "ocm-tls-profile", Namespace: "multicluster-engine"}, updated); err != nil {
		t.Fatalf("failed to get updated ConfigMap: %v", err)
	}
	if groups, ok := updated.Data["groups"]; !ok || groups != "" {
		t.Errorf("groups = %q (present %t), want an empty value for Go defaults", groups, ok)
	}
}

func TestEnsureTLSProfileConfigMapsUsesEnabledProfileGroups(t *testing.T) {
	t.Setenv("UNIT_TEST", "false")
	originalDeployOnOCP := utils.DeployOnOCP()
	utils.SetDeployOnOCP(true)
	t.Cleanup(func() { utils.SetDeployOnOCP(originalDeployOnOCP) })

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("failed to add Kubernetes scheme: %v", err)
	}
	if err := configv1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add OpenShift config scheme: %v", err)
	}
	if err := backplane.AddToScheme(s); err != nil {
		t.Fatalf("failed to add backplane scheme: %v", err)
	}

	profileGroups := []configv1.TLSGroup{
		configv1.TLSGroupX25519MLKEM768,
		configv1.TLSGroupX25519,
		configv1.TLSGroupSecP256r1,
	}
	mce := &backplane.MultiClusterEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mce", UID: "test-uid-12345"},
		Spec:       backplane.MultiClusterEngineSpec{TargetNamespace: "multicluster-engine"},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(
		mce,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "multicluster-engine"}},
		&configv1.APIServer{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Spec: configv1.APIServerSpec{TLSSecurityProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
					MinTLSVersion: configv1.VersionTLS12,
					Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
					Groups:        profileGroups,
				}},
			}},
		},
		&configv1.ClusterVersion{
			ObjectMeta: metav1.ObjectMeta{Name: "version"},
			Status: configv1.ClusterVersionStatus{
				History: []configv1.UpdateHistory{{Version: "4.20.1"}},
			},
		},
		&configv1.FeatureGate{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Status: configv1.FeatureGateStatus{
				FeatureGates: []configv1.FeatureGateDetails{{
					Version: "4.20.1",
					Enabled: []configv1.FeatureGateAttributes{{Name: "TLSGroupPreferences"}},
				}},
			},
		},
	).Build()

	if err := EnsureTLSProfileConfigMaps(context.Background(), cl, mce, []string{"multicluster-engine"}, s); err != nil {
		t.Fatalf("EnsureTLSProfileConfigMaps() error = %v", err)
	}

	configMap := &corev1.ConfigMap{}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "ocm-tls-profile", Namespace: "multicluster-engine"}, configMap); err != nil {
		t.Fatalf("failed to get profile ConfigMap: %v", err)
	}
	wantGroups := "X25519MLKEM768,X25519,secp256r1"
	if got := configMap.Data["groups"]; got != wantGroups {
		t.Errorf("groups = %q, want original IANA profile groups %q", got, wantGroups)
	}
}

func TestEnsureTLSProfileConfigMapsProfileFailureUsesGoDefaults(t *testing.T) {
	t.Setenv("UNIT_TEST", "false")
	originalDeployOnOCP := utils.DeployOnOCP()
	utils.SetDeployOnOCP(true)
	t.Cleanup(func() { utils.SetDeployOnOCP(originalDeployOnOCP) })

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("failed to add Kubernetes scheme: %v", err)
	}
	if err := configv1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add OpenShift config scheme: %v", err)
	}
	if err := backplane.AddToScheme(s); err != nil {
		t.Fatalf("failed to add backplane scheme: %v", err)
	}

	mce := &backplane.MultiClusterEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mce", UID: "test-uid-12345"},
		Spec:       backplane.MultiClusterEngineSpec{TargetNamespace: "multicluster-engine"},
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(
		mce,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "multicluster-engine"}},
	).Build()

	if err := EnsureTLSProfileConfigMaps(context.Background(), cl, mce, []string{"multicluster-engine"}, s); err == nil {
		t.Fatal("EnsureTLSProfileConfigMaps() error = nil, want a retryable profile read error")
	}

	configMap := &corev1.ConfigMap{}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "ocm-tls-profile", Namespace: "multicluster-engine"}, configMap); err != nil {
		t.Fatalf("failed to get fallback ConfigMap: %v", err)
	}
	if groups, ok := configMap.Data["groups"]; !ok || groups != "" {
		t.Errorf("groups = %q (present %t), want an empty value for Go defaults", groups, ok)
	}
	if configMap.Data["minTLSVersion"] != string(configv1.VersionTLS12) {
		t.Errorf("minTLSVersion = %q, want TLS 1.2 fallback", configMap.Data["minTLSVersion"])
	}
	if configMap.Data["cipherSuites"] == "" {
		t.Error("fallback cipherSuites is empty")
	}
	if strings.Contains(configMap.Data["cipherSuites"], "TLS_DHE_RSA") {
		t.Errorf("fallback cipherSuites includes prohibited DHE suites: %q", configMap.Data["cipherSuites"])
	}
}

func TestEnsureTLSProfileConfigMapsPreservesExistingDataOnProfileFailure(t *testing.T) {
	t.Setenv("UNIT_TEST", "false")
	originalDeployOnOCP := utils.DeployOnOCP()
	utils.SetDeployOnOCP(true)
	t.Cleanup(func() { utils.SetDeployOnOCP(originalDeployOnOCP) })

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("failed to add Kubernetes scheme: %v", err)
	}
	if err := configv1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add OpenShift config scheme: %v", err)
	}
	if err := backplane.AddToScheme(s); err != nil {
		t.Fatalf("failed to add backplane scheme: %v", err)
	}

	mce := &backplane.MultiClusterEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mce", UID: "test-uid-12345"},
		Spec:       backplane.MultiClusterEngineSpec{TargetNamespace: "multicluster-engine"},
	}
	wantData := map[string]string{
		"minTLSVersion": "VersionTLS13",
		"cipherSuites":  "TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384",
		"groups":        "secp384r1",
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "ocm-tls-profile", Namespace: "multicluster-engine"},
		Data:       map[string]string{},
	}
	for key, value := range wantData {
		configMap.Data[key] = value
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithObjects(
		mce,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "multicluster-engine"}},
		configMap,
	).Build()

	if err := EnsureTLSProfileConfigMaps(context.Background(), cl, mce, []string{"multicluster-engine"}, s); err == nil {
		t.Fatal("EnsureTLSProfileConfigMaps() error = nil, want a retryable profile read error")
	}

	got := &corev1.ConfigMap{}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "ocm-tls-profile", Namespace: "multicluster-engine"}, got); err != nil {
		t.Fatalf("failed to get preserved ConfigMap: %v", err)
	}
	if !reflect.DeepEqual(got.Data, wantData) {
		t.Errorf("ConfigMap data = %#v, want unchanged data %#v", got.Data, wantData)
	}
}

func TestEnsureTLSProfileConfigMapsPreservesExistingDataOnFeatureGateReadFailure(t *testing.T) {
	t.Setenv("UNIT_TEST", "false")
	originalDeployOnOCP := utils.DeployOnOCP()
	utils.SetDeployOnOCP(true)
	t.Cleanup(func() { utils.SetDeployOnOCP(originalDeployOnOCP) })

	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatalf("failed to add Kubernetes scheme: %v", err)
	}
	if err := configv1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add OpenShift config scheme: %v", err)
	}
	if err := backplane.AddToScheme(s); err != nil {
		t.Fatalf("failed to add backplane scheme: %v", err)
	}

	mce := &backplane.MultiClusterEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "test-mce", UID: "test-uid-12345"},
		Spec:       backplane.MultiClusterEngineSpec{TargetNamespace: "multicluster-engine"},
	}
	wantData := map[string]string{
		"minTLSVersion": "VersionTLS13",
		"cipherSuites":  "TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384",
		"groups":        "secp384r1",
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "ocm-tls-profile", Namespace: "multicluster-engine"},
		Data:       map[string]string{},
	}
	for key, value := range wantData {
		configMap.Data[key] = value
	}
	fakeClient := fake.NewClientBuilder().WithScheme(s).WithObjects(
		mce,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "multicluster-engine"}},
		&configv1.APIServer{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Spec: configv1.APIServerSpec{TLSSecurityProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
					MinTLSVersion: configv1.VersionTLS13,
					Ciphers:       []string{"ECDHE-ECDSA-AES256-GCM-SHA384"},
					Groups:        []configv1.TLSGroup{configv1.TLSGroupSecP384r1},
				}},
			}},
		},
		&configv1.ClusterVersion{
			ObjectMeta: metav1.ObjectMeta{Name: "version"},
			Status: configv1.ClusterVersionStatus{
				History: []configv1.UpdateHistory{{Version: "4.20.1"}},
			},
		},
		configMap,
	).Build()
	cl := featureGateReadErrorClient{Client: fakeClient}

	if err := EnsureTLSProfileConfigMaps(context.Background(), cl, mce, []string{"multicluster-engine"}, s); err == nil {
		t.Fatal("EnsureTLSProfileConfigMaps() error = nil, want a retryable feature gate read error")
	}

	got := &corev1.ConfigMap{}
	if err := fakeClient.Get(context.Background(), types.NamespacedName{Name: "ocm-tls-profile", Namespace: "multicluster-engine"}, got); err != nil {
		t.Fatalf("failed to get preserved ConfigMap: %v", err)
	}
	if !reflect.DeepEqual(got.Data, wantData) {
		t.Errorf("ConfigMap data = %#v, want unchanged data %#v", got.Data, wantData)
	}
}

type featureGateReadErrorClient struct {
	client.Client
}

func (c featureGateReadErrorClient) Get(
	ctx context.Context,
	key types.NamespacedName,
	obj client.Object,
	opts ...client.GetOption,
) error {
	if _, ok := obj.(*configv1.FeatureGate); ok {
		return fmt.Errorf("temporary FeatureGate read failure")
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
