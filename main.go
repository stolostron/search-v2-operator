/*
Copyright 2022.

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

package main

import (
	"context"
	"flag"
	"os"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	"k8s.io/client-go/dynamic"
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	monitorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	searchv1alpha1 "github.com/stolostron/search-v2-operator/api/v1alpha1"
	"github.com/stolostron/search-v2-operator/controllers"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	//+kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(searchv1alpha1.AddToScheme(scheme))
	utilruntime.Must(monitorv1.AddToScheme(scheme))
	utilruntime.Must(clusterv1.AddToScheme(scheme))
	utilruntime.Must(addonv1alpha1.AddToScheme(scheme))
	utilruntime.Must(admissionv1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	watchNs := os.Getenv("WATCH_NAMESPACE")
	cacheOpts := newCacheOptions(watchNs)

	config := ctrl.GetConfigOrDie()
	dynClient, err := dynamic.NewForConfig(config)
	if err != nil {
		setupLog.Error(err, "Unable to create kubernetes dynamic client.")
		os.Exit(1)
	}

	// A Get or List on these unWatched resources initializes a cache so Gets and Lists can query the local cache.
	// Disable for these resources to save on memory, especially resources observed in high quanitity scale environments.
	disableFor := []client.Object{
		&addonv1alpha1.ClusterManagementAddOn{},
		&rbacv1.ClusterRole{},
		&rbacv1.ClusterRoleBinding{},
		&monitorv1.ServiceMonitor{},
		&corev1.PersistentVolumeClaim{},
		&monitorv1.PrometheusRule{},
		&corev1.Service{},
		&corev1.ServiceAccount{},
	}

	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:  scheme,
		Metrics: server.Options{BindAddress: metricsAddr},
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    9443,
			TLSOpts: controllers.GetWebhookTLSOpts(context.Background(), dynClient),
		}),
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		Cache:                  cacheOpts,
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: disableFor,
			},
		},
		LeaderElectionID: "b648e39a.open-cluster-management.io",
	})

	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if err = (&controllers.SearchReconciler{
		Client: mgr.GetClient(),
		// Uncached reader for the customer-provided external PostgreSQL Secret:
		// the Secret cache transform strips Data and StringData.
		APIReader:     mgr.GetAPIReader(),
		DynamicClient: dynClient,
		Scheme:        mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Search")
		os.Exit(1)
	}
	if err = (&searchv1alpha1.CollectorConfig{}).SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "CollectorConfig")
		os.Exit(1)
	}
	//+kubebuilder:scaffold:builder

	// Namespace is intentionally left unset — WATCH_NAMESPACE/POD_NAMESPACE are not reliably set
	// in real deployments, so the seeder discovers its namespace from the live Search CR instead.
	if err := mgr.Add(&controllers.IntegrationCollectorConfigSeeder{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}); err != nil {
		setupLog.Error(err, "unable to add integration CollectorConfig seeder")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()
	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
