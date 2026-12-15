// Copyright Contributors to the Open Cluster Management project

/*
Copyright 2021.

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
	"os"
	"path/filepath"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	hiveconfig "github.com/openshift/hive/apis/hive/v1"

	operatorsapiv2 "github.com/operator-framework/api/pkg/operators/v2"
	admissionregistration "k8s.io/api/admissionregistration/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	olmv1 "github.com/operator-framework/api/pkg/operators/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	apiregistrationv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"
	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	ocmclusterv1 "open-cluster-management.io/api/cluster/v1"
	clustermanager "open-cluster-management.io/api/operator/v1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "github.com/stolostron/backplane-operator/api/v1"
	"github.com/stolostron/backplane-operator/pkg/overrides"
	"github.com/stolostron/backplane-operator/pkg/status"
	"github.com/stolostron/backplane-operator/pkg/utils"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Controller Suite")
}

var k8sClient client.Client
var testEnv *envtest.Environment
var ctx context.Context
var cancel context.CancelFunc
var reconciler MultiClusterEngineReconciler

// addToSchemeIgnoringDuplicate wraps scheme registration to handle conflicts between envtest's
// unstructured CRD registrations and controller-runtime v0.23.1's typed admission API requirements.
// When both register the same GVK, runtime.Scheme panics with "Double registration". We ignore this
// specific panic because the manager uses a separate scheme (mgrScheme) with only typed registrations.
func addToSchemeIgnoringDuplicate(addToScheme func(*runtime.Scheme) error, s *runtime.Scheme) (err error) {
	defer func() {
		if r := recover(); r != nil {
			errStr := fmt.Sprintf("%v", r)
			if strings.Contains(errStr, "Double registration") {
				err = nil
				return
			}
			panic(r) // Re-panic if it's a different error
		}
	}()
	return addToScheme(s)
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	// SetupSignalHandler can only be called once, so we'll save the
	// context it returns and reuse it each time we start a new
	// manager.
	ctx, cancel = context.WithCancel(context.Background())

	By("bootstrap test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "config", "crd", "bases"),
			filepath.Join("..", "pkg", "templates", "crds", "cluster-api"),
			filepath.Join("..", "pkg", "templates", "crds", "cluster-api-provider-aws"),
			filepath.Join("..", "pkg", "templates", "crds", "cluster-api-provider-metal3"),
			filepath.Join("..", "pkg", "templates", "crds", "cluster-api-provider-openshift-assisted"),
			filepath.Join("..", "pkg", "templates", "crds", "cluster-lifecycle"),
			filepath.Join("..", "pkg", "templates", "crds", "cluster-manager"),
			filepath.Join("..", "pkg", "templates", "crds", "cluster-proxy-addon"),
			filepath.Join("..", "pkg", "templates", "crds", "discovery-operator"),
			filepath.Join("..", "pkg", "templates", "crds", "foundation"),
			filepath.Join("..", "pkg", "templates", "crds", "hive-operator"),
			filepath.Join("..", "pkg", "templates", "crds", "internal"),
			filepath.Join("..", "hack", "unit-test-crds"),
		},
		CRDInstallOptions: envtest.CRDInstallOptions{
			CleanUpAfterUse: true,
		},
		ErrorIfCRDPathMissing: true,
	}

	cfg, err := testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	err = addToSchemeIgnoringDuplicate(v1.AddToScheme, scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = addToSchemeIgnoringDuplicate(scheme.AddToScheme, scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = addToSchemeIgnoringDuplicate(apiregistrationv1.AddToScheme, scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	Expect(addToSchemeIgnoringDuplicate(operatorsapiv2.AddToScheme, scheme.Scheme)).Should(Succeed())

	err = addToSchemeIgnoringDuplicate(admissionregistration.AddToScheme, scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = addToSchemeIgnoringDuplicate(networkingv1.AddToScheme, scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = addToSchemeIgnoringDuplicate(apixv1.AddToScheme, scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = addToSchemeIgnoringDuplicate(hiveconfig.AddToScheme, scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	Expect(addToSchemeIgnoringDuplicate(olmv1.AddToScheme, scheme.Scheme)).Should(Succeed())

	err = addToSchemeIgnoringDuplicate(clustermanager.AddToScheme, scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = addToSchemeIgnoringDuplicate(monitoringv1.AddToScheme, scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = addToSchemeIgnoringDuplicate(configv1.AddToScheme, scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = addToSchemeIgnoringDuplicate(operatorv1.AddToScheme, scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	err = os.Setenv("POD_NAMESPACE", "default")
	Expect(err).NotTo(HaveOccurred())

	err = os.Setenv("DIRECTORY_OVERRIDE", "../")
	Expect(err).NotTo(HaveOccurred())

	err = os.Setenv("UNIT_TEST", "true")
	Expect(err).NotTo(HaveOccurred())

	for _, v := range utils.GetTestImages() {
		key := fmt.Sprintf("OPERAND_IMAGE_%s", strings.ToUpper(v))
		err := os.Setenv(key, "quay.io/test/test:test")
		Expect(err).NotTo(HaveOccurred())
	}
	//+kubebuilder:scaffold:scheme

	// Create a fresh scheme for the manager with typed registrations only
	// This avoids conflicts with unstructured CRD registrations from envtest
	mgrScheme := runtime.NewScheme()
	err = v1.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = scheme.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = apiregistrationv1.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = operatorsapiv2.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = admissionregistration.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = networkingv1.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = apixv1.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = hiveconfig.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = olmv1.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = addonv1alpha1.Install(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	// Register typed ClusterManager - this is critical for controller watches
	err = clustermanager.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = monitoringv1.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = configv1.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())
	err = operatorv1.AddToScheme(mgrScheme)
	Expect(err).NotTo(HaveOccurred())

	Expect(ocmclusterv1.AddToScheme(mgrScheme)).To(Succeed())
	k8sClient, err = client.New(cfg, client.Options{Scheme: mgrScheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	k8sManager, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: mgrScheme,
		Metrics: metricsserver.Options{
			BindAddress: "0",
		},
		HealthProbeBindAddress: "0",
	})
	Expect(err).ToNot(HaveOccurred())

	upgradeableCondition, _ := utils.NewOperatorCondition(k8sClient, operatorsapiv2.Upgradeable)
	Expect(err).ToNot(HaveOccurred())
	reconciler = MultiClusterEngineReconciler{
		Client:          k8sManager.GetClient(),
		Scheme:          k8sManager.GetScheme(),
		StatusManager:   &status.StatusTracker{Client: k8sManager.GetClient()},
		Recorder:        &record.FakeRecorder{}, // nil Events channel discards events instead of blocking
		UpgradeableCond: upgradeableCondition,
	}

	// Initialize CacheSpec with image overrides from environment variables
	imageOverrides := overrides.GetOverridesFromEnv(overrides.OperandImagePrefix)
	if len(imageOverrides) == 0 {
		imageOverrides = overrides.GetOverridesFromEnv(overrides.OSBSImagePrefix)
	}
	reconciler.CacheSpec.ImageOverrides = imageOverrides

	err = (reconciler).SetupWithManager(k8sManager)
	Expect(err).ToNot(HaveOccurred())
	capoaRegistrationReconciler := CAPOATenantRegistrationReconciler{
		Client:   k8sManager.GetClient(),
		Recorder: &record.FakeRecorder{},
	}
	err = capoaRegistrationReconciler.SetupWithManager(k8sManager)
	Expect(err).ToNot(HaveOccurred())

	go func() {
		// For explanation of GinkgoRecover in a go routine, see
		// https://onsi.github.io/ginkgo/#mental-model-how-ginkgo-handles-failure
		defer GinkgoRecover()
		err = k8sManager.Start(ctx)
		Expect(err).ToNot(HaveOccurred())
	}()
})

var _ = AfterSuite(func() {
	err := os.Unsetenv("OPERAND_IMAGE_TEST_IMAGE")
	Expect(err).NotTo(HaveOccurred())
	err = os.Unsetenv("POD_NAMESPACE")
	Expect(err).NotTo(HaveOccurred())
	err = os.Unsetenv("UNIT_TEST")
	Expect(err).NotTo(HaveOccurred())
	err = os.Unsetenv("DIRECTORY_OVERRIDE")
	Expect(err).NotTo(HaveOccurred())

	cancel()
	By("tearing down the test environment")

	err = testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())

})
