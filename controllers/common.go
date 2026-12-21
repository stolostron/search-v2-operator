// Copyright Contributors to the Open Cluster Management project
package controllers

import (
	"context"
	"crypto/rand"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strings"

	searchv1alpha1 "github.com/stolostron/search-v2-operator/api/v1alpha1"
	imagevalidation "github.com/stolostron/search-v2-operator/internal"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	apiDeploymentName       = "search-api"
	collectorDeploymentName = "search-collector"
	indexerDeploymentName   = "search-indexer"
	postgresDeploymentName  = "search-postgres"

	indexerConfigmapName           = "search-indexer"
	indexerValidationConfigmapName = "search-indexer-validation"
	postgresConfigmapName          = "search-postgres"
	caCertConfigmapName            = "search-ca-crt"

	apiSecretName      = "search-api-certs"      // #nosec G101 - False positive, this is a secret name, not a password
	indexerSecretName  = "search-indexer-certs"  // #nosec G101 - False positive, this is a secret name, not a password
	postgresSecretName = "search-postgres-certs" // #nosec G101 - False positive, this is a secret name, not a password

	ResourceHugePages2Mi corev1.ResourceName = "hugepages-2Mi"
	ResourceHugePages1Gi corev1.ResourceName = "hugepages-1Gi"

	// Prometheus Search PVC alert variable default values
	defaultPrometheusAlertMaxAppsCount            = "100"
	defaultPrometheusAlertMaxManagedClustersCount = "10"
	defaultPrometheusAlertMaxIndexerCountOver30m  = "100"

	// Annotations on the search CR to override the default values for the Prometheus alerts above
	AnnotationPrometheusAlertMaxAppsCount            = "search.open-cluster-management.io/max-apps-count"
	AnnotationPrometheusAlertMaxManagedClustersCount = "search.open-cluster-management.io/max-managed-clusters-count"
	AnnotationPrometheusAlertMaxIndexerCountOver30m  = "search.open-cluster-management.io/max-indexer-count-over-30m"
	// Annotation to disable the Search PVC critical alert entirely
	AnnotationPrometheusAlertSearchPVCCriticalDisable = "search.open-cluster-management.io/disable-pvc-critical-alert"

	// backupLabel is the ACM backup label that causes a resource to be included in the
	// acm-resources-generic-schedule backup. The search.open-cluster-management.io API group
	// is excluded from automatic backups, so resources needing backup must carry this label.
	backupLabel = "cluster.open-cluster-management.io/backup"
)

var (
	certDefaultMode       = int32(416)
	AnnotationSearchPause = "search-pause"
	dbDefaultMap          = map[string]string{
		"WORK_MEM": default_WORK_MEM,
	}
)

func generateLabels(key, val string) map[string]string {
	allLabels := map[string]string{
		"component": "search-v2-operator",
		"app":       "search",
	}
	allLabels[key] = val
	return allLabels
}

// getAPIServiceAccountName returns the dedicated ServiceAccount used only by
// the search-api deployment. Impersonation rights (users/groups/serviceaccounts)
// are bound to this SA alone so that the postgres, indexer and collector pods —
// which share the generic search-serviceaccount — cannot escalate to
// system:masters via their mounted token.
func getAPIServiceAccountName() string {
	return "search-api-sa"
}

// getPostgresServiceAccountName returns the dedicated ServiceAccount for the
// search-postgres deployment. Postgres is a self-contained database process that
// makes no Kubernetes API calls at runtime — it only reads its credentials and TLS
// certificates from volumes that the kubelet mounts. Binding it to its own SA with
// no ClusterRole grants it the minimum possible privileges (none) while keeping
// it fully isolated from the write permissions held by the other search components.
func getPostgresServiceAccountName() string {
	return "search-postgres-sa"
}

// getIndexerServiceAccountName returns the dedicated ServiceAccount for the
// search-indexer deployment. The indexer's verified API surface is:
//   - TokenReviews create    — authenticates incoming collector bearer tokens
//   - Leases get/create/update — leader election lock
//   - ManagedClusters, ManagedClusterInfos, ManagedClusterAddons get/list/watch — cluster-sync
//   - Discovery (ServerResourcesForGroupVersion) — CRD presence checks (covered by wildcard)
//
// It does not use impersonate, configmap/secret writes, or any deployment-level
// write verbs, so it is isolated from the shared search-serviceaccount.
func getIndexerServiceAccountName() string {
	return "search-indexer-sa"
}

// getCollectorServiceAccountName returns the dedicated ServiceAccount for the
// search-collector deployment. The collector only needs read access (get/list/watch)
// on all cluster resources plus lease management for its heartbeat. Keeping it
// separate from the shared search-serviceaccount ensures that a compromise of the
// collector pod cannot be used to exercise the write permissions needed by other
// components (postgres, indexer).
func getCollectorServiceAccountName() string {
	return "search-collector-sa"
}

func getDefaultDBConfig(varName string) string {
	value, okay := dbDefaultMap[varName]
	if okay {
		return value
	}
	return ""
}

func newMetadataEnvVar(name, key string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: name,
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{
				FieldPath: key,
			},
		},
	}
}

func IsPaused(annotations map[string]string) bool {
	if annotations == nil {
		return false
	}
	if annotations[AnnotationSearchPause] != "" &&
		strings.EqualFold(annotations[AnnotationSearchPause], "true") {
		return true
	}
	return false
}

func getNodeSelector(deploymentName string, instance *searchv1alpha1.Search) map[string]string {
	if instance.Spec.NodeSelector != nil {
		return instance.Spec.NodeSelector
	}
	var result map[string]string
	return result
}

func getTolerations(deploymentName string, instance *searchv1alpha1.Search) []corev1.Toleration {
	if instance.Spec.Tolerations != nil {
		return instance.Spec.Tolerations
	}
	return []corev1.Toleration{}
}

func getPodSecurityContext() *corev1.PodSecurityContext {
	trueVal := true
	return &corev1.PodSecurityContext{
		RunAsNonRoot: &trueVal,
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		},
	}
}

func getContainerSecurityContext() *corev1.SecurityContext {
	falseVal := false
	trueVal := true
	return &corev1.SecurityContext{
		Privileged:               &falseVal,
		AllowPrivilegeEscalation: &falseVal,
		ReadOnlyRootFilesystem:   &trueVal,
		RunAsNonRoot:             &trueVal,
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

func getImagePullPolicy(deploymentName string, instance *searchv1alpha1.Search) corev1.PullPolicy {
	if instance.Spec.ImagePullPolicy != "" {
		return instance.Spec.ImagePullPolicy
	}
	return corev1.PullIfNotPresent
}

func getPostgresVolume(instance *searchv1alpha1.Search) corev1.Volume {
	storageClass := instance.Spec.DBStorage.StorageClassName
	if storageClass != "" {
		pvcName := getPVCName(storageClass)
		return corev1.Volume{
			Name: "postgresdb",
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvcName,
				},
			},
		}
	}
	return corev1.Volume{
		Name: "postgresdb",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
}

func getContainerArgs(deploymentName string, instance *searchv1alpha1.Search) []string {
	var result []string
	deploymentConfig := getDeploymentConfig(deploymentName, instance)
	if deploymentConfig.Arguments == nil {
		return result
	}
	for _, arg := range deploymentConfig.Arguments {
		if strings.HasPrefix(arg, "-v=") || strings.HasPrefix(arg, "--v=") { // reject any container argument besides log verbosity
			result = append(result, arg)
		} else {
			log.Info("Ignoring unsupported container argument", "deployment", deploymentName, "argument", arg)
		}
	}
	return result
}

// operatorManagedSecrets is the set of secrets created by the operator.
// CR-supplied env vars with valueFrom.secretKeyRef are only allowed to
// reference secrets in this set, preventing CR editors from mounting
// arbitrary namespace secrets into search containers.
var operatorManagedSecrets = map[string]struct{}{
	"search-postgres":     {},
	apiReadonlySecretName: {},
	mcpReadonlySecretName: {},
}

func getContainerEnvVar(deploymentName string, instance *searchv1alpha1.Search) []corev1.EnvVar {
	var result []corev1.EnvVar
	deploymentConfig := getDeploymentConfig(deploymentName, instance)
	if deploymentConfig.Env == nil {
		return result
	}
	// For postgres, skip WORK_MEM — it is read and sanitized by GetDBConfigFromSearchCR,
	// which handles CR env, dbconfig ConfigMap, and default priority in one place.
	for _, e := range deploymentConfig.Env {
		if deploymentName == postgresDeploymentName && e.Name == "WORK_MEM" {
			continue
		}
		// Drop env vars that reference secrets the operator didn't create.
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			if _, ok := operatorManagedSecrets[e.ValueFrom.SecretKeyRef.Name]; !ok {
				log.Info("Dropping env var referencing non-operator secret",
					"name", e.Name, "secret", e.ValueFrom.SecretKeyRef.Name)
				continue
			}
		}
		result = append(result, e)
	}
	return result
}

func getRoleName() string {
	return "search"
}
func getRoleBindingName() string {
	return "search"
}

// getAPIClusterRoleName returns the name of the pre-provisioned search-api ClusterRole.
//
// In Helm deployments (multiclusterhub-operator), the ClusterRole is created with a
// prefixed name: "<org>:<chart>:search-api" (e.g. "open-cluster-management:search-v2-operator:search-api").
// The Helm chart injects OPERATOR_ORG and OPERATOR_CHART as env vars so the operator can
// reconstruct the full name when creating the ClusterRoleBinding's RoleRef.
//
// When the env vars are absent the known defaults are used, which matches both the
// OLM path (bundle/manifests/ uses the plain names) and a direct MCH Helm install
// where org=open-cluster-management and chart=search-v2-operator.
func getAPIClusterRoleName() string {
	org := os.Getenv("OPERATOR_ORG")
	if org == "" {
		org = "open-cluster-management"
	}
	chart := os.Getenv("OPERATOR_CHART")
	if chart == "" {
		chart = "search-v2-operator"
	}
	return org + ":" + chart + ":search-api"
}

// getCollectorClusterRoleName returns the name of the pre-provisioned search-collector
// ClusterRole. Follows the same naming convention as getAPIClusterRoleName.
func getCollectorClusterRoleName() string {
	org := os.Getenv("OPERATOR_ORG")
	if org == "" {
		org = "open-cluster-management"
	}
	chart := os.Getenv("OPERATOR_CHART")
	if chart == "" {
		chart = "search-v2-operator"
	}
	return org + ":" + chart + ":search-collector"
}
func getPVCName(scName string) string {
	return scName + "-search"
}

func getAddonRoleName() string {
	return "open-cluster-management:addons:search-collector"
}

func getSearchUserRoleName() string {
	return "global-search-user"
}

func getDeployment(deploymentName string, instance *searchv1alpha1.Search) *appsv1.Deployment {
	deploymentLabels := generateLabels("name", deploymentName)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deploymentName,
			Namespace: instance.Namespace,
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: deploymentLabels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: deploymentLabels,
				},
			},
		},
	}
}
func getResourceRequirements(deploymentName string, instance *searchv1alpha1.Search) corev1.ResourceRequirements {
	switch deploymentName {
	case apiDeploymentName:
		return corev1.ResourceRequirements{
			Requests: getRequests(apiDeploymentName, instance),
			Limits:   getLimits(apiDeploymentName, instance),
		}
	case collectorDeploymentName:
		return corev1.ResourceRequirements{
			Requests: getRequests(collectorDeploymentName, instance),
			Limits:   getLimits(collectorDeploymentName, instance),
		}
	case indexerDeploymentName:
		return corev1.ResourceRequirements{
			Requests: getRequests(indexerDeploymentName, instance),
			Limits:   getLimits(indexerDeploymentName, instance),
		}
	case postgresDeploymentName:
		return corev1.ResourceRequirements{
			Requests: getRequests(postgresDeploymentName, instance),
			Limits:   getLimits(postgresDeploymentName, instance),
		}
	}
	log.V(2).Info("Unknown deployment ", "name", deploymentName)
	return corev1.ResourceRequirements{}
}

func getRequests(deployment string, instance *searchv1alpha1.Search) corev1.ResourceList {
	requests := corev1.ResourceList{}
	resources := getDeploymentConfig(deployment, instance).Resources

	// Set default requests. These will get overwritten if we find custom requests later.
	if cpu, exists := defaultResourceMap[deployment]["CPURequest"]; exists {
		requests[corev1.ResourceCPU] = resource.MustParse(cpu)
	}
	if memory, exists := defaultResourceMap[deployment]["MemoryRequest"]; exists {
		requests[corev1.ResourceMemory] = resource.MustParse(memory)
	}

	// Use custom resource requests if these are provided in the search cr instance.
	if resources != nil && resources.Requests != nil {
		cpu := *resources.Requests.Cpu()
		if !cpu.IsZero() {
			requests[corev1.ResourceCPU] = cpu
		}

		memory := *resources.Requests.Memory()
		if !memory.IsZero() {
			requests[corev1.ResourceMemory] = memory
		}

		hugepages2Mi := *resources.Requests.Name(ResourceHugePages2Mi, resource.BinarySI)
		if !hugepages2Mi.IsZero() {
			requests[ResourceHugePages2Mi] = hugepages2Mi
		}

		hugepages1Gi := *resources.Requests.Name(ResourceHugePages1Gi, resource.BinarySI)
		if !hugepages1Gi.IsZero() {
			requests[ResourceHugePages1Gi] = hugepages1Gi
		}
	}

	return requests
}

func getLimits(deployment string, instance *searchv1alpha1.Search) corev1.ResourceList {
	limits := corev1.ResourceList{}
	resources := getDeploymentConfig(deployment, instance).Resources

	// Set default memory limit. It will get overwritten if we find custom limits later.
	if memory, exists := defaultResourceMap[deployment]["MemoryLimit"]; exists {
		limits[corev1.ResourceMemory] = resource.MustParse(memory)
	}

	// Use custom resource limits if these are provided in the search cr instance.
	if resources != nil && resources.Limits != nil {
		cpu := *resources.Limits.Cpu()
		if !cpu.IsZero() {
			limits[corev1.ResourceCPU] = cpu
		}

		memory := *resources.Limits.Memory()
		if !memory.IsZero() {
			limits[corev1.ResourceMemory] = memory
		}

		hugepages2Mi := *resources.Limits.Name(ResourceHugePages2Mi, resource.BinarySI)
		if !hugepages2Mi.IsZero() {
			limits[ResourceHugePages2Mi] = hugepages2Mi
		}

		hugepages1Gi := *resources.Limits.Name(ResourceHugePages1Gi, resource.BinarySI)
		if !hugepages1Gi.IsZero() {
			limits[ResourceHugePages1Gi] = hugepages1Gi
		}
	}

	return limits
}

func getReplicaCount(deploymentName string, instance *searchv1alpha1.Search) *int32 {
	count := int32(1)
	if c, ok := defaultReplicaMap[deploymentName]; ok {
		count = c
	}
	deploymentConfig := getDeploymentConfig(deploymentName, instance)
	if deploymentConfig.ReplicaCount > 0 {
		//Collector and postgres pods cannot scale up
		if deploymentName == collectorDeploymentName || deploymentName == postgresDeploymentName {
			return &count
		}
		return &deploymentConfig.ReplicaCount
	}
	return &count

}

// getImageSha returns the container image to use for the given deployment.
// If spec.deployments.*.imageOverride is set and comes from a trusted registry
// (quay.io/stolostron, quay.io/acm-d, or registry.redhat.io) it is honoured;
// otherwise the operator-supplied environment-variable image is used and a
// warning is logged so the operator has visibility into the rejection.
func getImageSha(deploymentName string, instance *searchv1alpha1.Search) string {
	trustedOverride := func(override, envImage string) string {
		if override == "" {
			return envImage
		}
		if imagevalidation.IsTrustedImage(override) {
			return override
		}
		log.Info("Ignoring untrusted imageOverride on Search CR; image must come from quay.io/stolostron, quay.io/acm-d, or registry.redhat.io",
			"deployment", deploymentName, "imageOverride", override)
		return envImage
	}

	switch deploymentName {
	case apiDeploymentName:
		return trustedOverride(instance.Spec.Deployments.QueryAPI.ImageOverride, os.Getenv("API_IMAGE"))
	case collectorDeploymentName:
		return trustedOverride(instance.Spec.Deployments.Collector.ImageOverride, os.Getenv("COLLECTOR_IMAGE"))
	case indexerDeploymentName:
		return trustedOverride(instance.Spec.Deployments.Indexer.ImageOverride, os.Getenv("INDEXER_IMAGE"))
	case postgresDeploymentName:
		return trustedOverride(instance.Spec.Deployments.Database.ImageOverride, os.Getenv("POSTGRES_IMAGE"))
	}
	log.V(2).Info("Unknown deployment ", "name", deploymentName)
	return ""
}

func isPrometheusAlertSearchPVCCriticalDisabled(instance *searchv1alpha1.Search) bool {
	if _, ok := instance.Annotations[AnnotationPrometheusAlertSearchPVCCriticalDisable]; ok {
		// If the annotation is present (with any value), return true
		return true
	}
	return false
}

func getPrometheusAlertMaxAppsCount(instance *searchv1alpha1.Search) string {
	maxAppsCount := os.Getenv("PROMETHEUS_ALERT_MAX_APPS_COUNT")

	// Override with value from annotation on search CR if present
	if value, ok := instance.Annotations[AnnotationPrometheusAlertMaxAppsCount]; ok {
		maxAppsCount = value
	}

	// Use default value if not overridden by env var or annotation
	if maxAppsCount == "" {
		maxAppsCount = defaultPrometheusAlertMaxAppsCount
	}
	return maxAppsCount
}

func getPrometheusAlertMaxManagedClustersCount(instance *searchv1alpha1.Search) string {
	maxManagedClustersCount := os.Getenv("PROMETHEUS_ALERT_MAX_MANAGED_CLUSTERS_COUNT")

	// Override with value from annotation on search CR if present
	if value, ok := instance.Annotations[AnnotationPrometheusAlertMaxManagedClustersCount]; ok {
		maxManagedClustersCount = value
	}

	// Use default value if not overridden by env var or annotation
	if maxManagedClustersCount == "" {
		maxManagedClustersCount = defaultPrometheusAlertMaxManagedClustersCount
	}
	return maxManagedClustersCount
}

func getPrometheusAlertMaxIndexerCountOver30m(instance *searchv1alpha1.Search) string {
	maxIndexerCountOver30m := os.Getenv("PROMETHEUS_ALERT_MAX_INDEXER_COUNT_OVER_30M")

	// Override with value from annotation on search CR if present
	if value, ok := instance.Annotations[AnnotationPrometheusAlertMaxIndexerCountOver30m]; ok {
		maxIndexerCountOver30m = value
	}

	// Use default value if not overridden by env var or annotation
	if maxIndexerCountOver30m == "" {
		maxIndexerCountOver30m = defaultPrometheusAlertMaxIndexerCountOver30m
	}
	return maxIndexerCountOver30m
}

func (r *SearchReconciler) addEnvToSearchAPI(ctx context.Context,
	instance *searchv1alpha1.Search) (*reconcile.Result, error) {
	found := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{
		Name:      SEARCH_GLOBAL_CONFIG,
		Namespace: instance.Namespace,
	}, found)
	if err != nil && !errors.IsNotFound(err) {
		log.Error(err, "Could not fetch configmap search-global-config")
		return &reconcile.Result{}, err
	} else if errors.IsNotFound(err) {
		log.V(2).Info("search-global-config configmap not present")
	} else {
		err := r.updateSearchApiDeployment(ctx, instance, corev1.EnvVar{Name: "HUB_NAME", Value: found.Data["hubName"]})
		if err != nil {
			log.Error(err, "Failed to set env HUB_NAME on search-api deployment")
			return &reconcile.Result{}, err
		}
		log.V(2).Info("Updated search api deployment with HUB_NAME env variable")
	}
	return nil, nil
}

func (r *SearchReconciler) createConfigMap(ctx context.Context, cm *corev1.ConfigMap) (*reconcile.Result, error) {
	found := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{
		Name:      cm.Name,
		Namespace: cm.Namespace,
	}, found)
	if err != nil && errors.IsNotFound(err) {
		err = r.Create(ctx, cm)
		if err != nil {
			log.Error(err, "Could not create configmap")
			return &reconcile.Result{}, err
		}
		log.V(2).Info("Created configmap ", "name", cm.Name)

	}

	log.V(2).Info("Found configmap, did not update it. ", "name", cm.Name)
	return nil, nil
}

func (r *SearchReconciler) createOrUpdateConfigMap(ctx context.Context, cm *corev1.ConfigMap) (*reconcile.Result, error) {
	found := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{
		Name:      cm.Name,
		Namespace: cm.Namespace,
	}, found)
	if err != nil && errors.IsNotFound(err) {
		err = r.Create(ctx, cm)
		if err != nil {
			log.Error(err, "Could not create configmap")
			return &reconcile.Result{}, err
		}
		log.V(2).Info("Created configmap ", "name", cm.Name)
	} else {
		// Special case for search-postgres configmap.
		if cm.Name == postgresConfigmapName {
			UpdatePostgresConfigmap(found, cm)
		}

		_, cmWantsLabel := cm.Labels[backupLabel]
		_, foundHasLabel := found.Labels[backupLabel]
		if !equality.Semantic.DeepEqual(found.Data, cm.Data) || (cmWantsLabel && !foundHasLabel) {
			err = r.Update(ctx, cm)
			if err != nil {
				log.Error(err, "Could not update configmap")
				return &reconcile.Result{}, err
			}
			log.V(2).Info("Updated configmap ", "name", cm.Name)
			if cm.Name == postgresConfigmapName {
				log.Info("Postgres must be restarted for changes to take effect.")
			}
		}
	}
	return nil, nil
}

func (r *SearchReconciler) createOrUpdateNetworkPolicy(ctx context.Context,
	np *networkingv1.NetworkPolicy) (*reconcile.Result, error) {
	found := &networkingv1.NetworkPolicy{}
	err := r.Get(ctx, types.NamespacedName{
		Name:      np.Name,
		Namespace: np.Namespace,
	}, found)
	if err != nil {
		if errors.IsNotFound(err) {
			err = r.Create(ctx, np)
			if err != nil {
				log.Error(err, "Could not create NetworkPolicy")
				return &reconcile.Result{}, err
			}
			log.Info("Created NetworkPolicy " + np.Name)
			return nil, nil
		}
		log.Error(err, "Could not get NetworkPolicy")
		return &reconcile.Result{}, err
	}
	specChanged := !equality.Semantic.DeepEqual(found.Spec, np.Spec)
	labelsChanged := !equality.Semantic.DeepEqual(found.Labels, np.Labels)
	ownerRefsChanged := !equality.Semantic.DeepEqual(found.OwnerReferences, np.OwnerReferences)
	if specChanged || labelsChanged || ownerRefsChanged {
		found.Spec = np.Spec
		found.Labels = np.Labels
		found.OwnerReferences = np.OwnerReferences
		if err := r.Update(ctx, found); err != nil {
			log.Error(err, "Could not update NetworkPolicy")
			return &reconcile.Result{}, err
		}
		log.V(2).Info("Updated NetworkPolicy ", "name", np.Name)
	}
	return nil, nil
}

// reconcileNetworkPolicies creates or updates the NetworkPolicy for each Search component.
func (r *SearchReconciler) reconcileNetworkPolicies(ctx context.Context,
	instance *searchv1alpha1.Search) (*reconcile.Result, error) {
	for _, np := range r.NetworkPolicies(ctx, instance) {
		if result, err := r.createOrUpdateNetworkPolicy(ctx, np); result != nil {
			return result, err
		}
	}
	return nil, nil
}

func (r *SearchReconciler) getDBConfigData(ctx context.Context, instance *searchv1alpha1.Search) map[string]string {
	var result map[string]string
	if instance.Spec.DBConfig == "" {
		return result
	}
	found := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{
		Name:      instance.Spec.DBConfig,
		Namespace: instance.Namespace,
	}, found)
	if err != nil && errors.IsNotFound(err) {
		return result
	}
	return found.Data
}

func (r *SearchReconciler) GetDBConfigFromSearchCR(ctx context.Context,
	instance *searchv1alpha1.Search, configName string) string {
	postgresDeployConfig := getDeploymentConfig(postgresDeploymentName, instance)
	// get value from env var section if present
	for _, env := range postgresDeployConfig.Env {
		if env.Name == configName {
			log.Info("Set config from search CR Environment variables for postgres", configName, env.Value)
			return sanitizeDBConfig(configName, env.Value)
		}
	}
	// get value from dbconfig configmap if present
	customMap := r.getDBConfigData(ctx, instance)
	if customMap != nil {
		value, present := customMap[configName]
		if present {
			log.Info("Set config from dbconfig configMap ", "configMap", instance.Spec.DBConfig, configName, value)
			return sanitizeDBConfig(configName, value)
		}
	}
	// get default value
	defaultValue := getDefaultDBConfig(configName)
	log.V(2).Info("Set config with default value", configName, defaultValue)
	return defaultValue
}

// Validate WORK_MEM to prevent SQL injection when the startup script
// expands the environment variable.
var workMemPattern = regexp.MustCompile(`^[0-9]+(kB|MB|GB|TB)?$`)

// sanitizeDBConfig validates user-supplied DB config values. Returns the default
// if the value doesn't pass validation, preventing injection into shell scripts
// or SQL statements.
func sanitizeDBConfig(configName, value string) string {
	switch configName {
	case "WORK_MEM":
		if !workMemPattern.MatchString(value) {
			log.Info("Ignoring invalid WORK_MEM value; using default",
				"value", value, "default", default_WORK_MEM)
			return default_WORK_MEM
		}
	}
	return value
}

func getDeploymentConfig(name string, instance *searchv1alpha1.Search) searchv1alpha1.DeploymentConfig {
	var result searchv1alpha1.DeploymentConfig
	switch name {
	case apiDeploymentName:
		return instance.Spec.Deployments.QueryAPI
	case collectorDeploymentName:
		return instance.Spec.Deployments.Collector
	case indexerDeploymentName:
		return instance.Spec.Deployments.Indexer
	case postgresDeploymentName:
		return instance.Spec.Deployments.Database
	}
	return result
}

func (r *SearchReconciler) createOrUpdateDeployment(ctx context.Context, deploy *appsv1.Deployment) (*reconcile.Result, error) {
	found := &appsv1.Deployment{}
	err := r.Get(ctx, types.NamespacedName{
		Name:      deploy.Name,
		Namespace: deploy.Namespace,
	}, found)
	if err != nil {
		if errors.IsNotFound(err) {
			err = r.Create(ctx, deploy)
			if err != nil {
				log.Error(err, "Could not create deployment")
				return &reconcile.Result{}, err
			}
			log.Info("Created  deployment " + deploy.Name)
			log.V(9).Info("Created deployment ", "name", deploy)
			return nil, nil
		}
		log.Error(err, "Could not get deployment")
		return &reconcile.Result{}, err
	}
	if !DeploymentEquals(found, deploy) {
		if err := r.Update(ctx, deploy); err != nil {
			log.Error(err, "Could not update deployment")
			return &reconcile.Result{}, err
		}
		log.V(9).Info("Updated deployment ", "name", deploy)
	}
	return nil, nil
}

func (r *SearchReconciler) createService(ctx context.Context, svc *corev1.Service) (*reconcile.Result, error) {
	// copy only service metadata in existence check Get to avoid storing entire object in memory
	found := &metav1.PartialObjectMetadata{}
	found.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "",
		Version: "v1",
		Kind:    "Service",
	})
	err := r.Get(ctx, types.NamespacedName{
		Name:      svc.Name,
		Namespace: svc.Namespace,
	}, found)
	if err != nil {
		if errors.IsNotFound(err) {
			err = r.Create(ctx, svc)
			if err != nil {
				log.Error(err, "Could not create service")
				return &reconcile.Result{}, err
			}
			log.Info("Created service " + svc.Name)
			log.V(9).Info("Created service ", "name", svc)
			return nil, nil
		}
		log.Error(err, "Could not get service")
		return &reconcile.Result{}, err
	}
	return nil, nil
}

func (r *SearchReconciler) createDatabaseSecret(ctx context.Context, secret *corev1.Secret) (*reconcile.Result, error) {
	found := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{
		Name:      secret.Name,
		Namespace: secret.Namespace,
	}, found)
	if err != nil {
		if errors.IsNotFound(err) {
			// generate password only when certain secret doesn't exist
			if p, ok := secret.StringData["database-password"]; ok && len(p) == 0 {
				secret.StringData["database-password"] = generatePass(16)
			}
			err = r.Create(ctx, secret)
			if err != nil {
				log.Error(err, "Could not create secret")
				return &reconcile.Result{}, err
			}
			log.Info("Created secret " + secret.Name)
			return nil, nil
		}
		log.Error(err, "Could not get secret")
		return &reconcile.Result{}, err
	}
	return nil, nil
}

func generatePass(length int) string {
	chars := "ABCDEFGHIJKLMNOPQRSTUVWXYZ" +
		"abcdefghijklmnopqrstuvwxyz" +
		"0123456789"

	buf := make([]byte, length)
	for i := 0; i < length; i++ {
		nBig, _ := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		buf[i] = chars[nBig.Int64()]
	}
	return string(buf)
}

func DeploymentEquals(current, new *appsv1.Deployment) bool {
	return equality.Semantic.DeepEqual(current.Spec, new.Spec)
}

// update status condition in search instance
func updateStatusCondition(instance *searchv1alpha1.Search, podList *corev1.PodList) {
	var podCondition metav1.Condition
	var readyType string

	for _, searchPod := range podList.Items {
		readyType = "Ready--" + strings.Join(strings.Split(searchPod.Name, "-")[:2], "-")
		for _, condition := range searchPod.Status.Conditions {
			//check for condition type 'Ready'
			if condition.Type == "Ready" &&
				(((metav1.Condition{}) == podCondition) || // condition is empty
					// status exists from a previous replica, but the new replica has a non-ready status
					((metav1.Condition{}) != podCondition && condition.Status != corev1.ConditionTrue)) {
				podCondition = metav1.Condition{
					Type:   readyType,
					Status: metav1.ConditionStatus(condition.Status),
				}
				// These are optional fields in the pod, but required in Search Instance
				// Check before assigning to avoid Error:
				// Invalid value: "": status.conditions.reason in body should be at least 1 chars long
				if !condition.LastTransitionTime.IsZero() {
					podCondition.LastTransitionTime = condition.LastTransitionTime
				}
				if len(condition.Reason) > 0 {
					podCondition.Reason = condition.Reason
				} else {
					podCondition.Reason = "None"
				}
				if len(condition.Message) > 0 {
					podCondition.Message = condition.Message
				} else {
					podCondition.Message = "None"
				}
				log.V(3).Info("podCondition: ", searchPod.Name, podCondition)
				break
			}
		}
	}
	var podPresent bool // bool to check if status for this pod already exists in Search instance
	for i, instanceCondition := range instance.Status.Conditions {
		// replace only for "Ready" condition and if the podCondition is not empty
		if instanceCondition.Type == readyType && (metav1.Condition{}) != podCondition {

			podPresent = true // status for this pod already exists in Search instance
			// replace instance with the latest condition for this pod
			instance.Status.Conditions[i] = podCondition
			break
		}
	}
	// append if the podCondition is not empty
	if !podPresent && (metav1.Condition{}) != podCondition { // status for this pod doesn't exist in Search instance
		instance.Status.Conditions = append(instance.Status.Conditions,
			podCondition)
	}
}

// check if labels has 'component: search-operator'
func searchLabels(labels map[string]string) bool {
	value, ok := labels["component"]
	return ok && value == "search-v2-operator"
}

const (
	externalDBCAVolumeName = "search-external-db-ca"
	externalDBCAMountPath  = "/sslcert-ca"
	externalDBCAPath       = externalDBCAMountPath + "/" + externalDBCAKey
)

// externalDBTLSEnvVars are derived from the external database configuration.
var externalDBTLSEnvVars = []string{"DB_SSL_MODE", "DB_SSLROOTCERT"}

// externalDBLibpqEnvVars are filtered from custom env to keep workload
// TLS settings consistent with preflight validation. pgx can read
// PGSSLROOTCERT when sslrootcert is omitted from the connection string.
var externalDBLibpqEnvVars = []string{"PGSSLROOTCERT"}

func removeEnvVars(env []corev1.EnvVar, names ...string) []corev1.EnvVar {
	return slices.DeleteFunc(env, func(entry corev1.EnvVar) bool {
		return slices.Contains(names, entry.Name)
	})
}

// setExternalPostgresEnv places external DB variables before custom
// environment variables so Kubernetes can expand $(VAR) references.
func setExternalPostgresEnv(
	env []corev1.EnvVar,
	db *ExternalDBConfig,
	secretName, userKey, passwordKey string,
) []corev1.EnvVar {
	env = removeEnvVars(env, slices.Concat(
		[]string{"DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASS"},
		externalDBTLSEnvVars,
		externalDBLibpqEnvVars,
	)...)

	dbEnv := []corev1.EnvVar{
		newEnvVar("DB_HOST", strings.ReplaceAll(db.Host, "$", "$$")),
		newEnvVar("DB_PORT", db.Port),
		// Escape dollar signs to prevent Kubernetes environment variable expansion.
		newEnvVar("DB_NAME", strings.ReplaceAll(db.Database, "$", "$$")),
		newSecretEnvVar("DB_USER", userKey, secretName),
		newSecretEnvVar("DB_PASS", passwordKey, secretName),
		newEnvVar("DB_SSL_MODE", externalDBSSLMode(db)),
	}
	if useExternalDBCA(db) {
		dbEnv = append(dbEnv, newEnvVar("DB_SSLROOTCERT", externalDBCAPath))
	}
	return append(dbEnv, env...)
}

// externalDBCAVolume projects only ca.crt from the customer-owned ConfigMap.
func externalDBCAVolume(configMapName string) corev1.Volume {
	return corev1.Volume{
		Name: externalDBCAVolumeName,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: configMapName},
				Items:                []corev1.KeyToPath{{Key: externalDBCAKey, Path: externalDBCAKey}},
			},
		},
	}
}

func externalDBCAVolumeMount() corev1.VolumeMount {
	return corev1.VolumeMount{
		Name:      externalDBCAVolumeName,
		MountPath: externalDBCAMountPath,
		ReadOnly:  true,
	}
}

func useExternalDBCA(db *ExternalDBConfig) bool {
	return db != nil && db.CAConfigMap != ""
}
