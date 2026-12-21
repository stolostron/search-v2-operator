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

package controllers

import (
	"context"
	stderrors "errors"
	"os"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/stolostron/search-v2-operator/addon"
	searchv1alpha1 "github.com/stolostron/search-v2-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// SearchReconciler reconciles a Search object
type SearchReconciler struct {
	client.Client
	Scheme        *runtime.Scheme
	context       context.Context
	DynamicClient dynamic.Interface

	// APIReader bypasses the Secret cache, which strips credential data.
	APIReader client.Reader

	externalDBCache externalDBValidationCache

	// Optional connection validator for unit tests.
	validateExternalDBConn func(context.Context, *ExternalDBConfig) error
}

const (
	searchFinalizer = "search.open-cluster-management.io/finalizer"
	OperatorName    = "search-v2-operator"
)

var (
	log       = logf.Log.WithName("searchoperator")
	once      sync.Once
	cleanOnce sync.Once
)

//+kubebuilder:rbac:groups=*,resources=*,verbs=list;get;watch
//+kubebuilder:rbac:groups="",resources=secrets;serviceaccounts;services,verbs=create;get;list;watch;patch;update;delete
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;update
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=create;delete;get;list;patch;update;watch
// 'bind' on the pre-provisioned search-api and search-collector ClusterRoles lets the
// operator create their ClusterRoleBindings without holding 'impersonate' or wildcard read.
// Both ClusterRoles are static manifests; the operator never creates or updates them.
// The operator resolves the actual ClusterRole name at runtime via getAPIClusterRoleName() /
// getCollectorClusterRoleName(), which read OPERATOR_ORG and OPERATOR_CHART env vars.
// In Helm deployments the ClusterRoles carry an org:chart: prefix so resourceNames cannot
// be set statically here. 'bind' on clusterroles without resourceNames is intentional and
// safe — 'bind' only allows creating a ClusterRoleBinding that references an existing role;
// it does not grant the permissions that role contains.
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings;clusterroles;clusterrolebindings,verbs=create;get;list;update;delete
//+kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;create;update;patch;watch
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=create;delete;get;list
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=prometheusrules,verbs=create;get;update
//+kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
//+kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=get;create
//+kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests;certificatesigningrequests/approval,verbs=get;list;watch;create;update
//+kubebuilder:rbac:groups=certificates.k8s.io,resources=signers,verbs=approve
//+kubebuilder:rbac:groups=addon.open-cluster-management.io,resources=addondeploymentconfigs;clustermanagementaddons;managedclusteraddons,verbs=create;get;list;delete;update
//+kubebuilder:rbac:groups=addon.open-cluster-management.io,resources=managedclusteraddons/finalizers;clustermanagementaddons/finalizers;managedclusteraddons/finalizers,verbs=update
//+kubebuilder:rbac:groups=addon.open-cluster-management.io,resources=managedclusteraddons/status;clustermanagementaddons/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=authentication.open-cluster-management.io,resources=managedserviceaccounts,verbs=create;get;delete
//+kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=managedclusters,verbs=get;list;watch
//+kubebuilder:rbac:groups=operator.open-cluster-management.io,resources=multiclusterglobalhubs;multiclusterhubs,verbs=get;list
//+kubebuilder:rbac:groups=proxy.open-cluster-management.io,resources=clusterstatuses/aggregator,verbs=create;get
//+kubebuilder:rbac:groups=rbac.open-cluster-management.io,resources=clusterpermissions,verbs=create;get;delete
//+kubebuilder:rbac:groups=search.open-cluster-management.io,resources=searches,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=search.open-cluster-management.io,resources=searches/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=search.open-cluster-management.io,resources=searches/finalizers,verbs=update
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingwebhookconfigurations,verbs=get;update;patch
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=create;get;list;watch;update;patch;delete
//+kubebuilder:rbac:groups=search.open-cluster-management.io,resources=collectorconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=search.open-cluster-management.io,resources=collectorconfigs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=work.open-cluster-management.io,resources=manifestworks,verbs=create;delete;get;list;patch
//+kubebuilder:rbac:groups=multicluster.openshift.io,resources=multiclusterengines,verbs=get;list

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.10.0/pkg/reconcile
func (r *SearchReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log.V(2).Info("Reconciling from search-v2-operator for ", req.Name, req.Namespace)
	r.context = ctx
	instance := &searchv1alpha1.Search{}
	err := r.Client.Get(ctx, types.NamespacedName{Name: OperatorName, Namespace: req.Namespace}, instance) //nolint:staticcheck // "could remove embedded field 'Client' from selector
	if err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	// Start the addon framework part of search controller.
	// This is in charge of approving CertificateSigningRequest for managed clusters.
	once.Do(func() {
		addon.CreateAddonOnce(ctx, instance)
	})

	// Update status
	if strings.HasPrefix(req.Name, "Pod/") {
		podName := strings.Split(req.Name, "/")[1]
		log.V(2).Info("Received reconcile for pod", "Updating status for pod ", podName)
		err := r.updateStatus(ctx, instance, podName)
		return ctrl.Result{}, err
	}
	// Setup finalizers and permit search deletion irrespective of search-pause annotation - ACM-15203
	deleted, err := r.setFinalizer(ctx, instance)
	if err != nil || deleted {
		if deleted {
			log.V(2).Info("Search Instance deleted, requeue request")
		} else {
			log.V(2).Info("Error setting Finalizer, requeue request ", "error", err.Error())
		}
		return ctrl.Result{}, err
	}
	// Do not reconcile objects if this instance of search is labeled "paused"
	if IsPaused(instance.GetAnnotations()) {
		log.Info("Reconciliation is paused because the annotation 'search-pause: true' was found.")
		return ctrl.Result{}, nil
	}

	if instance.Spec.DBStorage.StorageClassName != "" {
		if err := r.createPVC(ctx, instance); err != nil {
			log.Info("Persistent Volume Claim is not ready yet, retrying in 10 seconds")
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
	}
	result, err := r.createSearchServiceAccount(ctx, r.SearchAPIServiceAccount(instance))
	if result != nil {
		log.Error(err, "SearchAPIServiceAccount setup failed")
		return *result, err
	}
	postgresSA, err := r.SearchPostgresServiceAccount(instance)
	if err != nil {
		log.Error(err, "SearchPostgresServiceAccount build failed")
		return ctrl.Result{}, err
	}
	result, err = r.createSearchServiceAccount(ctx, postgresSA)
	if result != nil {
		log.Error(err, "SearchPostgresServiceAccount setup failed")
		return *result, err
	}
	indexerSA, err := r.SearchIndexerServiceAccount(instance)
	if err != nil {
		log.Error(err, "SearchIndexerServiceAccount build failed")
		return ctrl.Result{}, err
	}
	result, err = r.createSearchServiceAccount(ctx, indexerSA)
	if result != nil {
		log.Error(err, "SearchIndexerServiceAccount setup failed")
		return *result, err
	}
	result, err = r.createSearchServiceAccount(ctx, r.SearchCollectorServiceAccount(instance))
	if result != nil {
		log.Error(err, "SearchCollectorServiceAccount setup failed")
		return *result, err
	}
	// "search-api" and "search-collector" ClusterRoles are pre-provisioned as static
	// manifests and must exist before the operator starts.  Only their ClusterRoleBindings
	// are reconciled here.
	result, err = r.createUpdateRoles(ctx, r.IndexerClusterRole(instance))
	if result != nil {
		log.Error(err, "IndexerClusterRole setup failed")
		return *result, err
	}
	result, err = r.createUpdateRoles(ctx, r.AddonClusterRole(instance))
	if result != nil {
		log.Error(err, "AddonClusterRole setup failed")
		return *result, err
	}
	result, err = r.createUpdateRoles(ctx, r.GlobalSearchUserClusterRole(instance))
	if result != nil {
		log.Error(err, "GlobalSearchUserClusterRole setup failed")
		return *result, err
	}
	result, err = r.createRoleBinding(ctx, r.APIClusterRoleBinding(instance))
	if result != nil {
		log.Error(err, "APIClusterRoleBinding setup failed")
		return *result, err
	}
	result, err = r.createRoleBinding(ctx, r.CollectorClusterRoleBinding(instance))
	if result != nil {
		log.Error(err, "CollectorClusterRoleBinding setup failed")
		return *result, err
	}
	result, err = r.createRoleBinding(ctx, r.IndexerClusterRoleBinding(instance))
	if result != nil {
		log.Error(err, "IndexerClusterRoleBinding setup failed")
		return *result, err
	}
	if err := r.ensureWebhookCAInjection(ctx); err != nil {
		log.Error(err, "Failed to ensure webhook CA injection annotation")
		// Non-fatal — continue reconciliation, the webhook may already have the annotation.
	}
	// Built-in integration CollectorConfigs are seeded once at operator startup by
	// IntegrationCollectorConfigSeeder (see main.go), not on every reconcile — see
	// docs/ARCHITECTURE.md for why.
	result, err = r.createOrUpdateMergedCollectorConfig(ctx, instance)
	if result != nil {
		log.Error(err, "Merged CollectorConfig setup failed")
		return *result, err
	}
	result, err = r.createDatabaseSecret(ctx, r.PGSecret(instance))
	if result != nil {
		log.Error(err, "Postgres Secret setup failed")
		return *result, err
	}
	result, err = r.createDatabaseSecret(ctx, r.APIReadonlySecret(instance))
	if result != nil {
		log.Error(err, "Postgres API readonly Secret setup failed")
		return *result, err
	}
	result, err = r.createDatabaseSecret(ctx, r.MCPReadonlySecret(instance))
	if result != nil {
		log.Error(err, "Postgres MCP readonly Secret setup failed")
		return *result, err
	}
	result, err = r.createService(ctx, r.PGService(instance))
	if result != nil {
		log.Error(err, "Postgres Service setup failed")
		return *result, err
	}
	// Create/update the postgres ConfigMap before the Deployment so that
	// UpdatePostgresConfigmap can merge custom-postgresql.conf into postgresql.conf
	// and rollout the pod in the event of a changed config hash.
	pgTLS := r.getPostgresTLSConfig(ctx)
	pgConfigMap := r.PostgresConfigmap(instance, pgTLS)
	result, err = r.createOrUpdateConfigMap(ctx, pgConfigMap)
	if result != nil {
		log.Error(err, "Postgres configmap setup failed")
		return *result, err
	}
	// pgConfigMap.Data["postgresql.conf"] now contains the merged result
	pgConfigHash := postgresConfigHash(pgConfigMap.Data)

	result, err = r.createOrUpdateDeployment(ctx, r.PGDeployment(instance, pgConfigHash))
	if result != nil {
		log.Error(err, "Postgres Deployment setup failed")
		return *result, err
	}

	result, err = r.createService(ctx, r.IndexerService(instance))
	if result != nil {
		log.Error(err, "Indexer Service setup failed")
		return *result, err
	}
	result, err = r.createService(ctx, r.APIService(instance))
	if result != nil {
		log.Error(err, "API Service setup failed")
		return *result, err
	}
	result, err = r.createService(ctx, r.CollectorService(instance))
	if result != nil {
		log.Error(err, "Collector Service setup failed")
	}
	result, err = r.createServiceMonitor(ctx, r.ServiceMonitor(instance, "search-indexer", instance.Namespace))
	if result != nil {
		log.Error(err, "ServiceMonitor setup failed for search-indexer")
		return *result, err
	}
	result, err = r.createServiceMonitor(ctx, r.ServiceMonitor(instance, "search-api", instance.Namespace))
	if result != nil {
		log.Error(err, "ServiceMonitor setup failed for search-api")
		return *result, err
	}
	result, err = r.createServiceMonitor(ctx, r.CollectorServiceMonitor(instance, "search-collector", instance.Namespace))
	if result != nil {
		log.Error(err, "ServiceMonitor setup failed for search-collector")
		return *result, err
	}

	tlsEnvVars := r.getTLSEnvVars(ctx)
	result, err = r.createOrUpdateDeployment(ctx, r.CollectorDeployment(ctx, instance, tlsEnvVars))
	if result != nil {
		log.Error(err, "Collector Deployment  setup failed")
		return *result, err
	}
	externalDB, externalDBErr := r.validateExternalPostgres(ctx, instance)
	externalDBStatusErr := r.reportExternalDBStatus(ctx, instance, externalDB, externalDBErr)
	if externalDBErr != nil {
		log.Error(externalDBErr, "External PostgreSQL validation failed; skipping Search database switch")
	} else {
		result, err = r.createOrUpdateDeployment(ctx, r.IndexerDeployment(instance, tlsEnvVars, externalDB))
		if result != nil {
			log.Error(err, "Indexer Deployment  setup failed")
			return *result, err
		}
		result, err = r.createOrUpdateDeployment(ctx, r.APIDeployment(instance, tlsEnvVars, externalDB))
		if result != nil {
			log.Error(err, "API Deployment  setup failed")
			return *result, err
		}
	}
	result, err = r.reconcileNetworkPolicies(ctx, instance)
	if result != nil {
		log.Error(err, "NetworkPolicy setup failed")
		return *result, err
	}
	result, err = r.createConfigMap(ctx, r.IndexerConfigmap(instance))
	if result != nil {
		log.Error(err, "Indexer configmap  setup failed")
		return *result, err
	}
	result, err = r.createConfigMap(ctx, r.IndexerValidationConfigmap(instance))
	if result != nil {
		log.Error(err, "Indexer validation configmap setup failed")
		return *result, err
	}
	result, err = r.createConfigMap(ctx, r.SearchCACert(instance))
	if result != nil {
		log.Error(err, "Search CACert setup failed")
		return *result, err
	}

	result, err = r.reconcileGlobalSearch(ctx, instance)
	if err != nil {
		log.Error(err, "Global Search setup failed")
		return *result, err
	}
	result, err = r.addEnvToSearchAPI(ctx, instance)
	if err != nil {
		log.Error(err, "Adding HUB_NAME env to search api deployment failed")
		return *result, err
	}

	result, err = r.reconcileFineGrainedRBACConfiguration(ctx, instance)
	if err != nil {
		log.Error(err, "Fine-grained RBAC setup failed")
		return *result, err
	}

	result, err = r.reconcileVirtualMachineConfiguration(ctx, instance)
	if err != nil {
		log.Error(err, "Virtual Machine setup failed")
		return *result, err
	}

	result, err = r.createOrUpdatePrometheusRule(ctx, r.SearchPVCPrometheusRule(instance))
	if result != nil {
		log.Error(err, "Search PVC prometheus rule setup failed")
		return *result, err
	}

	cleanOnce.Do(func() {
		// delete legacy servicemonitor setup
		// Starting with ACM 2.9, ServiceMonitors are created in the open-cluster-management namespace.
		// This function removes the service monitors that were previously created in the openshift-monitoring namespace.
		// We can remove this migration step after ACM 2.8 End of Life.
		r.deleteLegacyServiceMonitorSetup(instance)

		// remove Search ownerref from ClusterManagementAddon
		// Starting with ACM 2.10, the ClusterManagementAddon is owned by the mch operator.
		err := r.removeOwnerRefClusterManagementAddon(instance)
		if err != nil {
			log.Error(err, "Failed to remove Search ownerRef from ClusterManagementAddon")
		}
	})

	// Remove legacy shared RBAC objects left on clusters upgraded from pre-ACM-34432 releases.
	// Before ACM-34432 the operator created a shared "search" ClusterRole (carrying impersonate),
	// a matching "search" ClusterRoleBinding, and a "search-serviceaccount" ServiceAccount.
	// These are no longer used — every component now has a dedicated ServiceAccount and the
	// operator SA no longer holds impersonate. Cleaning them up closes the lingering
	// privilege escalation path on upgraded clusters.
	//
	// This runs outside cleanOnce so that transient API errors are retried on the next
	// reconcile rather than permanently skipped. deleteClusterRole/deleteClusterRoleBinding
	// are no-ops when the object is already gone (IsNotFound is swallowed inside them).
	if err := r.deleteClusterRole(instance, getRoleName()); err != nil {
		log.Error(err, "Failed to delete legacy ClusterRole", "name", getRoleName())
		return ctrl.Result{}, err
	}
	if err := r.deleteClusterRoleBinding(instance, getRoleBindingName()); err != nil {
		log.Error(err, "Failed to delete legacy ClusterRoleBinding", "name", getRoleBindingName())
		return ctrl.Result{}, err
	}
	legacySA := &corev1.ServiceAccount{}
	legacySA.Name = "search-serviceaccount"
	legacySA.Namespace = instance.GetNamespace()
	if err := r.Delete(ctx, legacySA); err != nil && !errors.IsNotFound(err) {
		log.Error(err, "Failed to delete legacy ServiceAccount", "name", "search-serviceaccount")
		return ctrl.Result{}, err
	}
	if externalDBStatusErr != nil {
		return ctrl.Result{}, stderrors.Join(externalDBErr, externalDBStatusErr)
	}
	return ctrl.Result{}, externalDBErr
}

// mapExternalDBSecret enqueues Search CRs referencing the given Secret.
// Customer-owned Secrets are not covered by the owner-based watch.
func (r *SearchReconciler) mapExternalDBSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetName() == "" {
		return nil
	}

	searchList := &searchv1alpha1.SearchList{}
	if err := r.List(ctx, searchList, client.InNamespace(obj.GetNamespace())); err != nil {
		log.Error(err, "Failed to list Search CRs while mapping an external PostgreSQL Secret")
		return nil
	}

	var requests []reconcile.Request
	for _, instance := range searchList.Items {
		if instance.Spec.ExternalDBInstance != obj.GetName() {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      instance.Name,
				Namespace: instance.Namespace,
			},
		})
	}
	return requests
}

// mapExternalDBCAConfigMap enqueues Search CRs whose external PostgreSQL Secret
// references the given CA ConfigMap. Rotating or deleting the ConfigMap leaves
// the Secret untouched, so nothing else would trigger a reconcile.
func (r *SearchReconciler) mapExternalDBCAConfigMap(ctx context.Context, obj client.Object) []reconcile.Request {
	// The cached Secret has no Data: the manager's cache strips it to save
	// memory (see cacheOptionsByResourceKind), so the reference can only be
	// read through the uncached reader.
	if obj.GetName() == "" || r.APIReader == nil {
		return nil
	}

	searchList := &searchv1alpha1.SearchList{}
	if err := r.List(ctx, searchList, client.InNamespace(obj.GetNamespace())); err != nil {
		log.Error(err, "Failed to list Search CRs while mapping an external PostgreSQL CA ConfigMap")
		return nil
	}

	var requests []reconcile.Request
	for _, instance := range searchList.Items {
		if instance.Spec.ExternalDBInstance == "" {
			continue
		}

		secret := &corev1.Secret{}
		secretKey := types.NamespacedName{
			Namespace: instance.Namespace,
			Name:      instance.Spec.ExternalDBInstance,
		}
		if err := r.APIReader.Get(ctx, secretKey, secret); err != nil {
			continue
		}
		if caConfigMap, ok := externalDBSecretLookup(secret, externalDBCAConfigMapKey); !ok ||
			caConfigMap != obj.GetName() {
			continue
		}

		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      instance.Name,
				Namespace: instance.Namespace,
			},
		})
	}
	return requests
}

// checkExternalDBConnection supports a connection validator override for testing.
func (r *SearchReconciler) checkExternalDBConnection(ctx context.Context, db *ExternalDBConfig) error {
	if r.validateExternalDBConn != nil {
		return r.validateExternalDBConn(ctx, db)
	}
	return checkExternalPostgresVersion(ctx, db)
}

// SetupWithManager sets up the controller with the Manager.
func (r *SearchReconciler) SetupWithManager(mgr ctrl.Manager) error {
	pred := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return false
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			return false
		},
	}
	// Trigger reconcile when a NetworkPolicy we own is modified (e.g. tampered with or
	// drifted from the desired state), so it gets self-healed. Skip CreateFunc since we
	// just created it ourselves and don't need to immediately re-reconcile.
	networkPolicyPred := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return false
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			return true
		},
	}
	// Trigger on create and update for ConfigMaps
	configMapPred := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			return true
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return false
		},
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&searchv1alpha1.Search{}).
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(),
			&searchv1alpha1.Search{}, handler.OnlyControllerOwner()), builder.WithPredicates(pred)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(),
			&searchv1alpha1.Search{}, handler.OnlyControllerOwner()), builder.WithPredicates(pred)).
		// Watch customer-owned external PostgreSQL Secrets without owner references.
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.mapExternalDBSecret)).
		Watches(&networkingv1.NetworkPolicy{}, handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(),
			&searchv1alpha1.Search{}, handler.OnlyControllerOwner()), builder.WithPredicates(networkPolicyPred)).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(
			func(ctx context.Context, a client.Object) []reconcile.Request {
				// Trigger reconcile if SEARCH_GLOBAL_CONFIG configmap
				if a.GetName() == SEARCH_GLOBAL_CONFIG && a.GetNamespace() == os.Getenv("POD_NAMESPACE") {
					return []reconcile.Request{
						{
							NamespacedName: types.NamespacedName{
								Name:      OperatorName,
								Namespace: a.GetNamespace(),
							},
						},
					}
				}
				// Trigger reconcile for owned ConfigMaps
				for _, ref := range a.GetOwnerReferences() {
					if ref.APIVersion == searchv1alpha1.GroupVersion.String() &&
						ref.Kind == "Search" &&
						ref.Controller != nil && *ref.Controller {
						return []reconcile.Request{
							{
								NamespacedName: types.NamespacedName{
									Name:      ref.Name,
									Namespace: a.GetNamespace(),
								},
							},
						}
					}
				}
				return nil
			}), builder.WithPredicates(configMapPred)).
		// Watch customer-owned external PostgreSQL CA ConfigMaps without owner
		// references. Kept separate from the watch above so that deleting the
		// referenced CA is reported without reconciling on every other
		// ConfigMap deletion.
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.mapExternalDBCAConfigMap)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(
			func(ctx context.Context, a client.Object) []reconcile.Request {
				// Trigger reconcile if search pod
				if searchLabels(a.GetLabels()) {
					return []reconcile.Request{
						{
							NamespacedName: types.NamespacedName{
								Name:      "Pod/" + a.GetName(),
								Namespace: a.GetNamespace(),
							},
						},
					}
				} else {
					return nil
				}
			}),
		).
		Watches(&clusterv1.ManagedCluster{}, handler.EnqueueRequestsFromMapFunc(
			func(ctx context.Context, a client.Object) []reconcile.Request {
				// Only trigger reconcile for managedHub clusters
				mc, ok := a.(*clusterv1.ManagedCluster)
				if !ok {
					return nil
				}
				if isManagedHub(mc) {
					return []reconcile.Request{
						{
							NamespacedName: types.NamespacedName{
								Name:      OperatorName,
								Namespace: os.Getenv("POD_NAMESPACE"),
							},
						},
					}
				}
				return nil
			}),
		).
		Watches(&searchv1alpha1.CollectorConfig{}, handler.EnqueueRequestsFromMapFunc(
			func(ctx context.Context, a client.Object) []reconcile.Request {
				name := a.GetName()
				// Skip operator-managed output to prevent reconcile loops.
				if name == mergedCollectorConfigName {
					return nil
				}
				// Trigger on user config (by name) or any integration team config (by label).
				if name == userCollectorConfigName ||
					a.GetLabels()[searchv1alpha1.IntegrationTeamLabel] == searchv1alpha1.IntegrationTeamLabelValue {
					return []reconcile.Request{
						{
							NamespacedName: types.NamespacedName{
								Name:      OperatorName,
								Namespace: a.GetNamespace(),
							},
						},
					}
				}
				return nil
			}),
		).
		Watches(apiServerUnstructured(), handler.EnqueueRequestsFromMapFunc(
			func(ctx context.Context, a client.Object) []reconcile.Request {
				// Trigger reconcile when the cluster APIServer TLS profile changes.
				if a.GetName() == "cluster" {
					return []reconcile.Request{
						{
							NamespacedName: types.NamespacedName{
								Name:      OperatorName,
								Namespace: os.Getenv("POD_NAMESPACE"),
							},
						},
					}
				}
				return nil
			}),
		).
		Complete(r)
}

// apiServerUnstructured returns an unstructured APIServer object for use with
// controller-runtime Watches. This allows watching the cluster TLS profile
// without importing the full OpenShift typed client.
func apiServerUnstructured() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "config.openshift.io",
		Version: "v1",
		Kind:    "APIServer",
	})
	return u
}

func (r *SearchReconciler) updateStatus(ctx context.Context, instance *searchv1alpha1.Search, podName string) error {
	deploymentName := strings.Join(strings.Split(podName, "-")[:2], "-")
	opts := []client.ListOption{client.MatchingLabels{"app": "search", "name": deploymentName}}
	// fetch the pods
	podList := &corev1.PodList{}
	err := r.Client.List(ctx, podList, opts...) //nolint:staticcheck // "could remove embedded field 'Client' from selector
	if err != nil {
		log.Error(err, "Error listing pods for component", deploymentName)
		return err
	}
	// if no pods are found, output an error message on the status
	if len(podList.Items) == 0 {
		podList.Items = append(podList.Items, corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podName},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{
						Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.Now(),
						Reason: "NoPodsFound", Message: "Check status of deployment: " + deploymentName,
					},
				},
			},
		})
		log.Info("No pods found for deployment ", deploymentName, "listing pods failed")
	}
	updateStatusCondition(instance, podList)
	instance.Status.Storage = instance.Spec.DBStorage.StorageClassName
	instance.Status.DB = DBNAME // This stored in the search-postgres secret, but currently it is a static value

	// write instance with the new values
	err = r.Client.Status().Update(ctx, instance)
	if err != nil {
		if errors.IsConflict(err) {
			log.Error(err, "Failed to update status for Search CR instance: Object has been modified")
		} else {
			log.Error(err, "Failed to update status for Search CR instance")
		}
		return err
	}
	log.Info("Updated Search CR status successfully")

	return nil
}

func (r *SearchReconciler) finalizeSearch(instance *searchv1alpha1.Search) error {
	err := r.removeOwnerRefClusterManagementAddon(instance)
	if err != nil {
		return err
	}
	addonCRName := getAddonRoleName()
	err = r.deleteClusterRole(instance, addonCRName)
	if err != nil {
		return err
	}
	err = r.deleteClusterRoleBinding(instance, addonCRName)
	if err != nil {
		return err
	}
	// "search-api" ClusterRole is pre-provisioned as a static manifest — do NOT delete it.
	// Delete only the ClusterRoleBinding the operator created.
	err = r.deleteClusterRoleBinding(instance, getRoleBindingName()+"-api")
	if err != nil {
		return err
	}
	// "search-collector" ClusterRole is pre-provisioned as a static manifest — do NOT delete it.
	// Delete only the ClusterRoleBinding the operator created.
	err = r.deleteClusterRoleBinding(instance, getRoleBindingName()+"-collector")
	if err != nil {
		return err
	}
	// The indexer ClusterRole and ClusterRoleBinding are cluster-scoped and cannot carry
	// an owner reference (Search is namespaced), so they must be deleted explicitly here.
	err = r.deleteClusterRole(instance, getRoleName()+"-indexer")
	if err != nil {
		return err
	}
	err = r.deleteClusterRoleBinding(instance, getRoleBindingName()+"-indexer")
	if err != nil {
		return err
	}
	log.Info("Successfully finalized search")
	return nil
}

// isManagedHub checks if a ManagedCluster is a managedHub by inspecting its clusterClaims
func isManagedHub(mc *clusterv1.ManagedCluster) bool {
	if mc == nil {
		return false
	}
	for _, claim := range mc.Status.ClusterClaims {
		if claim.Name == "hub.open-cluster-management.io" && claim.Value != "NotInstalled" {
			return true
		}
	}
	return false
}

func (r *SearchReconciler) setFinalizer(ctx context.Context, instance *searchv1alpha1.Search) (bool, error) {
	// Check if the Search instance is marked to be deleted, which is
	// indicated by the deletion timestamp being set.
	isSearchMarkedToBeDeleted := instance.GetDeletionTimestamp() != nil
	if isSearchMarkedToBeDeleted {
		log.V(2).Info("Search marked for deletion")
		if controllerutil.ContainsFinalizer(instance, searchFinalizer) {
			// Run finalization logic for searchFinalizer. If the
			// finalization logic fails, don't remove the finalizer so
			// that we can retry during the next reconciliation.
			if err := r.finalizeSearch(instance); err != nil {
				return false, err
			}
			// Remove searchFinalizer. Once all finalizers have been
			// removed, the object will be deleted.
			controllerutil.RemoveFinalizer(instance, searchFinalizer)
			err := r.Update(ctx, instance)
			if err != nil {
				log.Error(err, "Error updating instance while removing finalizer")
				return false, err
			}
			log.Info("Finalizer removed from search CR")
		}
		return true, nil
	}
	// Add finalizer for this CR
	if !controllerutil.ContainsFinalizer(instance, searchFinalizer) {
		log.Info("Adding Finalizer to search CR")
		controllerutil.AddFinalizer(instance, searchFinalizer)
		err := r.Update(ctx, instance)
		if err != nil {
			log.V(2).Info("Error updating instance with Finalizer", "error", err.Error())
			return false, err
		}
	}
	return false, nil
}
