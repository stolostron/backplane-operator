// Copyright Contributors to the Open Cluster Management project

package utils

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"os"

	configv1 "github.com/openshift/api/config/v1"
	backplanev1 "github.com/stolostron/backplane-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	UnitTestEnvVar = "UNIT_TEST"

	// OpenShiftClusterMonitoringLabel is the label for OpenShift cluster monitoring.
	OpenShiftClusterMonitoringLabel = "openshift.io/cluster-monitoring"
)

const (
	/*
	   MCEOperatorMetricsServiceName is the name of the service used to expose the metrics
	   endpoint for the multicluster-engine-operator.
	*/
	MCEOperatorMetricsServiceName = "multicluster-engine-operator-metrics"

	/*
	   MCEOperatorMetricsServiceMonitorName is the name of the service monitor used to expose
	   the metrics for the multicluster-engine-operator.
	*/
	MCEOperatorMetricsServiceMonitorName = "multicluster-engine-operator-metrics"
)

var onComponents = []string{
	backplanev1.AssistedService,
	backplanev1.ClusterLifecycle,
	backplanev1.ClusterManager,
	backplanev1.ClusterPermission,
	backplanev1.Discovery,
	backplanev1.FleetNavigation,
	backplanev1.Hive,
	backplanev1.ServerFoundation,
	backplanev1.ClusterProxyAddon,
	backplanev1.LocalCluster,
	backplanev1.HypershiftLocalHosting,
	backplanev1.HyperShift,
	backplanev1.ManagedServiceAccount,
	backplanev1.ClusterAPI,
	backplanev1.ClusterAPIProviderOA,
	// backplanev1.ConsoleMCE, // determined by OCP version
}

var offComponents = []string{
	backplanev1.CertManagerAddonPreview,
	backplanev1.ClusterAPIProviderAWS,
	backplanev1.ClusterAPIProviderAzurePreview,
	backplanev1.ClusterAPIProviderKubeVirtPreview,
	backplanev1.ClusterAPIProviderMetal,
	backplanev1.ImageBasedInstallOperator,
}

var nonOCPComponents = []string{
	backplanev1.ClusterLifecycle,
	backplanev1.ClusterManager,
	backplanev1.HyperShift,
	backplanev1.HypershiftLocalHosting,
	backplanev1.LocalCluster,
	backplanev1.ServerFoundation,
}

var GlobalDeployOnOCP = true

// SetDefaultComponents returns true if changes are made
func SetDefaultComponents(m *backplanev1.MultiClusterEngine) bool {
	components := onComponents
	updated := false
	for _, c := range components {
		if !m.ComponentPresent(c) {
			if shouldEnableDefaultComponent(m, c) {
				m.Enable(c)
			} else {
				m.Disable(c)
			}
			updated = true
		}
	}
	for _, c := range offComponents {
		if !m.ComponentPresent(c) {
			m.Disable(c)
			updated = true
		}
	}
	return updated
}

// shouldEnableDefaultComponent reports whether a component absent from the
// resource specification can safely be enabled by default.
func shouldEnableDefaultComponent(m *backplanev1.MultiClusterEngine, component string) bool {
	switch component {
	case backplanev1.ClusterAPI:
		if m.ComponentPresent(backplanev1.ClusterAPIPreview) {
			return m.Enabled(backplanev1.ClusterAPIPreview) &&
				ShouldEnablePreviewStable(m, backplanev1.ClusterAPI)
		}
		return ShouldEnablePreviewStable(m, backplanev1.ClusterAPI)
	case backplanev1.ClusterAPIProviderOA:
		if m.ComponentPresent(backplanev1.ClusterAPIProviderOAPreview) &&
			!m.Enabled(backplanev1.ClusterAPIProviderOAPreview) {
			return false
		}
		return ShouldEnablePreviewStable(m, backplanev1.ClusterAPIProviderOA)
	default:
		return true
	}
}

// ShouldEnablePreviewStable reports whether a preview component may transfer
// its enabled preference to the stable component after deployment constraints
// have been applied.
func ShouldEnablePreviewStable(m *backplanev1.MultiClusterEngine, stable string) bool {
	switch stable {
	case backplanev1.ClusterAPI:
		return !backplanev1.IsInHostedMode(m)
	case backplanev1.ClusterAPIProviderOA:
		return !backplanev1.IsInHostedMode(m) &&
			m.EffectiveDependencyEnabled(backplanev1.ClusterAPI) &&
			m.EffectiveDependencyEnabled(backplanev1.AssistedService)
	default:
		return true
	}
}

// AddBackplaneConfigLabels adds BackplaneConfig Labels ...
func AddBackplaneConfigLabels(u client.Object, name string) {
	labels := make(map[string]string)
	for key, value := range u.GetLabels() {
		labels[key] = value
	}
	labels["backplaneconfig.name"] = name

	u.SetLabels(labels)
}

// CoreToUnstructured converts a Core Kube resource to unstructured
func CoreToUnstructured(obj runtime.Object) (*unstructured.Unstructured, error) {
	content, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{}
	err = u.UnmarshalJSON(content)
	return u, err
}

// ProxyEnvVarIsSet ...
// OLM handles these environment variables as a unit;
// if at least one of them is set, all three are considered overridden
// and the cluster-wide defaults are not used for the deployments of the subscribed Operator.
// https://docs.openshift.com/container-platform/4.6/operators/admin/olm-configuring-proxy-support.html
// GetProxyEnvVars
func ProxyEnvVarsAreSet() bool {
	if os.Getenv("HTTP_PROXY") != "" || os.Getenv("HTTPS_PROXY") != "" || os.Getenv("NO_PROXY") != "" {
		return true
	}
	return false
}

// DefaultReplicaCount returns the default number of pod replicas for
// deployments managed by mce. It returns 1 when mce.Spec.AvailabilityConfig
// is HABasic and 2 for all other configurations (including HAHigh).
func DefaultReplicaCount(mce *backplanev1.MultiClusterEngine) int {
	if mce.Spec.AvailabilityConfig == backplanev1.HABasic {
		return 1
	}
	return 2
}

// AvailabilityConfigIsValid ...
func AvailabilityConfigIsValid(config backplanev1.AvailabilityType) bool {
	switch config {
	case backplanev1.HAHigh, backplanev1.HABasic:
		return true
	default:
		return false
	}
}

// GetImagePullPolicy returns either pull policy from CR overrides or default of Always
func GetImagePullPolicy(m *backplanev1.MultiClusterEngine) corev1.PullPolicy {
	if m.Spec.Overrides == nil || m.Spec.Overrides.ImagePullPolicy == "" {
		return corev1.PullIfNotPresent
	}
	return m.Spec.Overrides.ImagePullPolicy
}

// IsUpgrading reports whether m is currently upgrading to a new version. It
// returns true when DesiredVersion differs from CurrentVersion and
// CurrentVersion is non-empty (a fresh install with no CurrentVersion is not
// considered an upgrade).
func IsUpgrading(m *backplanev1.MultiClusterEngine) bool {
	if m.Status.DesiredVersion != m.Status.CurrentVersion && m.Status.CurrentVersion != "" {
		return true
	}
	return false
}

// IsEUSUpgrading reports whether m is performing an EUS (Extended Update
// Support) upgrade that spans exactly two minor versions. It splits both
// CurrentVersion and DesiredVersion on "." and compares the second segment
// (minor version) as integers. It returns false when CurrentVersion is empty,
// either version has fewer than two dot-separated segments, or the minor
// segments cannot be parsed as integers.
func IsEUSUpgrading(m *backplanev1.MultiClusterEngine) bool {
	if m.Status.CurrentVersion == "" {
		return false
	}

	currentParts := strings.Split(m.Status.CurrentVersion, ".")
	desiredParts := strings.Split(m.Status.DesiredVersion, ".")

	if len(currentParts) < 2 || len(desiredParts) < 2 {
		return false
	}

	currentY, err := strconv.Atoi(currentParts[1])
	if err != nil {
		return false
	}

	desiredY, err := strconv.Atoi(desiredParts[1])
	if err != nil {
		return false
	}

	return desiredY-currentY == 2
}

// GetTestImages returns a hard-coded list of image override key names used in
// tests to verify that the operator's image override mechanism handles every
// expected image reference.
func GetTestImages() []string {
	return []string{
		"APISERVER_NETWORK_PROXY", "ASSISTED_IMAGE_SERVICE", "ASSISTED_INSTALLER", "ASSISTED_INSTALLER_AGENT",
		"ASSISTED_INSTALLER_CONTROLLER", "ASSISTED_SERVICE_9", "AWS_ENCRYPTION_PROVIDER", "AZURE_SERVICE_OPERATOR_RHEL9",
		"CLUSTERCLAIMS_CONTROLLER", "CLUSTER_API", "CLUSTER_API_PROVIDER_AGENT", "CLUSTER_API_PROVIDER_AWS",
		"CLUSTER_API_PROVIDER_AWS_RHEL9", "CLUSTER_API_PROVIDER_AZURE", "CLUSTER_API_PROVIDER_AZURE_RHEL9",
		"CLUSTER_API_PROVIDER_KUBEVIRT", "CLUSTER_CURATOR_CONTROLLER", "CLUSTER_IMAGE_SET_CONTROLLER", "CLUSTER_PERMISSION",
		"CLUSTER_PROXY", "CLUSTER_PROXY_ADDON", "CLUSTERLIFECYCLE_STATE_METRICS", "CONSOLE_MCE", "DISCOVERY_OPERATOR",
		"HYPERSHIFT_ADDON_OPERATOR", "HYPERSHIFT_OPERATOR", "HYPERSHIFT_CLI", "IMAGE_BASED_INSTALL_OPERATOR", "KUBE_RBAC_PROXY_MCE",
		"MANAGEDCLUSTER_IMPORT_CONTROLLER", "MANAGED_SERVICEACCOUNT", "MCE_CAPI_WEBHOOK_CONFIG_RHEL9",
		"MULTICLOUD_MANAGER", "OPENSHIFT_HIVE", "OSE_AWS_CLUSTER_API_CONTROLLERS_RHEL9", "OSE_CLUSTER_API_RHEL9",
		"POSTGRESQL_16", "PROVIDER_CREDENTIAL_CONTROLLER", "REGISTRATION", "REGISTRATION_OPERATOR", "WORK",
		"apiserver_network_proxy", "assisted_image_service", "assisted_installer", "assisted_installer_agent",
		"assisted_installer_controller", "assisted_service_9", "aws_encryption_provider", "azure_service_operator_rhel9",
		"cluster_api", "cluster_api_bootstrap_provider_openshift_assisted",
		"cluster_api_controlplane_provider_openshift_assisted", "cluster_api_provider_agent", "cluster_api_provider_aws",
		"cluster_api_provider_aws_rhel9", "cluster_api_provider_azure", "cluster_api_provider_azure_rhel9",
		"cluster_api_provider_kubevirt", "cluster_api_provider_openshift_assisted_bootstrap",
		"cluster_api_provider_openshift_assisted_control_plane", "cluster_curator_controller",
		"cluster_image_set_controller", "cluster_permission", "cluster_proxy", "cluster_proxy_addon", "clusterclaims_controller",
		"clusterlifecycle_state_metrics", "console_mce", "discovery_operator", "hypershift_addon_operator",
		"hypershift_operator", "hypershift_cli", "image_based_install_operator", "ip_address_manager", "kube_rbac_proxy_mce",
		"managed_serviceaccount", "managedcluster_import_controller", "mce_capi_webhook_config_rhel9",
		"multicloud_manager", "openshift_hive", "ose_aws_cluster_api_controllers_rhel9",
		"ose_baremetal_cluster_api_controllers_rhel9", "ose_cluster_api_rhel9", "postgresql_16",
		"provider_credential_controller", "registration", "registration_operator", "work",
	}
}

// IsUnitTest reports whether the UNIT_TEST environment variable is set to the
// exact string "true". It returns false if the variable is unset, empty, or set
// to any other value.
func IsUnitTest() bool {
	if unitTest, found := os.LookupEnv(UnitTestEnvVar); found {
		if unitTest == "true" {
			return true
		}
	}
	return false
}

// GetMCHNamespace returns the value of the "installer.namespace" label from m,
// which identifies the namespace of the managing MultiClusterHub. It returns an
// empty string if the label is not present.
func GetMCHNamespace(m *backplanev1.MultiClusterEngine) string {
	val, ok := m.Labels["installer.namespace"]
	if ok {
		return val
	}
	return ""
}

// DefaultTolerations returns two tolerations that allow scheduling on
// infrastructure nodes (key node-role.kubernetes.io/infra, effect NoSchedule,
// operator Exists) and dedicated nodes (key dedicated, effect NoSchedule,
// operator Exists).
func DefaultTolerations() []corev1.Toleration {
	return []corev1.Toleration{
		{
			Effect:   "NoSchedule",
			Key:      "node-role.kubernetes.io/infra",
			Operator: "Exists",
		},
		{
			Effect:   "NoSchedule",
			Key:      "dedicated",
			Operator: "Exists",
		},
	}
}

// Contains reports whether s contains str, using a linear scan with string
// equality. It returns false if s is nil or empty.
func Contains(s []string, str string) bool {
	for _, v := range s {
		if v == str {
			return true
		}
	}

	return false
}

// Remove removes the first occurrence of str from s and returns the resulting
// slice. If str is not found, s is returned unchanged. The returned slice
// shares the backing array of s, so the removal shifts trailing elements and
// may overwrite values visible through the original slice.
func Remove(s []string, str string) []string {
	for i, v := range s {
		if v == str {
			return append(s[:i], s[i+1:]...)
		}
	}
	return s
}

// OperatorNamespace returns the namespace where the backplane operator is
// deployed by reading the POD_NAMESPACE environment variable. It panics if the
// variable is not set.
func OperatorNamespace() string {
	deploymentNamespace, ok := os.LookupEnv("POD_NAMESPACE")
	if !ok {
		panic("Missing POD_NAMESPACE variable")
	}
	return deploymentNamespace
}

// isCommunityMode returns true if operator is running in community mode
func isCommunityMode() bool {
	packageName := os.Getenv("OPERATOR_PACKAGE")
	if packageName == "multicluster-engine" {
		return false
	} else {
		// other option is "stolostron-engine"
		return true
	}
}

// HubType defines the circumstances of how MCE is being run
type HubType string

const (
	// HubType MCE is the product version of MCE running standalone
	HubTypeMCE HubType = "mce"
	// HubType ACM is the product version of MCE managed by ACM
	HubTypeACM HubType = "acm"
	// HubType StolostronEngine is the community version of MCE running standalone
	HubTypeStolostronEngine HubType = "stolostron-engine"
	// HubType Stolostron is the community version of MCE managed by ACM
	HubTypeStolostron HubType = "stolostron"
)

// GetHubType returns the HubType which defines the circumstances of how MCE is being run
func GetHubType(mce *backplanev1.MultiClusterEngine) string {
	isCommunity := isCommunityMode()
	isManaged := backplanev1.IsACMManaged(mce)
	if isCommunity {
		if isManaged {
			return string(HubTypeStolostron)
		} else {
			return string(HubTypeStolostronEngine)
		}
	} else {
		if isManaged {
			return string(HubTypeACM)
		} else {
			return string(HubTypeMCE)
		}
	}
}

// SetDeployOnOCP sets the package-level GlobalDeployOnOCP flag to v, controlling
// whether the operator enables OpenShift-specific behavior.
func SetDeployOnOCP(v bool) {
	GlobalDeployOnOCP = v
}

// DeployOnOCP returns the package-level GlobalDeployOnOCP flag, which defaults
// to true. Callers must run DetectOpenShift successfully or call SetDeployOnOCP
// explicitly before relying on the return value as an accurate platform signal;
// without either call the default true is returned regardless of the actual
// platform.
func DeployOnOCP() bool {
	return GlobalDeployOnOCP
}

// DetectOpenShift probes the cluster for the openshift-config namespace to
// determine whether this is an OpenShift environment. If the namespace exists,
// GlobalDeployOnOCP is set to true; if it is not found, GlobalDeployOnOCP is set
// to false. Any other API error is returned without changing the flag.
func DetectOpenShift(cl client.Client) error {
	checkNs := &corev1.Namespace{}
	err := cl.Get(context.TODO(), types.NamespacedName{Name: "openshift-config"}, checkNs)
	if err != nil {
		if errors.IsNotFound(err) {
			fmt.Println("### The operator is running on non-OCP ###")
			SetDeployOnOCP(false)
			return nil
		}

		return err
	}
	SetDeployOnOCP(true)
	return nil
}

type ServingCertGetter struct {
	caBundleConfigMapName, namespace string
	kubeClient                       kubernetes.Interface
}

var GlobalServingCertGetter *ServingCertGetter

// NewGlobalServingCertCABundleGetter initializes the package-level
// GlobalServingCertGetter with the given kubeClient, caBundleConfigMapName, and
// namespace. Subsequent calls to GetServingCertCABundle and DumpServingCertSecret
// use these values to locate the CA bundle ConfigMap and TLS secret.
func NewGlobalServingCertCABundleGetter(kubeClient kubernetes.Interface,
	caBundleConfigMapName, namespace string) {
	GlobalServingCertGetter = &ServingCertGetter{
		kubeClient:            kubeClient,
		namespace:             namespace,
		caBundleConfigMapName: caBundleConfigMapName,
	}
}

// GetServingCertCABundle retrieves the "ca-bundle.crt" key from the ConfigMap
// configured in GlobalServingCertGetter. It returns an error if the global
// getter has not been initialized, if the ConfigMap cannot be fetched, or if the
// key is missing or empty.
func GetServingCertCABundle() (string, error) {
	if GlobalServingCertGetter == nil {
		return "", fmt.Errorf("GlobalServingCertCABundleGetter is nil")
	}
	caBundleConfigMap, err := GlobalServingCertGetter.kubeClient.CoreV1().ConfigMaps(GlobalServingCertGetter.namespace).
		Get(context.Background(), GlobalServingCertGetter.caBundleConfigMapName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	caBundle := caBundleConfigMap.Data["ca-bundle.crt"]
	if caBundle == "" {
		return "", fmt.Errorf("CA bundle ConfigMap does not contain a CA bundle")
	}
	return caBundle, nil
	// return base64.StdEncoding.EncodeToString([]byte(caBundle)), nil
}

// DumpServingCertSecret fetches the "multicluster-engine-operator-webhook" Secret
// from the namespace configured in GlobalServingCertGetter, checks that it
// contains non-empty tls.crt and tls.key entries with expected PEM header
// substrings (e.g. "BEGIN CERTIFICATE", "PRIVATE KEY") via bytes.Contains, and
// writes each key's data to /tmp/k8s-webhook-server/serving-certs/, skipping
// files whose contents are unchanged. The PEM checks are substring matches only;
// the function does not perform full PEM parsing or certificate expiry
// validation. It returns an error if the Secret is missing, incomplete, the
// expected substrings are absent, or if any file write fails.
func DumpServingCertSecret() error {
	certKeySecret, err := GlobalServingCertGetter.kubeClient.CoreV1().Secrets(GlobalServingCertGetter.namespace).
		Get(context.Background(), "multicluster-engine-operator-webhook", metav1.GetOptions{})

	if err != nil {
		return fmt.Errorf("failed to get secret multicluster-engine-operator-webhook: %v", err)
	}

	// Validate that the secret contains the required keys and valid PEM data
	tlsCert, certExists := certKeySecret.Data["tls.crt"]
	tlsKey, keyExists := certKeySecret.Data["tls.key"]

	if !certExists || !keyExists {
		return fmt.Errorf("secret multicluster-engine-operator-webhook is missing required keys (tls.crt or tls.key)")
	}

	if len(tlsCert) == 0 || len(tlsKey) == 0 {
		return fmt.Errorf("secret multicluster-engine-operator-webhook contains empty certificate or key data")
	}

	// Validate that the certificate data contains valid PEM data
	if !bytes.Contains(tlsCert, []byte("BEGIN CERTIFICATE")) {
		return fmt.Errorf("tls.crt does not contain valid PEM certificate data")
	}

	if !bytes.Contains(tlsKey, []byte("BEGIN")) || !bytes.Contains(tlsKey, []byte("PRIVATE KEY")) {
		return fmt.Errorf("tls.key does not contain valid PEM private key data")
	}

	dir := "/tmp/k8s-webhook-server/serving-certs"

	err = os.MkdirAll(dir, 0700)
	if err != nil {
		return fmt.Errorf("failed to create directory %q: %v", dir, err)
	}

	for key, data := range certKeySecret.Data {
		filename := path.Clean(path.Join(dir, key))
		lastData, err := os.ReadFile(filepath.Clean(filename))
		switch {
		case os.IsNotExist(err):
			// create file
			if err := os.WriteFile(filename, data, 0600); err != nil {
				return fmt.Errorf("unable to write file %q: %w", filename, err)
			}
		case err != nil:
			return fmt.Errorf("unable to write file %q: %w", filename, err)
		case bytes.Equal(lastData, data):
			// skip file without any change
			continue
		default:
			// update file
			if err := os.WriteFile(path.Clean(filename), data, 0600); err != nil {
				return fmt.Errorf("unable to write file %q: %w", filename, err)
			}
		}
	}

	return nil
}

// ComponentCRDDirectories returns all CRD directory paths for a given component.
// For CAPI components with platform variants (ClusterAPI, ClusterAPIProviderMetal,
// ClusterAPIProviderOA, ClusterAPIProviderAzure), this returns both OCP and K8s
// directory variants. This is used when building skip lists for disabled or externally
// managed components to ensure all variants are skipped.
// For all other components, returns a single directory.
func ComponentCRDDirectories(component string) []string {
	switch component {
	// ClusterAPI - has both OCP and K8s variants
	case backplanev1.ClusterAPI, backplanev1.ClusterAPIPreview:
		return []string{
			backplanev1.ClusterAPICRDDir,    // cluster-api
			backplanev1.ClusterAPIK8SCRDDir, // cluster-api-k8s
		}

	// ClusterAPI Provider Metal - has both OCP and K8s variants
	case backplanev1.ClusterAPIProviderMetal, backplanev1.ClusterAPIProviderMetalPreview:
		return []string{
			backplanev1.ClusterAPIProviderMetalCRDDir,    // cluster-api-provider-metal3
			backplanev1.ClusterAPIProviderMetalK8SCRDDir, // cluster-api-provider-metal3-k8s
		}

	// ClusterAPI Provider OpenShift Assisted - has both OCP and K8s variants
	case backplanev1.ClusterAPIProviderOA, backplanev1.ClusterAPIProviderOAPreview:
		return []string{
			backplanev1.ClusterAPIProviderOACRDDir,    // cluster-api-provider-openshift-assisted
			backplanev1.ClusterAPIProviderOAK8SCRDDir, // cluster-api-provider-openshift-assisted-k8s
		}

	// ClusterAPI Provider Azure - has both OCP and K8s variants
	case backplanev1.ClusterAPIProviderAzure, backplanev1.ClusterAPIProviderAzurePreview:
		return []string{
			backplanev1.ClusterAPIProviderAzureCRDDir,    // cluster-api-provider-azure
			backplanev1.ClusterAPIProviderAzureK8SCRDDir, // cluster-api-provider-azure-k8s
		}

	// All other components - single directory (no platform variants)
	case backplanev1.AssistedService:
		return []string{backplanev1.AssistedServiceCRDDir}
	case backplanev1.ClusterAPIProviderAWS, backplanev1.ClusterAPIProviderAWSPreview:
		return []string{backplanev1.ClusterAPIProviderAWSCRDDir}
	case backplanev1.ClusterAPIProviderKubeVirtPreview:
		return []string{backplanev1.ClusterAPIProviderKubeVirtCRDDir}
	case backplanev1.ClusterLifecycle:
		return []string{backplanev1.ClusterLifecycleCRDDir}
	case backplanev1.ClusterManager:
		return []string{backplanev1.ClusterManagerCRDDir}
	case backplanev1.ClusterPermission:
		return []string{backplanev1.ClusterPermissionCRDDir}
	case backplanev1.ClusterProxyAddon:
		return []string{backplanev1.ClusterProxyAddonCRDDir}
	case backplanev1.Discovery:
		return []string{backplanev1.DiscoveryCRDDir}
	case backplanev1.Hive:
		return []string{backplanev1.HiveCRDDir}
	case backplanev1.ImageBasedInstallOperator, backplanev1.ImageBasedInstallOperatorPreview:
		return []string{backplanev1.ImageBasedInstallOperatorCRDDir}
	case backplanev1.ManagedServiceAccount, backplanev1.ManagedServiceAccountPreview:
		return []string{backplanev1.ManagedServiceAccountCRDDir}
	case backplanev1.ServerFoundation:
		return []string{backplanev1.ServerFoundationCRDDir}
	default:
		return []string{}
	}
}

// opensslToIANACipherMap maps OpenSSL cipher names to IANA cipher names.
// TLS 1.3 ciphers are already in IANA format.
var opensslToIANACipherMap = map[string]string{
	// TLS 1.3 ciphers (already IANA format)
	"TLS_AES_128_GCM_SHA256":       "TLS_AES_128_GCM_SHA256",
	"TLS_AES_256_GCM_SHA384":       "TLS_AES_256_GCM_SHA384",
	"TLS_CHACHA20_POLY1305_SHA256": "TLS_CHACHA20_POLY1305_SHA256",

	// TLS 1.2 and below ciphers (OpenSSL -> IANA)
	"ECDHE-ECDSA-AES128-GCM-SHA256": "TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
	"ECDHE-RSA-AES128-GCM-SHA256":   "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
	"ECDHE-ECDSA-AES256-GCM-SHA384": "TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384",
	"ECDHE-RSA-AES256-GCM-SHA384":   "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
	"ECDHE-ECDSA-CHACHA20-POLY1305": "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256",
	"ECDHE-RSA-CHACHA20-POLY1305":   "TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256",
	"DHE-RSA-AES128-GCM-SHA256":     "TLS_DHE_RSA_WITH_AES_128_GCM_SHA256",
	"DHE-RSA-AES256-GCM-SHA384":     "TLS_DHE_RSA_WITH_AES_256_GCM_SHA384",
	"DHE-RSA-CHACHA20-POLY1305":     "TLS_DHE_RSA_WITH_CHACHA20_POLY1305_SHA256",
	"ECDHE-ECDSA-AES128-SHA256":     "TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA256",
	"ECDHE-RSA-AES128-SHA256":       "TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256",
	"ECDHE-ECDSA-AES128-SHA":        "TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA",
	"ECDHE-RSA-AES128-SHA":          "TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA",
	"ECDHE-ECDSA-AES256-SHA384":     "TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA384",
	"ECDHE-RSA-AES256-SHA384":       "TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA384",
	"ECDHE-ECDSA-AES256-SHA":        "TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA",
	"ECDHE-RSA-AES256-SHA":          "TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA",
	"DHE-RSA-AES128-SHA256":         "TLS_DHE_RSA_WITH_AES_128_CBC_SHA256",
	"DHE-RSA-AES256-SHA256":         "TLS_DHE_RSA_WITH_AES_256_CBC_SHA256",
	"AES128-GCM-SHA256":             "TLS_RSA_WITH_AES_128_GCM_SHA256",
	"AES256-GCM-SHA384":             "TLS_RSA_WITH_AES_256_GCM_SHA384",
	"AES128-SHA256":                 "TLS_RSA_WITH_AES_128_CBC_SHA256",
	"AES256-SHA256":                 "TLS_RSA_WITH_AES_256_CBC_SHA256",
	"AES128-SHA":                    "TLS_RSA_WITH_AES_128_CBC_SHA",
	"AES256-SHA":                    "TLS_RSA_WITH_AES_256_CBC_SHA",
	"DES-CBC3-SHA":                  "TLS_RSA_WITH_3DES_EDE_CBC_SHA",
}

// GetAPIServerTLSProfile retrieves the TLS security profile from the OpenShift APIServer resource.
// It returns Intermediate for an unset or unrecognized profile. Groups are
// retained only when TLSGroupPreferences is enabled for the current cluster
// version; if that status cannot be determined, groups are left unset so Go
// uses its defaults.
func GetAPIServerTLSProfile(ctx context.Context, cl client.Client) (*configv1.TLSProfileSpec, error) {
	// If running in unit test mode, return default Intermediate profile
	if val, ok := os.LookupEnv(UnitTestEnvVar); ok && val == "true" {
		return profileWithoutGroups(configv1.TLSProfiles[configv1.TLSProfileIntermediateType]), nil
	}

	// On non-OpenShift clusters, APIServer resource doesn't exist
	// Return default Intermediate profile
	if !DeployOnOCP() {
		return profileWithoutGroups(configv1.TLSProfiles[configv1.TLSProfileIntermediateType]), nil
	}

	apiServer := &configv1.APIServer{}
	err := cl.Get(ctx, types.NamespacedName{Name: "cluster"}, apiServer)
	if err != nil {
		return nil, fmt.Errorf("failed to get APIServer resource: %w", err)
	}

	var profile *configv1.TLSProfileSpec

	// If no TLS profile is set, use the default (Intermediate).
	if apiServer.Spec.TLSSecurityProfile == nil {
		profile = configv1.TLSProfiles[configv1.TLSProfileIntermediateType]
	} else {
		selectedProfile := apiServer.Spec.TLSSecurityProfile

		// For predefined profiles (Old, Intermediate, Modern), use the map.
		if profileSpec, ok := configv1.TLSProfiles[selectedProfile.Type]; ok {
			profile = profileSpec
		} else if selectedProfile.Type == configv1.TLSProfileCustomType && selectedProfile.Custom != nil {
			// For custom profile, use the inline spec.
			profile = &selectedProfile.Custom.TLSProfileSpec
		} else {
			// Fall back to Intermediate for an unexpected profile value.
			profile = configv1.TLSProfiles[configv1.TLSProfileIntermediateType]
		}
	}

	// Do not mutate the shared predefined profile values in configv1.TLSProfiles.
	profileCopy := *profile
	if len(profileCopy.Groups) == 0 {
		return &profileCopy, nil
	}

	enabled, known, err := tlsGroupPreferencesEnabled(ctx, cl)
	if err != nil {
		log.FromContext(ctx).Error(err, "Unable to read TLSGroupPreferences status; using Go TLS group defaults")
		profileCopy.Groups = nil
		return &profileCopy, fmt.Errorf("failed to read TLSGroupPreferences status: %w", err)
	}
	if !known {
		log.FromContext(ctx).Info("TLSGroupPreferences status is unavailable for current cluster version; using Go TLS group defaults")
		profileCopy.Groups = nil
	} else if !enabled {
		profileCopy.Groups = nil
	}

	return &profileCopy, nil
}

// DefaultTLSProfile returns the existing safe TLS fallback used when the
// APIServer profile cannot be read. Groups remain unset to use Go defaults.
func DefaultTLSProfile() *configv1.TLSProfileSpec {
	profile := DefaultTLSProfileForConfigMap()
	profile.Ciphers = append(profile.Ciphers,
		"DHE-RSA-AES128-GCM-SHA256",
		"DHE-RSA-AES256-GCM-SHA384",
	)
	return profile
}

// DefaultTLSProfileForConfigMap returns the TLS fallback for a ConfigMap that
// must be created before the APIServer profile is readable. It omits DHE
// cipher suites, which RFC 10015 prohibits for TLS 1.2.
func DefaultTLSProfileForConfigMap() *configv1.TLSProfileSpec {
	return &configv1.TLSProfileSpec{
		MinTLSVersion: configv1.VersionTLS12,
		Ciphers: []string{
			"TLS_AES_128_GCM_SHA256",
			"TLS_AES_256_GCM_SHA384",
			"TLS_CHACHA20_POLY1305_SHA256",
			"ECDHE-ECDSA-AES128-GCM-SHA256",
			"ECDHE-RSA-AES128-GCM-SHA256",
			"ECDHE-ECDSA-AES256-GCM-SHA384",
			"ECDHE-RSA-AES256-GCM-SHA384",
			"ECDHE-ECDSA-CHACHA20-POLY1305",
			"ECDHE-RSA-CHACHA20-POLY1305",
		},
	}
}

func profileWithoutGroups(profile *configv1.TLSProfileSpec) *configv1.TLSProfileSpec {
	profileCopy := *profile
	profileCopy.Groups = nil
	return &profileCopy
}

func tlsGroupPreferencesEnabled(ctx context.Context, cl client.Client) (enabled, known bool, err error) {
	clusterVersion := &configv1.ClusterVersion{}
	if err := cl.Get(ctx, types.NamespacedName{Name: "version"}, clusterVersion); err != nil {
		if errors.IsNotFound(err) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("failed to get ClusterVersion for TLSGroupPreferences status: %w", err)
	}
	if len(clusterVersion.Status.History) == 0 || clusterVersion.Status.History[0].Version == "" {
		return false, false, nil
	}
	currentVersion := clusterVersion.Status.History[0].Version

	featureGate := &configv1.FeatureGate{}
	if err := cl.Get(ctx, types.NamespacedName{Name: "cluster"}, featureGate); err != nil {
		if errors.IsNotFound(err) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("failed to get FeatureGate status for TLSGroupPreferences: %w", err)
	}

	for _, versionGates := range featureGate.Status.FeatureGates {
		if versionGates.Version != currentVersion {
			continue
		}

		enabled := containsFeatureGate(versionGates.Enabled, "TLSGroupPreferences")
		disabled := containsFeatureGate(versionGates.Disabled, "TLSGroupPreferences")
		if enabled == disabled {
			return false, false, nil
		}
		return enabled, true, nil
	}

	return false, false, nil
}

func containsFeatureGate(gates []configv1.FeatureGateAttributes, name configv1.FeatureGateName) bool {
	for _, gate := range gates {
		if gate.Name == name {
			return true
		}
	}
	return false
}

// ConvertCipherSuitesToIANA converts cipher suite names from OpenSSL format to IANA format.
// Returns an error if any cipher is not found in the lookup table.
func ConvertCipherSuitesToIANA(ciphers []string) ([]string, error) {
	ianaCiphers := make([]string, 0, len(ciphers))

	for _, cipher := range ciphers {
		ianaCipher, ok := opensslToIANACipherMap[cipher]
		if !ok {
			return nil, fmt.Errorf("unknown cipher suite: %s", cipher)
		}
		ianaCiphers = append(ianaCiphers, ianaCipher)
	}

	return ianaCiphers, nil
}

// ConvertTLSVersion converts OpenShift TLSProtocolVersion string to crypto/tls uint16 constant.
// Returns tls.VersionTLS12 as default if the version string is not recognized.
func ConvertTLSVersion(version configv1.TLSProtocolVersion) uint16 {
	switch version {
	case configv1.VersionTLS10:
		return tls.VersionTLS10
	case configv1.VersionTLS11:
		return tls.VersionTLS11
	case configv1.VersionTLS12:
		return tls.VersionTLS12
	case configv1.VersionTLS13:
		return tls.VersionTLS13
	default:
		// Default to TLS 1.2 for safety
		return tls.VersionTLS12
	}
}

// ConvertTLSGroups converts OpenShift TLS group names to crypto/tls CurveIDs.
// Unknown groups are returned in unsupportedGroups and ignored when at least
// one supported group remains. In FIPS mode, X25519 and X25519MLKEM768 are
// filtered because they are not allowed by the Go FIPS TLS implementation or
// the OpenShift TLS profile contract, respectively. An omitted group list
// returns nil preferences so crypto/tls retains its defaults. A non-empty list
// with no usable groups returns an error rather than reverting to those defaults.
func ConvertTLSGroups(
	groups []configv1.TLSGroup,
	fipsMode bool,
) (curvePreferences []tls.CurveID, unsupportedGroups, fipsFilteredGroups []configv1.TLSGroup, err error) {
	if len(groups) == 0 {
		return nil, nil, nil, nil
	}

	groupIDs := map[configv1.TLSGroup]tls.CurveID{
		configv1.TLSGroupX25519:             tls.X25519,
		configv1.TLSGroupSecP256r1:          tls.CurveP256,
		configv1.TLSGroupSecP384r1:          tls.CurveP384,
		configv1.TLSGroupSecP521r1:          tls.CurveP521,
		configv1.TLSGroupX25519MLKEM768:     tls.X25519MLKEM768,
		configv1.TLSGroupSecP256r1MLKEM768:  tls.SecP256r1MLKEM768,
		configv1.TLSGroupSecP384r1MLKEM1024: tls.SecP384r1MLKEM1024,
	}

	for _, group := range groups {
		curveID, supported := groupIDs[group]
		if !supported {
			unsupportedGroups = append(unsupportedGroups, group)
			continue
		}

		// OpenShift's TLS profile API explicitly marks the X25519MLKEM768
		// hybrid group as not FIPS-approved. The Go FIPS TLS policy also
		// excludes plain X25519. Keep the other hybrid groups, which are in
		// Go's allowed FIPS curve list.
		if fipsMode && (group == configv1.TLSGroupX25519 || group == configv1.TLSGroupX25519MLKEM768) {
			fipsFilteredGroups = append(fipsFilteredGroups, group)
			continue
		}

		curvePreferences = append(curvePreferences, curveID)
	}

	if len(curvePreferences) == 0 {
		return nil, unsupportedGroups, fipsFilteredGroups,
			fmt.Errorf("configured TLS groups %v contain no supported groups (FIPS mode: %t)", groups, fipsMode)
	}

	return curvePreferences, unsupportedGroups, fipsFilteredGroups, nil
}

// WebhookTLSConfigOption converts an OpenShift TLS profile into a webhook TLS
// option. The configured group list is an allowed set; Go applies its own
// preference order. A nil group list leaves CurvePreferences unset.
func WebhookTLSConfigOption(
	profile *configv1.TLSProfileSpec,
	fipsMode bool,
) (option func(*tls.Config), curvePreferences []tls.CurveID, unsupportedGroups, fipsFilteredGroups []configv1.TLSGroup, err error) {
	if profile == nil {
		return nil, nil, nil, nil, fmt.Errorf("TLS profile is nil")
	}

	curvePreferences, unsupportedGroups, fipsFilteredGroups, err = ConvertTLSGroups(profile.Groups, fipsMode)
	if err != nil {
		return nil, nil, unsupportedGroups, fipsFilteredGroups, err
	}

	minTLSVersion := ConvertTLSVersion(profile.MinTLSVersion)
	cipherSuites := ConvertCipherSuites(profile.Ciphers)
	option = func(config *tls.Config) {
		config.MinVersion = minTLSVersion
		config.CurvePreferences = curvePreferences
		// Only set CipherSuites for TLS <= 1.2; TLS 1.3 suites are managed by Go.
		if minTLSVersion < tls.VersionTLS13 && len(cipherSuites) > 0 {
			config.CipherSuites = cipherSuites
		}
	}

	return option, curvePreferences, unsupportedGroups, fipsFilteredGroups, nil
}

// ConvertCipherSuites converts OpenShift cipher suite names (OpenSSL format) to crypto/tls uint16 constants.
// TLS 1.3 cipher suites are managed automatically by Go and cannot be configured, so they are filtered out.
// Only returns cipher suites applicable to TLS ≤ 1.2.
func ConvertCipherSuites(cipherNames []string) []uint16 {
	// Mapping from OpenSSL cipher names to crypto/tls constants
	// Only includes cipher suites that exist in Go's crypto/tls package
	cipherMap := map[string]uint16{
		// TLS 1.2 ECDHE ciphers (GCM and ChaCha20)
		"ECDHE-RSA-AES128-GCM-SHA256":   tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		"ECDHE-RSA-AES256-GCM-SHA384":   tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		"ECDHE-ECDSA-AES128-GCM-SHA256": tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
		"ECDHE-ECDSA-AES256-GCM-SHA384": tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		"ECDHE-RSA-CHACHA20-POLY1305":   tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		"ECDHE-ECDSA-CHACHA20-POLY1305": tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,

		// TLS 1.2 ECDHE ciphers (CBC)
		"ECDHE-RSA-AES128-SHA256":   tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256,
		"ECDHE-RSA-AES128-SHA":      tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
		"ECDHE-ECDSA-AES128-SHA256": tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA256,
		"ECDHE-ECDSA-AES128-SHA":    tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
		"ECDHE-RSA-AES256-SHA":      tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
		"ECDHE-ECDSA-AES256-SHA":    tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,

		// RSA ciphers
		"AES128-GCM-SHA256": tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
		"AES256-GCM-SHA384": tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
		"AES128-SHA256":     tls.TLS_RSA_WITH_AES_128_CBC_SHA256,
		"AES128-SHA":        tls.TLS_RSA_WITH_AES_128_CBC_SHA,
		"AES256-SHA":        tls.TLS_RSA_WITH_AES_256_CBC_SHA,
		"DES-CBC3-SHA":      tls.TLS_RSA_WITH_3DES_EDE_CBC_SHA,
	}

	var result []uint16
	for _, name := range cipherNames {
		// Skip TLS 1.3 cipher suites (they start with TLS_ prefix and are auto-managed)
		if len(name) > 4 && name[:4] == "TLS_" {
			continue
		}

		if cipher, ok := cipherMap[name]; ok {
			result = append(result, cipher)
		}
		// Silently skip unsupported cipher suites - Go may not support all OpenSSL ciphers
	}

	return result
}
