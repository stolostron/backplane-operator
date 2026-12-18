// Copyright Contributors to the Open Cluster Management project

package utils

import (
	"context"
	"crypto/tls"
	"fmt"
	"os"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	backplanev1 "github.com/stolostron/backplane-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	controllerfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func Test_utils(t *testing.T) {
	setDeployOnOCPForTest(t, true)
	t.Setenv("ACM_HUB_OCP_VERSION", "4.15.0")
	m := &backplanev1.MultiClusterEngine{}
	yes := SetDefaultComponents(m)
	if !yes {
		t.Error("Setting default did not work")
	}
	if !m.Enabled(backplanev1.ClusterAPI) ||
		!m.Enabled(backplanev1.ClusterAPIProviderOA) ||
		m.Enabled(backplanev1.ClusterAPIProviderKubeVirtPreview) ||
		!m.Enabled(backplanev1.AssistedService) {
		t.Error("CAPOA dependencies are not enabled and CAPK is not disabled by default")
	}

	os.Setenv("NO_PROXY", "test")
	yes = ProxyEnvVarsAreSet()
	if !yes {
		t.Error("Unexpected proxy failure")
	}
	os.Unsetenv("NO_PROXY")
	yes = ProxyEnvVarsAreSet()
	if yes {
		t.Error("Unexpected proxy success")
	}

	var sample backplanev1.AvailabilityType
	sample = backplanev1.HAHigh

	yes = AvailabilityConfigIsValid(sample)
	if !yes {
		t.Error("Unexpected availabilitty config failure")
	}

	sample = "test"
	yes = AvailabilityConfigIsValid(sample)
	if yes {
		t.Error("Unexpected availabilitty config successs")
	}

	stringList := []string{"test1", "test2"}
	stringRemoveList := []string{"test2"}

	yes = Contains(stringList, "test1")
	if !yes {
		t.Error("Contains did not work")
	}
	attemptedRemove := Remove(stringList, "test1")
	if len(attemptedRemove) != len(stringRemoveList) {
		t.Error("Removes did not work")
	}
}

func TestSetDefaultComponentsRespectsDisabledDependencies(t *testing.T) {
	setDeployOnOCPForTest(t, true)
	t.Setenv("ACM_HUB_OCP_VERSION", "4.15.0")
	tests := []struct {
		name        string
		annotations map[string]string
		components  []backplanev1.ComponentConfig
		check       func(m *backplanev1.MultiClusterEngine) error
	}{
		{
			name: "CAPI disabled disables KubeVirt and CAPOA providers",
			components: []backplanev1.ComponentConfig{
				{Name: backplanev1.ClusterAPI, Enabled: false},
			},
			check: func(m *backplanev1.MultiClusterEngine) error {
				if m.Enabled(backplanev1.ClusterAPIProviderKubeVirtPreview) {
					return fmt.Errorf("ClusterAPIProviderKubeVirtPreview should default to disabled")
				}
				if m.Enabled(backplanev1.ClusterAPIProviderOA) {
					return fmt.Errorf("ClusterAPIProviderOA should default to disabled")
				}
				return nil
			},
		},
		{
			name: "Assisted Service disabled disables CAPOA provider",
			components: []backplanev1.ComponentConfig{
				{Name: backplanev1.ClusterAPI, Enabled: true},
				{Name: backplanev1.AssistedService, Enabled: false},
			},
			check: func(m *backplanev1.MultiClusterEngine) error {
				if m.Enabled(backplanev1.ClusterAPIProviderOA) {
					return fmt.Errorf("ClusterAPIProviderOA should default to disabled")
				}
				return nil
			},
		},
		{
			name: "Hosted mode disables cluster-scoped providers",
			annotations: map[string]string{
				"deploymentmode": string(backplanev1.ModeHosted),
			},
			check: func(m *backplanev1.MultiClusterEngine) error {
				if m.Enabled(backplanev1.ClusterAPI) {
					return fmt.Errorf("ClusterAPI should default to disabled in hosted mode")
				}
				if m.Enabled(backplanev1.ClusterAPIProviderKubeVirtPreview) {
					return fmt.Errorf("ClusterAPIProviderKubeVirtPreview should default to disabled in hosted mode")
				}
				if m.Enabled(backplanev1.ClusterAPIProviderOA) {
					return fmt.Errorf("ClusterAPIProviderOA should default to disabled in hosted mode")
				}
				return nil
			},
		},
		{
			name: "Disabled Cluster API preview disables stable dependencies",
			components: []backplanev1.ComponentConfig{
				{Name: backplanev1.ClusterAPIPreview, Enabled: false},
			},
			check: func(m *backplanev1.MultiClusterEngine) error {
				if !m.ComponentPresent(backplanev1.ClusterAPI) {
					return fmt.Errorf("ClusterAPI should transfer the preview preference")
				}
				if m.Enabled(backplanev1.ClusterAPI) ||
					m.Enabled(backplanev1.ClusterAPIProviderKubeVirtPreview) ||
					m.Enabled(backplanev1.ClusterAPIProviderOA) {
					return fmt.Errorf("ClusterAPI and its providers should honor a disabled preview component")
				}
				return nil
			},
		},
		{
			name: "Disabled KubeVirt preview remains disabled",
			components: []backplanev1.ComponentConfig{
				{Name: backplanev1.ClusterAPIProviderKubeVirtPreview, Enabled: false},
			},
			check: func(m *backplanev1.MultiClusterEngine) error {
				if m.Enabled(backplanev1.ClusterAPIProviderKubeVirtPreview) {
					return fmt.Errorf("ClusterAPIProviderKubeVirtPreview should remain disabled")
				}
				return nil
			},
		},
		{
			name: "Enabled KubeVirt preview remains enabled",
			components: []backplanev1.ComponentConfig{
				{Name: backplanev1.ClusterAPIProviderKubeVirtPreview, Enabled: true},
			},
			check: func(m *backplanev1.MultiClusterEngine) error {
				if !m.Enabled(backplanev1.ClusterAPIProviderKubeVirtPreview) {
					return fmt.Errorf("ClusterAPIProviderKubeVirtPreview should remain enabled")
				}
				return nil
			},
		},
		{
			name: "Disabled CAPOA preview disables stable provider",
			components: []backplanev1.ComponentConfig{
				{Name: backplanev1.ClusterAPIProviderOAPreview, Enabled: false},
			},
			check: func(m *backplanev1.MultiClusterEngine) error {
				if !m.ComponentPresent(backplanev1.ClusterAPIProviderOA) {
					return fmt.Errorf("ClusterAPIProviderOA should transfer the preview preference")
				}
				if m.Enabled(backplanev1.ClusterAPIProviderOA) {
					return fmt.Errorf("ClusterAPIProviderOA should honor a disabled preview component")
				}
				return nil
			},
		},
		{
			name: "Enabled CAPOA preview enables stable provider",
			components: []backplanev1.ComponentConfig{
				{Name: backplanev1.ClusterAPIProviderOAPreview, Enabled: true},
			},
			check: func(m *backplanev1.MultiClusterEngine) error {
				if !m.Enabled(backplanev1.ClusterAPIProviderOA) {
					return fmt.Errorf("ClusterAPIProviderOA should honor an enabled preview component")
				}
				return nil
			},
		},
		{
			name: "Enabled CAPOA preview respects disabled dependencies",
			components: []backplanev1.ComponentConfig{
				{Name: backplanev1.ClusterAPIProviderOAPreview, Enabled: true},
				{Name: backplanev1.ClusterAPI, Enabled: false},
			},
			check: func(m *backplanev1.MultiClusterEngine) error {
				if m.Enabled(backplanev1.ClusterAPIProviderOA) {
					return fmt.Errorf("ClusterAPIProviderOA should respect a disabled dependency")
				}
				return nil
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := &backplanev1.MultiClusterEngine{
				ObjectMeta: metav1.ObjectMeta{Annotations: test.annotations},
				Spec: backplanev1.MultiClusterEngineSpec{
					Overrides: &backplanev1.Overrides{Components: test.components},
				},
			}
			SetDefaultComponents(m)
			if err := test.check(m); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestShouldEnablePreviewStable(t *testing.T) {
	setDeployOnOCPForTest(t, true)
	tests := []struct {
		name        string
		ocpVersion  string
		annotations map[string]string
		components  []backplanev1.ComponentConfig
		stable      string
		want        bool
	}{
		{
			name:       "standalone Cluster API can transfer",
			ocpVersion: "4.15.0",
			stable:     backplanev1.ClusterAPI,
			want:       true,
		},
		{
			name: "hosted Cluster API cannot transfer",
			annotations: map[string]string{
				"deploymentmode": string(backplanev1.ModeHosted),
			},
			stable: backplanev1.ClusterAPI,
			want:   false,
		},
		{
			name: "CAPOA with disabled dependency cannot transfer",
			components: []backplanev1.ComponentConfig{
				{Name: backplanev1.ClusterAPI, Enabled: false},
			},
			stable: backplanev1.ClusterAPIProviderOA,
			want:   false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("ACM_HUB_OCP_VERSION", test.ocpVersion)
			m := &backplanev1.MultiClusterEngine{
				ObjectMeta: metav1.ObjectMeta{Annotations: test.annotations},
				Spec: backplanev1.MultiClusterEngineSpec{
					Overrides: &backplanev1.Overrides{Components: test.components},
				},
			}
			if got := ShouldEnablePreviewStable(m, test.stable); got != test.want {
				t.Fatalf("ShouldEnablePreviewStable(%s) = %t, want %t", test.stable, got, test.want)
			}
		})
	}
}

func setDeployOnOCPForTest(t *testing.T, value bool) {
	t.Helper()
	original := GlobalDeployOnOCP
	SetDeployOnOCP(value)
	t.Cleanup(func() { SetDeployOnOCP(original) })
}

func TestGetHubType(t *testing.T) {
	tests := []struct {
		name string
		env  string
		mce  *backplanev1.MultiClusterEngine
		want string
	}{
		{
			name: "mce",
			env:  "multicluster-engine",
			mce: &backplanev1.MultiClusterEngine{
				ObjectMeta: metav1.ObjectMeta{
					Name: "mce",
				},
			},
			want: "mce",
		},
		{
			name: "acm",
			env:  "multicluster-engine",
			mce: &backplanev1.MultiClusterEngine{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "mce",
					Labels: map[string]string{"multiclusterhubs.operator.open-cluster-management.io/managed-by": "true"},
				},
			},
			want: "acm",
		},
		{
			name: "stolostron-engine",
			env:  "stolostron-engine",
			mce: &backplanev1.MultiClusterEngine{
				ObjectMeta: metav1.ObjectMeta{
					Name: "mce",
				},
			},
			want: "stolostron-engine",
		},
		{
			name: "stolostron",
			env:  "stolostron-engine",
			mce: &backplanev1.MultiClusterEngine{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "mce",
					Labels: map[string]string{"multiclusterhubs.operator.open-cluster-management.io/managed-by": "true"},
				},
			},
			want: "stolostron",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OPERATOR_PACKAGE", tt.env)
			if got := GetHubType(tt.mce); got != tt.want {
				t.Errorf("GetHubType() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_GetTestImages(t *testing.T) {
	tests := []struct {
		name string
		want int
	}{
		{
			name: "should return correct number of test images",
			want: 88,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			images := GetTestImages()
			got := len(images)

			if got != tt.want {
				t.Errorf("GetTestImages() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_DefaultReplicaCount(t *testing.T) {
	tests := []struct {
		name string
		mce  *backplanev1.MultiClusterEngine
		want int
	}{
		{
			name: "should get default replica count for HABasic",
			mce: &backplanev1.MultiClusterEngine{
				ObjectMeta: metav1.ObjectMeta{
					Name: "engine",
				},
				Spec: backplanev1.MultiClusterEngineSpec{
					AvailabilityConfig: backplanev1.HABasic,
				},
			},
			want: 1,
		},
		{
			name: "should get default replica count for HAHigh",
			mce: &backplanev1.MultiClusterEngine{
				ObjectMeta: metav1.ObjectMeta{
					Name: "engine",
				},
				Spec: backplanev1.MultiClusterEngineSpec{
					AvailabilityConfig: backplanev1.HAHigh,
				},
			},
			want: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DefaultReplicaCount(tt.mce); got != tt.want {
				t.Errorf("DefaultReplicaCount(tt.mce) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsEUSUpgrading(t *testing.T) {
	tests := []struct {
		name           string
		currentVersion string
		desiredVersion string
		want           bool
	}{
		{
			name:           "EUS upgrade - Y values differ by 2",
			currentVersion: "1.2.3",
			desiredVersion: "1.4.5",
			want:           true,
		},
		{
			name:           "Non-EUS upgrade - Y values differ by 1",
			currentVersion: "1.2.3",
			desiredVersion: "1.3.4",
			want:           false,
		},
		{
			name:           "Non-EUS upgrade - Y values differ by 3",
			currentVersion: "1.2.3",
			desiredVersion: "1.5.4",
			want:           false,
		},
		{
			name:           "Same version",
			currentVersion: "1.2.3",
			desiredVersion: "1.2.3",
			want:           false,
		},
		{
			name:           "Downgrade - Y values differ by -2",
			currentVersion: "1.4.3",
			desiredVersion: "1.2.5",
			want:           false,
		},
		{
			name:           "Current version is blank",
			currentVersion: "",
			desiredVersion: "1.4.5",
			want:           false,
		},
		{
			name:           "Non-numeric Y version in current",
			currentVersion: "1.x.3",
			desiredVersion: "1.4.5",
			want:           false,
		},
		{
			name:           "Non-numeric Y version in desired",
			currentVersion: "1.2.3",
			desiredVersion: "1.y.5",
			want:           false,
		},
		{
			name:           "Different X versions",
			currentVersion: "1.2.3",
			desiredVersion: "2.4.5",
			want:           true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mce := &backplanev1.MultiClusterEngine{
				Status: backplanev1.MultiClusterEngineStatus{
					CurrentVersion: tt.currentVersion,
					DesiredVersion: tt.desiredVersion,
				},
			}
			if got := IsEUSUpgrading(mce); got != tt.want {
				t.Errorf("IsEUSUpgrading() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestComponentCRDDirectories(t *testing.T) {
	tests := []struct {
		name         string
		component    string
		expectedDirs []string
		description  string
	}{
		// CAPI components with platform variants - should return both OCP and K8s
		{
			name:      "ClusterAPI returns both variants",
			component: backplanev1.ClusterAPI,
			expectedDirs: []string{
				backplanev1.ClusterAPICRDDir,
				backplanev1.ClusterAPIK8SCRDDir,
			},
			description: "ClusterAPI should return both OCP and K8s CRD directories",
		},
		{
			name:      "ClusterAPIPreview returns both variants",
			component: backplanev1.ClusterAPIPreview,
			expectedDirs: []string{
				backplanev1.ClusterAPICRDDir,
				backplanev1.ClusterAPIK8SCRDDir,
			},
			description: "ClusterAPIPreview should return both OCP and K8s CRD directories",
		},
		{
			name:      "ClusterAPIProviderMetal returns both variants",
			component: backplanev1.ClusterAPIProviderMetal,
			expectedDirs: []string{
				backplanev1.ClusterAPIProviderMetalCRDDir,
				backplanev1.ClusterAPIProviderMetalK8SCRDDir,
			},
			description: "ClusterAPIProviderMetal should return both OCP and K8s CRD directories",
		},
		{
			name:      "ClusterAPIProviderMetalPreview returns both variants",
			component: backplanev1.ClusterAPIProviderMetalPreview,
			expectedDirs: []string{
				backplanev1.ClusterAPIProviderMetalCRDDir,
				backplanev1.ClusterAPIProviderMetalK8SCRDDir,
			},
			description: "ClusterAPIProviderMetalPreview should return both OCP and K8s CRD directories",
		},
		{
			name:      "ClusterAPIProviderOA returns both variants",
			component: backplanev1.ClusterAPIProviderOA,
			expectedDirs: []string{
				backplanev1.ClusterAPIProviderOACRDDir,
				backplanev1.ClusterAPIProviderOAK8SCRDDir,
			},
			description: "ClusterAPIProviderOA should return both OCP and K8s CRD directories",
		},
		{
			name:      "ClusterAPIProviderOAPreview returns both variants",
			component: backplanev1.ClusterAPIProviderOAPreview,
			expectedDirs: []string{
				backplanev1.ClusterAPIProviderOACRDDir,
				backplanev1.ClusterAPIProviderOAK8SCRDDir,
			},
			description: "ClusterAPIProviderOAPreview should return both OCP and K8s CRD directories",
		},
		{
			name:      "ClusterAPIProviderAzure returns both variants",
			component: backplanev1.ClusterAPIProviderAzure,
			expectedDirs: []string{
				backplanev1.ClusterAPIProviderAzureCRDDir,
				backplanev1.ClusterAPIProviderAzureK8SCRDDir,
			},
			description: "ClusterAPIProviderAzure should return both OCP and K8s CRD directories",
		},
		{
			name:      "ClusterAPIProviderAzurePreview returns both variants",
			component: backplanev1.ClusterAPIProviderAzurePreview,
			expectedDirs: []string{
				backplanev1.ClusterAPIProviderAzureCRDDir,
				backplanev1.ClusterAPIProviderAzureK8SCRDDir,
			},
			description: "ClusterAPIProviderAzurePreview should return both OCP and K8s CRD directories",
		},

		// Non-CAPI components - should return single directory
		{
			name:      "AssistedService returns single directory",
			component: backplanev1.AssistedService,
			expectedDirs: []string{
				backplanev1.AssistedServiceCRDDir,
			},
			description: "AssistedService should return single CRD directory",
		},
		{
			name:      "ClusterAPIProviderAWS returns single directory",
			component: backplanev1.ClusterAPIProviderAWS,
			expectedDirs: []string{
				backplanev1.ClusterAPIProviderAWSCRDDir,
			},
			description: "ClusterAPIProviderAWS should return single CRD directory",
		},
		{
			name:      "ClusterLifecycle returns single directory",
			component: backplanev1.ClusterLifecycle,
			expectedDirs: []string{
				backplanev1.ClusterLifecycleCRDDir,
			},
			description: "ClusterLifecycle should return single CRD directory",
		},
		{
			name:      "ClusterManager returns single directory",
			component: backplanev1.ClusterManager,
			expectedDirs: []string{
				backplanev1.ClusterManagerCRDDir,
			},
			description: "ClusterManager should return single CRD directory",
		},
		{
			name:         "Unknown component returns empty slice",
			component:    "unknown-component",
			expectedDirs: []string{},
			description:  "Unknown component should return empty slice",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ComponentCRDDirectories(tt.component)

			// Check if the length matches
			if len(result) != len(tt.expectedDirs) {
				t.Errorf("%s: got %d directories, want %d", tt.description, len(result), len(tt.expectedDirs))
				t.Errorf("  got: %v", result)
				t.Errorf("  want: %v", tt.expectedDirs)
				return
			}

			// Check if all expected directories are present in order
			for i, expected := range tt.expectedDirs {
				if result[i] != expected {
					t.Errorf("%s: directory[%d] = %v, want %v", tt.description, i, result[i], expected)
				}
			}
		})
	}
}

func TestComponentCRDDirectories_AllComponents(t *testing.T) {
	// Verify all expected components return at least one directory
	expectedComponents := []string{
		backplanev1.AssistedService,
		backplanev1.ClusterAPI,
		backplanev1.ClusterAPIPreview,
		backplanev1.ClusterAPIProviderAWS,
		backplanev1.ClusterAPIProviderAWSPreview,
		backplanev1.ClusterAPIProviderAzure,
		backplanev1.ClusterAPIProviderAzurePreview,
		backplanev1.ClusterAPIProviderKubeVirtPreview,
		backplanev1.ClusterAPIProviderMetal,
		backplanev1.ClusterAPIProviderMetalPreview,
		backplanev1.ClusterAPIProviderOA,
		backplanev1.ClusterAPIProviderOAPreview,
		backplanev1.ClusterLifecycle,
		backplanev1.ClusterManager,
		backplanev1.ClusterPermission,
		backplanev1.ClusterProxyAddon,
		backplanev1.Discovery,
		backplanev1.Hive,
		backplanev1.ImageBasedInstallOperator,
		backplanev1.ImageBasedInstallOperatorPreview,
		backplanev1.ManagedServiceAccount,
		backplanev1.ManagedServiceAccountPreview,
		backplanev1.ServerFoundation,
	}

	for _, component := range expectedComponents {
		result := ComponentCRDDirectories(component)
		if len(result) == 0 {
			t.Errorf("Component %s returned no CRD directories", component)
		}
	}

	// Verify that CAPI components return exactly 2 directories (OCP and K8s variants)
	capiComponents := []string{
		backplanev1.ClusterAPI,
		backplanev1.ClusterAPIPreview,
		backplanev1.ClusterAPIProviderAzure,
		backplanev1.ClusterAPIProviderAzurePreview,
		backplanev1.ClusterAPIProviderMetal,
		backplanev1.ClusterAPIProviderMetalPreview,
		backplanev1.ClusterAPIProviderOA,
		backplanev1.ClusterAPIProviderOAPreview,
	}

	for _, component := range capiComponents {
		result := ComponentCRDDirectories(component)
		if len(result) != 2 {
			t.Errorf("CAPI component %s should return 2 directories, got %d: %v", component, len(result), result)
		}
	}

	// Verify that non-CAPI components return exactly 1 directory
	nonCapiComponents := []string{
		backplanev1.AssistedService,
		backplanev1.ClusterAPIProviderAWS,
		backplanev1.ClusterAPIProviderAWSPreview,
		backplanev1.ClusterAPIProviderKubeVirtPreview,
		backplanev1.ClusterLifecycle,
		backplanev1.ClusterManager,
		backplanev1.ClusterProxyAddon,
		backplanev1.Discovery,
		backplanev1.Hive,
		backplanev1.ImageBasedInstallOperator,
		backplanev1.ImageBasedInstallOperatorPreview,
		backplanev1.ManagedServiceAccount,
		backplanev1.ManagedServiceAccountPreview,
		backplanev1.ServerFoundation,
	}

	for _, component := range nonCapiComponents {
		result := ComponentCRDDirectories(component)
		if len(result) != 1 {
			t.Errorf("Non-CAPI component %s should return 1 directory, got %d: %v", component, len(result), result)
		}
	}
}

func TestDumpServingCertSecret_Validation(t *testing.T) {
	namespace := "test-namespace"

	// Valid PEM certificate and key for successful test cases
	validCert := []byte(`-----BEGIN CERTIFICATE-----
MIICljCCAX4CCQCKz8Vz1V9Z8jANBgkqhkiG9w0BAQsFADANMQswCQYDVQQGEwJV
UzAeFw0yNDAxMDEwMDAwMDBaFw0yNTAxMDEwMDAwMDBaMA0xCzAJBgNVBAYTAlVT
-----END CERTIFICATE-----`)

	validKey := []byte(`-----BEGIN PRIVATE KEY-----
MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj
MzEfYyjiWA4R4/M2bS1+fWIcPm15j9m26wEqEPwYPVmT2rM0eBWaNcl0qMTktQKm
-----END PRIVATE KEY-----`)

	tests := []struct {
		name        string
		secret      *corev1.Secret
		wantErr     bool
		expectedErr string
	}{
		{
			name: "valid secret with tls.crt and tls.key",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
					"tls.key": validKey,
				},
			},
			wantErr: false,
		},
		{
			name: "missing tls.crt key",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.key": validKey,
				},
			},
			wantErr:     true,
			expectedErr: "secret multicluster-engine-operator-webhook is missing required keys (tls.crt or tls.key)",
		},
		{
			name: "missing tls.key key",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
				},
			},
			wantErr:     true,
			expectedErr: "secret multicluster-engine-operator-webhook is missing required keys (tls.crt or tls.key)",
		},
		{
			name: "both keys missing",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{},
			},
			wantErr:     true,
			expectedErr: "secret multicluster-engine-operator-webhook is missing required keys (tls.crt or tls.key)",
		},
		{
			name: "empty tls.crt data",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": []byte(""),
					"tls.key": validKey,
				},
			},
			wantErr:     true,
			expectedErr: "secret multicluster-engine-operator-webhook contains empty certificate or key data",
		},
		{
			name: "empty tls.key data",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
					"tls.key": []byte(""),
				},
			},
			wantErr:     true,
			expectedErr: "secret multicluster-engine-operator-webhook contains empty certificate or key data",
		},
		{
			name: "both empty",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": []byte(""),
					"tls.key": []byte(""),
				},
			},
			wantErr:     true,
			expectedErr: "secret multicluster-engine-operator-webhook contains empty certificate or key data",
		},
		{
			name: "invalid PEM certificate data - missing BEGIN CERTIFICATE",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": []byte("invalid certificate data"),
					"tls.key": validKey,
				},
			},
			wantErr:     true,
			expectedErr: "tls.crt does not contain valid PEM certificate data",
		},
		{
			name: "invalid PEM certificate data - corrupted PEM",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": []byte("-----END CERTIFICATE-----"),
					"tls.key": validKey,
				},
			},
			wantErr:     true,
			expectedErr: "tls.crt does not contain valid PEM certificate data",
		},
		{
			name: "invalid PEM private key data - missing BEGIN",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
					"tls.key": []byte("PRIVATE KEY-----\nsome data\n-----END PRIVATE KEY-----"),
				},
			},
			wantErr:     true,
			expectedErr: "tls.key does not contain valid PEM private key data",
		},
		{
			name: "invalid PEM private key data - missing PRIVATE KEY",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
					"tls.key": []byte("-----BEGIN SOMETHING-----\nsome data\n-----END SOMETHING-----"),
				},
			},
			wantErr:     true,
			expectedErr: "tls.key does not contain valid PEM private key data",
		},
		{
			name: "invalid PEM private key data - completely invalid",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
					"tls.key": []byte("invalid key data"),
				},
			},
			wantErr:     true,
			expectedErr: "tls.key does not contain valid PEM private key data",
		},
		{
			name: "valid RSA PRIVATE KEY format",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
					"tls.key": []byte(`-----BEGIN RSA PRIVATE KEY-----
MIIEpAIBAAKCAQEAu1SU1LfVLPHCozMxH2Mo4lgOEePzNm0tfn1iHD5teY/Ztus=
-----END RSA PRIVATE KEY-----`),
				},
			},
			wantErr: false,
		},
		{
			name: "valid EC PRIVATE KEY format",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
					"tls.key": []byte(`-----BEGIN EC PRIVATE KEY-----
MHcCAQEEIIGlRHdF6i0VfzJNMG9HMF8VfzJNMG9HMF8VfzJNMG9HoAoGCCqGSM49
-----END EC PRIVATE KEY-----`),
				},
			},
			wantErr: false,
		},
		{
			name: "nil Data field",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: nil,
			},
			wantErr:     true,
			expectedErr: "secret multicluster-engine-operator-webhook is missing required keys",
		},
		{
			name: "tls.crt with only whitespace",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": []byte("   \n\t  "),
					"tls.key": validKey,
				},
			},
			wantErr:     true,
			expectedErr: "tls.crt does not contain valid PEM certificate data",
		},
		{
			name: "tls.key with only whitespace",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
					"tls.key": []byte("   \n\t  "),
				},
			},
			wantErr:     true,
			expectedErr: "tls.key does not contain valid PEM private key data",
		},
		{
			name: "tls.key with ENCRYPTED PRIVATE KEY (valid)",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
					"tls.key": []byte(`-----BEGIN ENCRYPTED PRIVATE KEY-----
MIIFHDBOBgkqhkiG9w0BBQ0wQTApBgkqhkiG9w0BBQwwHAQIhKLn4g0M5GcCAggA
-----END ENCRYPTED PRIVATE KEY-----`),
				},
			},
			wantErr: false,
		},
		{
			name: "tls.key with only BEGIN but no PRIVATE KEY",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
					"tls.key": []byte("-----BEGIN PUBLIC KEY-----\ndata\n-----END PUBLIC KEY-----"),
				},
			},
			wantErr:     true,
			expectedErr: "tls.key does not contain valid PEM private key data",
		},
		{
			name: "tls.crt with multiple certificates (valid)",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": []byte(`-----BEGIN CERTIFICATE-----
MIICljCCAX4CCQCKz8Vz1V9Z8jANBgkqhkiG9w0BAQsFADANMQswCQYDVQQGEwJV
-----END CERTIFICATE-----
-----BEGIN CERTIFICATE-----
MIICljCCAX4CCQCKz8Vz1V9Z8jANBgkqhkiG9w0BAQsFADANMQswCQYDVQQGEwJV
-----END CERTIFICATE-----`),
					"tls.key": validKey,
				},
			},
			wantErr: false,
		},
		{
			name: "case sensitivity - BEGIN certificate (lowercase)",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": []byte("-----BEGIN certificate-----\ndata\n-----END certificate-----"),
					"tls.key": validKey,
				},
			},
			wantErr:     true,
			expectedErr: "tls.crt does not contain valid PEM certificate data",
		},
		{
			name: "case sensitivity - BEGIN private key (lowercase)",
			secret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "multicluster-engine-operator-webhook",
					Namespace: namespace,
				},
				Data: map[string][]byte{
					"tls.crt": validCert,
					"tls.key": []byte("-----BEGIN private key-----\ndata\n-----END private key-----"),
				},
			},
			wantErr:     true,
			expectedErr: "tls.key does not contain valid PEM private key data",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a fake Kubernetes client with the test secret
			fakeClient := fake.NewSimpleClientset(tt.secret)

			// Initialize the global serving cert getter with the fake client
			NewGlobalServingCertCABundleGetter(fakeClient, "test-ca-bundle", namespace)

			// Call DumpServingCertSecret
			err := DumpServingCertSecret()

			// Check if error expectation matches
			if (err != nil) != tt.wantErr {
				t.Errorf("DumpServingCertSecret() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			// If we expect an error, verify the error message
			if tt.wantErr && err != nil {
				if !strings.Contains(err.Error(), tt.expectedErr) {
					t.Errorf("DumpServingCertSecret() error = %v, expected error to contain %v", err, tt.expectedErr)
				}
			}
		})
	}
}

func TestDumpServingCertSecret_SecretNotFound(t *testing.T) {
	namespace := "test-namespace"

	// Create a fake Kubernetes client without the required secret
	fakeClient := fake.NewSimpleClientset()

	// Initialize the global serving cert getter with the fake client
	NewGlobalServingCertCABundleGetter(fakeClient, "test-ca-bundle", namespace)

	// Call DumpServingCertSecret
	err := DumpServingCertSecret()

	// Verify that an error is returned
	if err == nil {
		t.Error("DumpServingCertSecret() expected error when secret not found, got nil")
		return
	}

	// Verify the error message indicates the secret was not found
	expectedErrSubstring := "failed to get secret multicluster-engine-operator-webhook"
	if !strings.Contains(err.Error(), expectedErrSubstring) {
		t.Errorf("DumpServingCertSecret() error = %v, expected error to contain %v", err, expectedErrSubstring)
	}
}

func TestGetServingCertCABundle(t *testing.T) {
	namespace := "test-namespace"
	configMapName := "test-ca-bundle"

	tests := []struct {
		name        string
		setupClient func() *fake.Clientset
		wantErr     bool
		expectedErr string
		wantResult  string
	}{
		{
			name: "valid CA bundle",
			setupClient: func() *fake.Clientset {
				cm := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      configMapName,
						Namespace: namespace,
					},
					Data: map[string]string{
						"ca-bundle.crt": "-----BEGIN CERTIFICATE-----\ntest-ca-bundle\n-----END CERTIFICATE-----",
					},
				}
				return fake.NewSimpleClientset(cm)
			},
			wantErr:    false,
			wantResult: "-----BEGIN CERTIFICATE-----\ntest-ca-bundle\n-----END CERTIFICATE-----",
		},
		{
			name: "empty CA bundle",
			setupClient: func() *fake.Clientset {
				cm := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      configMapName,
						Namespace: namespace,
					},
					Data: map[string]string{
						"ca-bundle.crt": "",
					},
				}
				return fake.NewSimpleClientset(cm)
			},
			wantErr:     true,
			expectedErr: "CA bundle ConfigMap does not contain a CA bundle",
		},
		{
			name: "missing ca-bundle.crt key",
			setupClient: func() *fake.Clientset {
				cm := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      configMapName,
						Namespace: namespace,
					},
					Data: map[string]string{},
				}
				return fake.NewSimpleClientset(cm)
			},
			wantErr:     true,
			expectedErr: "CA bundle ConfigMap does not contain a CA bundle",
		},
		{
			name: "configmap not found",
			setupClient: func() *fake.Clientset {
				return fake.NewSimpleClientset()
			},
			wantErr:     true,
			expectedErr: "not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup the fake client
			fakeClient := tt.setupClient()

			// Initialize the global serving cert getter
			NewGlobalServingCertCABundleGetter(fakeClient, configMapName, namespace)

			// Call GetServingCertCABundle
			result, err := GetServingCertCABundle()

			// Check if error expectation matches
			if (err != nil) != tt.wantErr {
				t.Errorf("GetServingCertCABundle() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			// If we expect an error, verify the error message
			if tt.wantErr && err != nil {
				if !strings.Contains(err.Error(), tt.expectedErr) {
					t.Errorf("GetServingCertCABundle() error = %v, expected error to contain %v", err, tt.expectedErr)
				}
			}

			// If we don't expect an error, verify the result
			if !tt.wantErr && result != tt.wantResult {
				t.Errorf("GetServingCertCABundle() = %v, want %v", result, tt.wantResult)
			}
		})
	}
}

func TestGetServingCertCABundle_NilGlobalGetter(t *testing.T) {
	// Save the original global getter
	originalGetter := GlobalServingCertGetter
	defer func() {
		GlobalServingCertGetter = originalGetter
	}()

	// Set GlobalServingCertGetter to nil
	GlobalServingCertGetter = nil

	// Call GetServingCertCABundle
	_, err := GetServingCertCABundle()

	// Verify that an error is returned
	if err == nil {
		t.Error("GetServingCertCABundle() expected error when GlobalServingCertGetter is nil, got nil")
		return
	}

	// Verify the error message
	expectedErr := "GlobalServingCertCABundleGetter is nil"
	if err.Error() != expectedErr {
		t.Errorf("GetServingCertCABundle() error = %v, want %v", err, expectedErr)
	}
}

func TestConvertCipherSuitesToIANA(t *testing.T) {
	tests := []struct {
		name        string
		ciphers     []string
		want        []string
		expectError bool
	}{
		{
			name: "TLS 1.3 ciphers (already IANA format)",
			ciphers: []string{
				"TLS_AES_128_GCM_SHA256",
				"TLS_AES_256_GCM_SHA384",
				"TLS_CHACHA20_POLY1305_SHA256",
			},
			want: []string{
				"TLS_AES_128_GCM_SHA256",
				"TLS_AES_256_GCM_SHA384",
				"TLS_CHACHA20_POLY1305_SHA256",
			},
			expectError: false,
		},
		{
			name: "TLS 1.2 OpenSSL ciphers",
			ciphers: []string{
				"ECDHE-RSA-AES128-GCM-SHA256",
				"ECDHE-ECDSA-AES256-GCM-SHA384",
				"DHE-RSA-AES128-GCM-SHA256",
			},
			want: []string{
				"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
				"TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384",
				"TLS_DHE_RSA_WITH_AES_128_GCM_SHA256",
			},
			expectError: false,
		},
		{
			name: "Mixed TLS 1.3 and 1.2 ciphers (Intermediate profile)",
			ciphers: []string{
				"TLS_AES_128_GCM_SHA256",
				"TLS_AES_256_GCM_SHA384",
				"TLS_CHACHA20_POLY1305_SHA256",
				"ECDHE-ECDSA-AES128-GCM-SHA256",
				"ECDHE-RSA-AES128-GCM-SHA256",
			},
			want: []string{
				"TLS_AES_128_GCM_SHA256",
				"TLS_AES_256_GCM_SHA384",
				"TLS_CHACHA20_POLY1305_SHA256",
				"TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
				"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
			},
			expectError: false,
		},
		{
			name: "Old profile ciphers with DES",
			ciphers: []string{
				"AES128-SHA",
				"AES256-SHA",
				"DES-CBC3-SHA",
			},
			want: []string{
				"TLS_RSA_WITH_AES_128_CBC_SHA",
				"TLS_RSA_WITH_AES_256_CBC_SHA",
				"TLS_RSA_WITH_3DES_EDE_CBC_SHA",
			},
			expectError: false,
		},
		{
			name: "Unknown cipher should error",
			ciphers: []string{
				"ECDHE-RSA-AES128-GCM-SHA256",
				"UNKNOWN-CIPHER-SUITE",
			},
			want:        nil,
			expectError: true,
		},
		{
			name:        "Empty cipher list",
			ciphers:     []string{},
			want:        []string{},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ConvertCipherSuitesToIANA(tt.ciphers)
			if tt.expectError {
				if err == nil {
					t.Errorf("ConvertCipherSuitesToIANA() expected error but got nil")
				}
				return
			}

			if err != nil {
				t.Errorf("ConvertCipherSuitesToIANA() unexpected error: %v", err)
				return
			}

			if len(got) != len(tt.want) {
				t.Errorf("ConvertCipherSuitesToIANA() returned %d ciphers, want %d", len(got), len(tt.want))
				return
			}

			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("ConvertCipherSuitesToIANA()[%d] = %v, want %v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestGetAPIServerTLSProfile_UnitTest(t *testing.T) {
	// Set unit test mode
	os.Setenv("UNIT_TEST", "true")
	defer os.Unsetenv("UNIT_TEST")

	ctx := context.Background()
	got, err := GetAPIServerTLSProfile(ctx, nil)
	if err != nil {
		t.Errorf("GetAPIServerTLSProfile() in unit test mode returned error: %v", err)
		return
	}

	// In unit test mode, should return Intermediate profile
	if got.MinTLSVersion != "VersionTLS12" {
		t.Errorf("GetAPIServerTLSProfile() MinTLSVersion = %v, want VersionTLS12", got.MinTLSVersion)
	}

	// Check it has the expected number of ciphers for Intermediate profile.
	// Derive from the actual profile constant so the test stays valid across openshift/api bumps.
	expectedCipherCount := len(configv1.TLSProfiles[configv1.TLSProfileIntermediateType].Ciphers)
	if len(got.Ciphers) != expectedCipherCount {
		t.Errorf("GetAPIServerTLSProfile() returned %d ciphers, want %d for Intermediate profile", len(got.Ciphers), expectedCipherCount)
	}
}

func TestGetAPIServerTLSProfile_NonOCP(t *testing.T) {
	// Save original platform setting
	originalPlatform := DeployOnOCP()
	defer SetDeployOnOCP(originalPlatform)

	// Set to non-OCP
	SetDeployOnOCP(false)

	ctx := context.Background()
	got, err := GetAPIServerTLSProfile(ctx, nil)
	if err != nil {
		t.Errorf("GetAPIServerTLSProfile() on non-OCP cluster returned error: %v", err)
		return
	}

	// On non-OCP clusters, should return default Intermediate profile
	if got.MinTLSVersion != "VersionTLS12" {
		t.Errorf("GetAPIServerTLSProfile() MinTLSVersion = %v, want VersionTLS12", got.MinTLSVersion)
	}

	// Check it has the expected number of ciphers for Intermediate profile.
	// Derive from the actual profile constant so the test stays valid across openshift/api bumps.
	expectedCipherCount := len(configv1.TLSProfiles[configv1.TLSProfileIntermediateType].Ciphers)
	if len(got.Ciphers) != expectedCipherCount {
		t.Errorf("GetAPIServerTLSProfile() returned %d ciphers, want %d for Intermediate profile", len(got.Ciphers), expectedCipherCount)
	}
}

func TestGetAPIServerTLSProfileTLSGroupPreferencesGate(t *testing.T) {
	t.Setenv(UnitTestEnvVar, "false")
	originalDeployOnOCP := DeployOnOCP()
	SetDeployOnOCP(true)
	t.Cleanup(func() { SetDeployOnOCP(originalDeployOnOCP) })

	intermediate := configv1.TLSProfiles[configv1.TLSProfileIntermediateType]
	modern := configv1.TLSProfiles[configv1.TLSProfileModernType]
	customGroups := []configv1.TLSGroup{configv1.TLSGroupSecP384r1, configv1.TLSGroupX25519}

	tests := []struct {
		name             string
		profile          *configv1.TLSSecurityProfile
		gateVersion      string
		gateEnabled      bool
		gateDisabled     bool
		omitFeatureGate  bool
		omitAPIServer    bool
		wantGroups       []configv1.TLSGroup
		wantMinTLS       configv1.TLSProtocolVersion
		wantCiphers      []string
		wantProfileError bool
	}{
		{
			name:        "enabled gate retains named profile groups",
			profile:     &configv1.TLSSecurityProfile{Type: configv1.TLSProfileModernType},
			gateVersion: "4.20.1",
			gateEnabled: true,
			wantGroups:  modern.Groups,
		},
		{
			name:        "enabled gate uses Intermediate groups when no profile is selected",
			gateVersion: "4.20.1",
			gateEnabled: true,
			wantGroups:  intermediate.Groups,
		},
		{
			name: "enabled gate retains configured custom groups",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
					MinTLSVersion: configv1.VersionTLS12,
					Groups:        customGroups,
				}},
			},
			gateVersion: "4.20.1",
			gateEnabled: true,
			wantGroups:  customGroups,
		},
		{
			name: "custom profile without groups keeps Go defaults even when gate is enabled",
			profile: &configv1.TLSSecurityProfile{
				Type:   configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{MinTLSVersion: configv1.VersionTLS12}},
			},
			gateVersion: "4.20.1",
			gateEnabled: true,
		},
		{
			name:         "disabled gate uses Go defaults",
			profile:      &configv1.TLSSecurityProfile{Type: configv1.TLSProfileIntermediateType},
			gateVersion:  "4.20.1",
			gateDisabled: true,
			wantMinTLS:   intermediate.MinTLSVersion,
			wantCiphers:  intermediate.Ciphers,
		},
		{
			name:        "status for a different version is unknown and uses Go defaults",
			profile:     &configv1.TLSSecurityProfile{Type: configv1.TLSProfileIntermediateType},
			gateVersion: "4.19.9",
			gateEnabled: true,
		},
		{
			name:        "gate omitted from matching status uses Go defaults",
			profile:     &configv1.TLSSecurityProfile{Type: configv1.TLSProfileIntermediateType},
			gateVersion: "4.20.1",
		},
		{
			name:            "unreadable feature gate uses Go defaults",
			profile:         &configv1.TLSSecurityProfile{Type: configv1.TLSProfileIntermediateType},
			gateVersion:     "4.20.1",
			omitFeatureGate: true,
		},
		{
			name:             "unreadable APIServer profile is returned to caller for fallback",
			gateVersion:      "4.20.1",
			gateEnabled:      true,
			omitAPIServer:    true,
			wantProfileError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cl := tlsProfileTestClient(t, tt.profile, tt.gateVersion, tt.gateEnabled, tt.gateDisabled, tt.omitFeatureGate, tt.omitAPIServer)
			got, err := GetAPIServerTLSProfile(context.Background(), cl)
			if tt.wantProfileError {
				if err == nil {
					t.Fatal("GetAPIServerTLSProfile() error = nil, want an APIServer read error")
				}
				if len(DefaultTLSProfile().Groups) != 0 {
					t.Fatal("default profile fallback must leave groups unset")
				}
				return
			}
			if err != nil {
				t.Fatalf("GetAPIServerTLSProfile() error = %v", err)
			}
			if tt.wantMinTLS != "" && got.MinTLSVersion != tt.wantMinTLS {
				t.Errorf("minTLSVersion = %q, want %q", got.MinTLSVersion, tt.wantMinTLS)
			}
			if tt.wantCiphers != nil {
				if len(got.Ciphers) != len(tt.wantCiphers) {
					t.Fatalf("ciphers = %v, want %v", got.Ciphers, tt.wantCiphers)
				}
				for i := range got.Ciphers {
					if got.Ciphers[i] != tt.wantCiphers[i] {
						t.Errorf("ciphers[%d] = %q, want %q", i, got.Ciphers[i], tt.wantCiphers[i])
					}
				}
			}
			if len(got.Groups) != len(tt.wantGroups) {
				t.Fatalf("groups = %v, want %v", got.Groups, tt.wantGroups)
			}
			for i := range got.Groups {
				if got.Groups[i] != tt.wantGroups[i] {
					t.Errorf("groups[%d] = %q, want %q", i, got.Groups[i], tt.wantGroups[i])
				}
			}
		})
	}
}

func TestGetAPIServerTLSProfileTransientFeatureGateError(t *testing.T) {
	t.Setenv(UnitTestEnvVar, "false")
	originalDeployOnOCP := DeployOnOCP()
	SetDeployOnOCP(true)
	t.Cleanup(func() { SetDeployOnOCP(originalDeployOnOCP) })

	intermediate := configv1.TLSProfiles[configv1.TLSProfileIntermediateType]
	cl := tlsProfileTestClient(t,
		&configv1.TLSSecurityProfile{Type: configv1.TLSProfileIntermediateType},
		"4.20.1", true, false, false, false)
	cl = tlsFeatureGateReadErrorClient{Client: cl}

	got, err := GetAPIServerTLSProfile(context.Background(), cl)
	if err == nil {
		t.Fatal("GetAPIServerTLSProfile() error = nil, want transient FeatureGate read error")
	}
	if got == nil {
		t.Fatal("GetAPIServerTLSProfile() returned nil profile with a FeatureGate read error")
	}
	if len(got.Groups) != 0 {
		t.Errorf("groups = %v, want Go defaults after transient gate read failure", got.Groups)
	}
	if got.MinTLSVersion != intermediate.MinTLSVersion {
		t.Errorf("minTLSVersion = %q, want %q", got.MinTLSVersion, intermediate.MinTLSVersion)
	}
	if len(got.Ciphers) != len(intermediate.Ciphers) {
		t.Errorf("ciphers = %v, want Intermediate profile ciphers", got.Ciphers)
	}
}

func tlsProfileTestClient(
	t *testing.T,
	profile *configv1.TLSSecurityProfile,
	gateVersion string,
	gateEnabled, gateDisabled, omitFeatureGate bool,
	omitAPIServer bool,
) ctrlclient.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := configv1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add OpenShift config API scheme: %v", err)
	}

	objects := []ctrlclient.Object{
		&configv1.ClusterVersion{
			ObjectMeta: metav1.ObjectMeta{Name: "version"},
			Status: configv1.ClusterVersionStatus{
				History: []configv1.UpdateHistory{{Version: "4.20.1"}},
			},
		},
	}
	if !omitAPIServer {
		objects = append(objects, &configv1.APIServer{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Spec:       configv1.APIServerSpec{TLSSecurityProfile: profile},
		})
	}
	if !omitFeatureGate {
		gateDetails := configv1.FeatureGateDetails{Version: gateVersion}
		if gateEnabled {
			gateDetails.Enabled = []configv1.FeatureGateAttributes{{Name: "TLSGroupPreferences"}}
		}
		if gateDisabled {
			gateDetails.Disabled = []configv1.FeatureGateAttributes{{Name: "TLSGroupPreferences"}}
		}
		objects = append(objects, &configv1.FeatureGate{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Status: configv1.FeatureGateStatus{
				FeatureGates: []configv1.FeatureGateDetails{gateDetails},
			},
		})
	}

	return controllerfake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
}

type tlsFeatureGateReadErrorClient struct {
	ctrlclient.Client
}

func (c tlsFeatureGateReadErrorClient) Get(
	ctx context.Context,
	key types.NamespacedName,
	obj ctrlclient.Object,
	opts ...ctrlclient.GetOption,
) error {
	if _, ok := obj.(*configv1.FeatureGate); ok {
		return fmt.Errorf("temporary FeatureGate read failure")
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestConvertTLSVersion(t *testing.T) {
	tests := []struct {
		name    string
		version configv1.TLSProtocolVersion
		want    uint16
	}{
		{
			name:    "TLS 1.0",
			version: configv1.VersionTLS10,
			want:    tls.VersionTLS10,
		},
		{
			name:    "TLS 1.1",
			version: configv1.VersionTLS11,
			want:    tls.VersionTLS11,
		},
		{
			name:    "TLS 1.2",
			version: configv1.VersionTLS12,
			want:    tls.VersionTLS12,
		},
		{
			name:    "TLS 1.3",
			version: configv1.VersionTLS13,
			want:    tls.VersionTLS13,
		},
		{
			name:    "Unknown version defaults to TLS 1.2",
			version: configv1.TLSProtocolVersion("VersionTLS99"),
			want:    tls.VersionTLS12,
		},
		{
			name:    "Empty version defaults to TLS 1.2",
			version: "",
			want:    tls.VersionTLS12,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ConvertTLSVersion(tt.version)
			if got != tt.want {
				t.Errorf("ConvertTLSVersion(%q) = %v, want %v", tt.version, got, tt.want)
			}
		})
	}
}

func TestConvertTLSGroups(t *testing.T) {
	predefinedGroups := []configv1.TLSGroup{
		configv1.TLSGroupX25519MLKEM768,
		configv1.TLSGroupX25519,
		configv1.TLSGroupSecP256r1,
		configv1.TLSGroupSecP384r1,
	}
	tests := []struct {
		name             string
		groups           []configv1.TLSGroup
		fipsMode         bool
		want             []tls.CurveID
		wantUnsupported  []configv1.TLSGroup
		wantFIPSFiltered []configv1.TLSGroup
		wantErr          bool
	}{
		{
			name:   "omitted groups leave Go defaults unset",
			groups: nil,
		},
		{
			name:   "predefined Old profile groups",
			groups: configv1.TLSProfiles[configv1.TLSProfileOldType].Groups,
			want: []tls.CurveID{
				tls.X25519MLKEM768,
				tls.X25519,
				tls.CurveP256,
				tls.CurveP384,
			},
		},
		{
			name:   "predefined Intermediate profile groups",
			groups: configv1.TLSProfiles[configv1.TLSProfileIntermediateType].Groups,
			want:   []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384},
		},
		{
			name:   "predefined Modern profile groups",
			groups: configv1.TLSProfiles[configv1.TLSProfileModernType].Groups,
			want:   []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384},
		},
		{
			name:   "all OpenShift TLS groups map to Go CurveIDs",
			groups: append(predefinedGroups, configv1.TLSGroupSecP521r1, configv1.TLSGroupSecP256r1MLKEM768, configv1.TLSGroupSecP384r1MLKEM1024),
			want: []tls.CurveID{
				tls.X25519MLKEM768,
				tls.X25519,
				tls.CurveP256,
				tls.CurveP384,
				tls.CurveP521,
				tls.SecP256r1MLKEM768,
				tls.SecP384r1MLKEM1024,
			},
		},
		{
			name: "custom groups preserve the configured allowed set",
			groups: []configv1.TLSGroup{
				configv1.TLSGroupSecP384r1,
				configv1.TLSGroupX25519,
				configv1.TLSGroupSecP256r1MLKEM768,
			},
			want: []tls.CurveID{tls.CurveP384, tls.X25519, tls.SecP256r1MLKEM768},
		},
		{
			name: "unsupported groups are ignored when supported groups remain",
			groups: []configv1.TLSGroup{
				configv1.TLSGroup("secp256k1"),
				configv1.TLSGroupSecP256r1,
			},
			want:            []tls.CurveID{tls.CurveP256},
			wantUnsupported: []configv1.TLSGroup{"secp256k1"},
		},
		{
			name:            "unsupported-only explicit groups return an error",
			groups:          []configv1.TLSGroup{"secp256k1"},
			wantUnsupported: []configv1.TLSGroup{"secp256k1"},
			wantErr:         true,
		},
		{
			name: "FIPS mode filters X25519 groups and keeps approved groups",
			groups: []configv1.TLSGroup{
				configv1.TLSGroupX25519MLKEM768,
				configv1.TLSGroupX25519,
				configv1.TLSGroupSecP256r1,
				configv1.TLSGroupSecP256r1MLKEM768,
			},
			fipsMode:         true,
			want:             []tls.CurveID{tls.CurveP256, tls.SecP256r1MLKEM768},
			wantFIPSFiltered: []configv1.TLSGroup{configv1.TLSGroupX25519MLKEM768, configv1.TLSGroupX25519},
		},
		{
			name: "FIPS-only filtered groups return an error instead of Go defaults",
			groups: []configv1.TLSGroup{
				configv1.TLSGroupX25519MLKEM768,
				configv1.TLSGroupX25519,
			},
			fipsMode:         true,
			wantFIPSFiltered: []configv1.TLSGroup{configv1.TLSGroupX25519MLKEM768, configv1.TLSGroupX25519},
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, unsupported, fipsFiltered, err := ConvertTLSGroups(tt.groups, tt.fipsMode)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ConvertTLSGroups() error = %v, wantErr %t", err, tt.wantErr)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("ConvertTLSGroups() returned %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("ConvertTLSGroups()[%d] = %v, want %v", i, got[i], tt.want[i])
				}
			}
			if len(unsupported) != len(tt.wantUnsupported) {
				t.Errorf("unsupported groups = %v, want %v", unsupported, tt.wantUnsupported)
			} else {
				for i := range unsupported {
					if unsupported[i] != tt.wantUnsupported[i] {
						t.Errorf("unsupported groups[%d] = %v, want %v", i, unsupported[i], tt.wantUnsupported[i])
					}
				}
			}
			if len(fipsFiltered) != len(tt.wantFIPSFiltered) {
				t.Errorf("FIPS-filtered groups = %v, want %v", fipsFiltered, tt.wantFIPSFiltered)
			} else {
				for i := range fipsFiltered {
					if fipsFiltered[i] != tt.wantFIPSFiltered[i] {
						t.Errorf("FIPS-filtered groups[%d] = %v, want %v", i, fipsFiltered[i], tt.wantFIPSFiltered[i])
					}
				}
			}
		})
	}
}

func TestConvertCipherSuites(t *testing.T) {
	tests := []struct {
		name   string
		input  []string
		want   []uint16
		wantOk bool
	}{
		{
			name:   "TLS 1.2 ECDHE-RSA ciphers",
			input:  []string{"ECDHE-RSA-AES128-GCM-SHA256", "ECDHE-RSA-AES256-GCM-SHA384"},
			want:   []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384},
			wantOk: true,
		},
		{
			name:   "TLS 1.2 ECDHE-ECDSA ciphers",
			input:  []string{"ECDHE-ECDSA-AES128-GCM-SHA256", "ECDHE-ECDSA-CHACHA20-POLY1305"},
			want:   []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256},
			wantOk: true,
		},
		{
			name:   "TLS 1.3 ciphers are filtered out",
			input:  []string{"TLS_AES_128_GCM_SHA256", "TLS_AES_256_GCM_SHA384", "ECDHE-RSA-AES128-GCM-SHA256"},
			want:   []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
			wantOk: true,
		},
		{
			name:   "All TLS 1.3 ciphers filtered",
			input:  []string{"TLS_AES_128_GCM_SHA256", "TLS_CHACHA20_POLY1305_SHA256"},
			want:   []uint16{},
			wantOk: true,
		},
		{
			name:   "Unknown cipher ignored",
			input:  []string{"UNKNOWN-CIPHER", "ECDHE-RSA-AES128-GCM-SHA256"},
			want:   []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
			wantOk: true,
		},
		{
			name:   "Empty input",
			input:  []string{},
			want:   []uint16{},
			wantOk: true,
		},
		{
			name:   "CBC ciphers",
			input:  []string{"ECDHE-RSA-AES128-SHA256", "AES128-SHA"},
			want:   []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256, tls.TLS_RSA_WITH_AES_128_CBC_SHA},
			wantOk: true,
		},
		{
			name:   "DHE ciphers not supported (ignored)",
			input:  []string{"DHE-RSA-AES128-GCM-SHA256", "ECDHE-RSA-AES128-GCM-SHA256"},
			want:   []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
			wantOk: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ConvertCipherSuites(tt.input)

			if len(got) != len(tt.want) {
				t.Errorf("ConvertCipherSuites() returned %d ciphers, want %d", len(got), len(tt.want))
				return
			}

			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("ConvertCipherSuites()[%d] = %v, want %v", i, got[i], tt.want[i])
				}
			}
		})
	}
}
