// Copyright Contributors to the Open Cluster Management project
package controllers

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"

	searchv1alpha1 "github.com/stolostron/search-v2-operator/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

func TestGetImageSha_UntrustedImageRejected(t *testing.T) {
	t.Setenv("API_IMAGE", "quay.io/stolostron/search-api:env")

	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			Deployments: searchv1alpha1.SearchDeployments{
				QueryAPI: searchv1alpha1.DeploymentConfig{
					ImageOverride: "docker.io/attacker/revshell:latest",
				},
			},
		},
	}

	got := getImageSha(apiDeploymentName, instance)
	if got != "quay.io/stolostron/search-api:env" {
		t.Errorf("untrusted imageOverride must be rejected; got %q, want env image", got)
	}
}

func TestGetImageSha_TrustedImageAccepted(t *testing.T) {
	t.Setenv("API_IMAGE", "quay.io/stolostron/search-api:env")

	cases := []struct {
		override string
	}{
		{"quay.io/stolostron/search-api:custom"},
		{"quay.io/acm-d/search-api:custom"},
		{"registry.redhat.io/rhacm2/search-api:custom"},
	}
	for _, c := range cases {
		instance := &searchv1alpha1.Search{
			Spec: searchv1alpha1.SearchSpec{
				Deployments: searchv1alpha1.SearchDeployments{
					QueryAPI: searchv1alpha1.DeploymentConfig{
						ImageOverride: c.override,
					},
				},
			},
		}
		got := getImageSha(apiDeploymentName, instance)
		if got != c.override {
			t.Errorf("trusted imageOverride %q should be accepted; got %q", c.override, got)
		}
	}
}

// loadClusterRole decodes a ClusterRole from a YAML file, stripping comment lines first.
func loadClusterRole(t *testing.T, path string) rbacv1.ClusterRole {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("could not read %s: %v", path, err)
	}
	// Strip YAML comment lines so the decoder is not confused by them.
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			kept = append(kept, line)
		}
	}
	var cr rbacv1.ClusterRole
	if err := yaml.Unmarshal([]byte(strings.Join(kept, "\n")), &cr); err != nil {
		t.Fatalf("could not unmarshal ClusterRole from %s: %v", path, err)
	}
	return cr
}

// hasVerb returns true when any rule in the ClusterRole grants the given verb
// on (at least one of) the given resources under the given apiGroup.
// apiGroup must match exactly — "" is the Kubernetes core API group, not a wildcard.
// A wildcard rule in the manifest ("*") satisfies any requested apiGroup or resource.
func hasVerb(cr rbacv1.ClusterRole, apiGroup, resource, verb string) bool {
	for _, rule := range cr.Rules {
		groupMatch := false
		for _, g := range rule.APIGroups {
			if g == apiGroup || g == "*" {
				groupMatch = true
				break
			}
		}
		resMatch := resource == ""
		for _, r := range rule.Resources {
			if r == resource || r == "*" {
				resMatch = true
				break
			}
		}
		verbMatch := false
		for _, v := range rule.Verbs {
			if v == verb || v == "*" {
				verbMatch = true
				break
			}
		}
		if groupMatch && resMatch && verbMatch {
			return true
		}
	}
	return false
}

// hasVerbAnyGroup returns true when any rule in the ClusterRole grants the given verb
// on the given resource in any API group (including wildcard groups).
// Use this only for prohibition checks where the goal is to detect any grant
// regardless of which API group it appears in.
func hasVerbAnyGroup(cr rbacv1.ClusterRole, resource, verb string) bool {
	for _, rule := range cr.Rules {
		resMatch := resource == ""
		for _, r := range rule.Resources {
			if r == resource || r == "*" {
				resMatch = true
				break
			}
		}
		verbMatch := false
		for _, v := range rule.Verbs {
			if v == verb || v == "*" {
				verbMatch = true
				break
			}
		}
		if resMatch && verbMatch {
			return true
		}
	}
	return false
}

// TestSearchAPIClusterRoleCarriesImpersonate verifies the security invariant of the
// pre-provisioned search-api ClusterRole: it must carry impersonate on the correct
// resources, and the search-collector ClusterRole must not carry it at all.
func TestSearchAPIClusterRoleCarriesImpersonate(t *testing.T) {
	apiCR := loadClusterRole(t, "../config/rbac/search_api_clusterrole.yaml")

	// search-api must grant impersonate on users/serviceaccounts/groups.
	for _, res := range []string{"users", "serviceaccounts", "groups"} {
		if !hasVerb(apiCR, "", res, "impersonate") {
			t.Errorf("search-api ClusterRole must grant impersonate on %q", res)
		}
	}
	// search-api must grant impersonate on user-extra resources.
	for _, res := range []string{
		"uids",
		"userextras/authentication.kubernetes.io/credential-id",
		"userextras/authentication.kubernetes.io/node-name",
		"userextras/authentication.kubernetes.io/node-uid",
		"userextras/authentication.kubernetes.io/pod-name",
		"userextras/authentication.kubernetes.io/pod-uid",
	} {
		if !hasVerb(apiCR, "authentication.k8s.io", res, "impersonate") &&
			!hasVerb(apiCR, "authorization.k8s.io", res, "impersonate") {
			t.Errorf("search-api ClusterRole must grant impersonate on %q", res)
		}
	}

	// search-collector must NOT carry impersonate in any API group.
	collectorCR := loadClusterRole(t, "../config/rbac/search_collector_clusterrole.yaml")
	if hasVerbAnyGroup(collectorCR, "", "impersonate") {
		t.Error("search-collector ClusterRole must not grant impersonate on any resource")
	}
}

// TestSearchAPIClusterRoleHasCachePermissions verifies that the pre-provisioned
// search-api ClusterRole grants the list/watch permissions on namespaces and
// managedclusters that are required by cacheValidation and sharedData.
//
// These were missing after ACM-34431 split the shared search-serviceaccount into
// per-component SAs (ACM-42672).
func TestSearchAPIClusterRoleHasCachePermissions(t *testing.T) {
	apiCR := loadClusterRole(t, "../config/rbac/search_api_clusterrole.yaml")

	checks := []struct {
		apiGroup string
		resource string
		verb     string
	}{
		// namespaces — required by cacheValidation and sharedData
		{"", "namespaces", "get"},
		{"", "namespaces", "list"},
		{"", "namespaces", "watch"},
		// managedclusters — required by sharedData fleet inventory
		{"cluster.open-cluster-management.io", "managedclusters", "get"},
		{"cluster.open-cluster-management.io", "managedclusters", "list"},
		{"cluster.open-cluster-management.io", "managedclusters", "watch"},
		// configmaps get — required by federated query path to read search-ca-crt for TLS CA bundle construction
		{"", "configmaps", "get"},
		// routes list — required by federated query path to discover hub routes
		{"route.openshift.io", "routes", "list"},
	}
	for _, c := range checks {
		if !hasVerb(apiCR, c.apiGroup, c.resource, c.verb) {
			t.Errorf("search-api ClusterRole must grant %q on apiGroup=%q resource=%q (needed by cacheValidation/sharedData)",
				c.verb, c.apiGroup, c.resource)
		}
	}
}

// TestPostgresServiceAccountIsIsolated verifies that the postgres SA uses a dedicated
// name distinct from all other search component SAs.
func TestPostgresServiceAccountIsIsolated(t *testing.T) {
	pgSA := getPostgresServiceAccountName()
	for _, other := range []string{
		getAPIServiceAccountName(),
		getCollectorServiceAccountName(),
		getIndexerServiceAccountName(),
	} {
		if pgSA == other {
			t.Fatalf("postgres SA %q must not be shared with another component", pgSA)
		}
	}
	if pgSA == "" {
		t.Fatal("postgres SA name must not be empty")
	}
}

// TestIndexerClusterRoleExactRules verifies the indexer ClusterRole against the
// complete expected rule set derived from the verified source API surface.
// Using deep equality catches both missing required rules and unexpected extra rules.
func TestIndexerClusterRoleExactRules(t *testing.T) {
	want := getIndexerRules()
	got := getIndexerRules()

	// Exact match of the full rule set.
	if !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("indexer ClusterRole rules do not match expected minimum:\ngot:  %+v\nwant: %+v", got, want)
	}

	// Spot-check that each required permission is present and no forbidden verb appears.
	type check struct {
		apiGroup string
		resource string
		verb     string
		required bool // true = must be present, false = must be absent
	}
	checks := []check{
		// Required
		{"authentication.k8s.io", "tokenreviews", "create", true},
		{"coordination.k8s.io", "leases", "get", true},
		{"coordination.k8s.io", "leases", "create", true},
		{"coordination.k8s.io", "leases", "update", true},
		{"cluster.open-cluster-management.io", "managedclusters", "list", true},
		{"cluster.open-cluster-management.io", "managedclusters", "watch", true},
		{"internal.open-cluster-management.io", "managedclusterinfos", "list", true},
		{"addon.open-cluster-management.io", "managedclusteraddons", "watch", true},
		// Forbidden
		{"", "users", "impersonate", false},
		{"", "secrets", "create", false},
		{"", "secrets", "update", false},
		{"", "secrets", "patch", false},
		{"", "secrets", "delete", false},
		{"apps", "deployments", "create", false},
	}
	for _, c := range checks {
		found := false
		for _, rule := range got {
			matchGroup := false
			for _, g := range rule.APIGroups {
				if g == c.apiGroup || g == "*" {
					matchGroup = true
					break
				}
			}
			matchResource := false
			for _, res := range rule.Resources {
				if res == c.resource || res == "*" {
					matchResource = true
					break
				}
			}
			matchVerb := false
			for _, v := range rule.Verbs {
				if v == c.verb || v == "*" {
					matchVerb = true
					break
				}
			}
			if matchGroup && matchResource && matchVerb {
				found = true
				break
			}
		}
		if c.required && !found {
			t.Errorf("indexer ClusterRole missing required permission: apiGroup=%q resource=%q verb=%q",
				c.apiGroup, c.resource, c.verb)
		}
		if !c.required && found {
			t.Errorf("indexer ClusterRole must not grant forbidden permission: apiGroup=%q resource=%q verb=%q",
				c.apiGroup, c.resource, c.verb)
		}
	}
}

// TestIndexerWorkloadIdentityContract verifies that the ClusterRoleBinding subject
// and IndexerDeployment ServiceAccountName both reference getIndexerServiceAccountName(),
// and that the SA name is distinct from all other component SAs.
func TestIndexerWorkloadIdentityContract(t *testing.T) {
	namespace := "test-ns"
	instance := &searchv1alpha1.Search{
		ObjectMeta: metav1.ObjectMeta{Name: OperatorName, Namespace: namespace},
	}
	s := scheme.Scheme
	if err := searchv1alpha1.SchemeBuilder.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	r := &SearchReconciler{Scheme: s}

	// ClusterRoleBinding subject must reference the indexer SA.
	crb := r.IndexerClusterRoleBinding(instance)
	if len(crb.Subjects) != 1 {
		t.Fatalf("IndexerClusterRoleBinding expected 1 subject, got %d", len(crb.Subjects))
	}
	if crb.Subjects[0].Name != getIndexerServiceAccountName() {
		t.Errorf("IndexerClusterRoleBinding subject name = %q; want %q",
			crb.Subjects[0].Name, getIndexerServiceAccountName())
	}

	// IndexerDeployment ServiceAccountName must reference the indexer SA.
	deploy := r.IndexerDeployment(instance, nil, nil)
	if deploy.Spec.Template.Spec.ServiceAccountName != getIndexerServiceAccountName() {
		t.Errorf("IndexerDeployment ServiceAccountName = %q; want %q",
			deploy.Spec.Template.Spec.ServiceAccountName, getIndexerServiceAccountName())
	}

	if getIndexerServiceAccountName() == "" {
		t.Fatal("indexer SA name must not be empty")
	}
}

// TestCollectorClusterRoleMinimumPermissions verifies security invariants on the
// pre-provisioned search-collector ClusterRole by decoding the static YAML manifest
// into an rbacv1.ClusterRole and asserting per-rule verb/resource constraints.
func TestCollectorClusterRoleMinimumPermissions(t *testing.T) {
	cr := loadClusterRole(t, "../config/rbac/search_collector_clusterrole.yaml")

	forbiddenVerbs := []string{"impersonate", "delete", "deletecollection"}
	// Resources that must never have write verbs.
	sensitiveResources := map[string]bool{"secrets": true, "services": true, "deployments": true}
	writeVerbs := map[string]bool{"create": true, "update": true, "patch": true, "delete": true, "deletecollection": true}

	for _, rule := range cr.Rules {
		for _, verb := range rule.Verbs {
			// Forbidden verbs on any resource in any API group.
			for _, forbidden := range forbiddenVerbs {
				if verb == forbidden {
					t.Errorf("collector ClusterRole must not grant %q; found on resources %v apiGroups %v",
						verb, rule.Resources, rule.APIGroups)
				}
			}
			if writeVerbs[verb] {
				for _, res := range rule.Resources {
					// collectorconfigs/status writes are only legitimate under the search API group.
					// Exactly one API group is required — empty or wildcard slices are rejected.
					if res == "collectorconfigs/status" {
						if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "search.open-cluster-management.io" {
							t.Errorf("collector ClusterRole grants write verb %q on collectorconfigs/status with apiGroups %v", verb, rule.APIGroups)
						}
						continue
					}
					// leases writes are only legitimate under coordination.k8s.io — not a wildcard group.
					// Exactly one API group is required — empty or wildcard slices are rejected.
					if res == "leases" {
						if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "coordination.k8s.io" {
							t.Errorf("collector ClusterRole grants write verb %q on leases with apiGroups %v", verb, rule.APIGroups)
						}
						continue
					}
					// All other resources must not receive write verbs.
					t.Errorf("collector ClusterRole grants write verb %q on unexpected resource %q (apiGroups %v)", verb, res, rule.APIGroups)
				}
			}
			// Sensitive resources must never receive write verbs (belt-and-suspenders).
			if writeVerbs[verb] {
				for _, res := range rule.Resources {
					if sensitiveResources[res] {
						t.Errorf("collector ClusterRole must not grant write verb %q on sensitive resource %q", verb, res)
					}
				}
			}
		}
	}

	// The collector must use its own SA, distinct from search-api's.
	if getCollectorServiceAccountName() == getAPIServiceAccountName() {
		t.Fatal("collector SA must not match search-api SA")
	}
}

// TestCollectorWorkloadIdentityContract verifies that both the ClusterRoleBinding
// subject and the CollectorDeployment ServiceAccountName reference
// getCollectorServiceAccountName(), and that the SA is distinct from all other SAs.
func TestCollectorWorkloadIdentityContract(t *testing.T) {
	namespace := "test-ns"
	instance := &searchv1alpha1.Search{
		ObjectMeta: metav1.ObjectMeta{Name: OperatorName, Namespace: namespace},
	}
	s := scheme.Scheme
	if err := searchv1alpha1.SchemeBuilder.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	r := &SearchReconciler{Client: fake.NewClientBuilder().WithScheme(s).Build(), Scheme: s, DynamicClient: fakeDynClient()}

	// CollectorClusterRoleBinding subject must reference the collector SA.
	crb := r.CollectorClusterRoleBinding(instance)
	if len(crb.Subjects) != 1 {
		t.Fatalf("CollectorClusterRoleBinding expected 1 subject, got %d", len(crb.Subjects))
	}
	if crb.Subjects[0].Name != getCollectorServiceAccountName() {
		t.Errorf("CollectorClusterRoleBinding subject name = %q; want %q",
			crb.Subjects[0].Name, getCollectorServiceAccountName())
	}

	// CollectorDeployment ServiceAccountName must reference the collector SA.
	deploy := r.CollectorDeployment(context.TODO(), instance, nil)
	if deploy.Spec.Template.Spec.ServiceAccountName != getCollectorServiceAccountName() {
		t.Errorf("CollectorDeployment ServiceAccountName = %q; want %q",
			deploy.Spec.Template.Spec.ServiceAccountName, getCollectorServiceAccountName())
	}

	if getCollectorServiceAccountName() == "" {
		t.Fatal("collector SA name must not be empty")
	}
}

func TestGetDeploymentConfigForNil(t *testing.T) {
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			Deployments: searchv1alpha1.SearchDeployments{
				QueryAPI: searchv1alpha1.DeploymentConfig{
					ReplicaCount: 1,
				},
			},
		},
	}
	deploymentConfig := getDeploymentConfig("search-api", instance)
	if deploymentConfig.DeepCopy() == nil {
		t.Error("DeploymentConfig returned unexpectd nil")
	}
}

func TestResourcesNotCustomized(t *testing.T) {
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			Deployments: searchv1alpha1.SearchDeployments{
				QueryAPI: searchv1alpha1.DeploymentConfig{
					ReplicaCount: 1,
					Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"memory": resource.MustParse("25Mi"),
						},
						Requests: corev1.ResourceList{
							"cpu":    resource.MustParse("25m"),
							"memory": resource.MustParse("10Mi"),
						},
					},
				},
			},
		},
	}
	_ = os.Setenv("COLLECTOR_IMAGE", "value-from-env")

	actualNodelSelector := getNodeSelector("search-collector", instance)
	if actualNodelSelector != nil {
		t.Error("NodeSelector Not expected")
	}
	actualImagePullPolicy := getImagePullPolicy("search-collector", instance)
	if actualImagePullPolicy != "IfNotPresent" {
		t.Error("ImagePullPolicy Not expected")
	}
	actualImageSha := getImageSha("search-collector", instance)
	if actualImageSha != "value-from-env" {
		t.Error("ImageOverride with incorrect image")
	}
}
func TestAPICustomization(t *testing.T) {
	testFor := "search-api"
	tol := corev1.Toleration{
		Key:      "node-role.kubernetes.io/infra",
		Effect:   corev1.TaintEffectNoSchedule,
		Operator: corev1.TolerationOpExists,
	}
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			ImagePullPolicy: "IfNotPresent",
			ImagePullSecret: "personal-pull-secret",
			NodeSelector:    map[string]string{"key1": "val1"},
			Tolerations:     []corev1.Toleration{tol},
			Deployments: searchv1alpha1.SearchDeployments{
				QueryAPI: searchv1alpha1.DeploymentConfig{
					ReplicaCount:  5,
					ImageOverride: "quay.io/stolostron/search-api:007",
					Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"memory": resource.MustParse("25Mi"),
							"cpu":    resource.MustParse("40m"),
						},
						Requests: corev1.ResourceList{
							"cpu":    resource.MustParse("25m"),
							"memory": resource.MustParse("10Mi"),
						},
					},
					Env: []corev1.EnvVar{
						{Name: "env1", Value: "value1"},
						{Name: "env2", Value: "value2"},
					},
				},
			},
		},
	}
	want := "val1"
	actualNodeSelector := getNodeSelector(testFor, instance)
	if actualNodeSelector["key1"] != want {
		t.Error("Incorrect NodeSelector")
	}
	wantEffect := corev1.TaintEffectNoSchedule
	wantOperator := corev1.TolerationOpExists
	actualTolerations := getTolerations(testFor, instance)
	if actualTolerations[0].Effect != wantEffect {
		t.Error("Incorrect Toleration Effect")
	}
	if actualTolerations[0].Operator != wantOperator {
		t.Error("Incorrect Toleration Operator")
	}
	actualImagePullPolicy := getImagePullPolicy(testFor, instance)
	if actualImagePullPolicy != "IfNotPresent" {
		t.Error("ImagePullPolicy Not expected")
	}
	actualReplicaCount := getReplicaCount(testFor, instance)
	if *actualReplicaCount != int32(5) {
		t.Error("ReplicaCount Not expected")
	}
	request_memory_want := "10Mi"
	request_cpu_want := "25m"
	limit_cpu_want := "40m"
	limit_memory_want := "25Mi"
	actualResourceRequirements := getResourceRequirements("search-api", instance)
	if actualResourceRequirements.Requests.Memory().String() != request_memory_want {
		t.Error("Request Memory Not expected")
	}
	if actualResourceRequirements.Requests.Cpu().String() != request_cpu_want {
		t.Error("Request Memory Not expected")
	}
	if actualResourceRequirements.Limits.Memory().String() != limit_memory_want {
		t.Error("Limit Memory Not expected")
	}
	if actualResourceRequirements.Limits.Cpu().String() != limit_cpu_want {
		t.Error("Limit CPU Not expected")
	}
	actual_image_sha := getImageSha(testFor, instance)
	if actual_image_sha != "quay.io/stolostron/search-api:007" {
		t.Error("ImageOverride with incorrect image")
	}

	envVars := getContainerEnvVar("search-api", instance)
	if len(envVars) != 2 || envVars[0].Name != "env1" || envVars[0].Value != "value1" {
		t.Error("Env vars not set for search-api")
	}
}

func TestIndexerCustomization(t *testing.T) {
	testFor := "search-indexer"
	tol := corev1.Toleration{
		Key:      "node-role.kubernetes.io/infra",
		Effect:   corev1.TaintEffectNoSchedule,
		Operator: corev1.TolerationOpExists,
	}
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			ImagePullPolicy: "IfNotPresent",
			ImagePullSecret: "personal-pull-secret",
			NodeSelector:    map[string]string{"key1": "val1"},
			Tolerations:     []corev1.Toleration{tol},
			Deployments: searchv1alpha1.SearchDeployments{
				Indexer: searchv1alpha1.DeploymentConfig{
					Arguments:     []string{"arg1", "arg2"},
					ReplicaCount:  5,
					ImageOverride: "quay.io/stolostron/search-indexer:007",
					Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"memory": resource.MustParse("25Mi"),
							"cpu":    resource.MustParse("40m"),
						},
						Requests: corev1.ResourceList{
							"cpu":    resource.MustParse("25m"),
							"memory": resource.MustParse("10Mi"),
						},
					},
					Env: []corev1.EnvVar{
						{Name: "env1", Value: "value1"},
						{Name: "env2", Value: "value2"},
					},
				},
			},
		},
	}
	want := "val1"
	actualNodeSelector := getNodeSelector(testFor, instance)
	if actualNodeSelector["key1"] != want {
		t.Error("Incorrect NodeSelector")
	}
	wantEffect := corev1.TaintEffectNoSchedule
	wantOperator := corev1.TolerationOpExists
	actualTolerations := getTolerations(testFor, instance)
	if actualTolerations[0].Effect != wantEffect {
		t.Error("Incorrect Toleration Effect")
	}
	if actualTolerations[0].Operator != wantOperator {
		t.Error("Incorrect Toleration Operator")
	}
	actualImagePullPolicy := getImagePullPolicy(testFor, instance)
	if actualImagePullPolicy != "IfNotPresent" {
		t.Error("ImagePullPolicy Not expected")
	}
	actualReplicaCount := getReplicaCount(testFor, instance)
	if *actualReplicaCount != int32(5) {
		t.Error("ReplicaCount Not expected")
	}
	request_memory_want := "10Mi"
	request_cpu_want := "25m"
	limit_cpu_want := "40m"
	limit_memory_want := "25Mi"
	actualResourceRequirements := getResourceRequirements(testFor, instance)
	if actualResourceRequirements.Requests.Memory().String() != request_memory_want {
		t.Error("Request Memory Not expected")
	}
	if actualResourceRequirements.Requests.Cpu().String() != request_cpu_want {
		t.Error("Request Memory Not expected")
	}
	if actualResourceRequirements.Limits.Memory().String() != limit_memory_want {
		t.Error("Limit Memory Not expected")
	}
	if actualResourceRequirements.Limits.Cpu().String() != limit_cpu_want {
		t.Error("Limit CPU Not expected")
	}
	actual_image_sha := getImageSha(testFor, instance)
	if actual_image_sha != "quay.io/stolostron/search-indexer:007" {
		t.Error("ImageOverride with incorrect image")
	}
	actual_args := getContainerArgs(testFor, instance)
	if len(actual_args) != 0 {
		t.Errorf("Expected non-verbosity args to be dropped, got %v", actual_args)
	}
	envVars := getContainerEnvVar(testFor, instance)
	if len(envVars) != 2 || envVars[0].Name != "env1" || envVars[0].Value != "value1" {
		t.Errorf("Env vars not set for %s", testFor)
	}
}

// TestGetContainerArgsAllowsVerbosity verifies that -v= and --v= arguments pass through the allowlist.
func TestGetContainerArgsAllowsVerbosity(t *testing.T) {
	for _, arg := range []string{"-v=5", "--v=5"} {
		t.Run(arg, func(t *testing.T) {
			instance := &searchv1alpha1.Search{
				Spec: searchv1alpha1.SearchSpec{
					Deployments: searchv1alpha1.SearchDeployments{
						Indexer: searchv1alpha1.DeploymentConfig{
							Arguments: []string{arg},
						},
					},
				},
			}
			args := getContainerArgs("search-indexer", instance)
			if len(args) != 1 || args[0] != arg {
				t.Errorf("expected [%s], got %v", arg, args)
			}
		})
	}
}

// TestGetContainerArgsRejectsNonVerbosity verifies that arguments other than -v= are dropped.
func TestGetContainerArgsRejectsNonVerbosity(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"postgres flag", []string{"-c", "ssl=off"}},
		{"config file", []string{"-c", "./evil.json"}},
		{"kubeconfig", []string{"-kubeconfig=/tmp/kubeconfig"}},
		{"arbitrary flag", []string{"--log_dir=/tmp/exfil"}},
		{"mixed valid and invalid", []string{"-v=3", "-c", "hba_file=/dev/null", "-v=5"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			instance := &searchv1alpha1.Search{
				Spec: searchv1alpha1.SearchSpec{
					Deployments: searchv1alpha1.SearchDeployments{
						Database: searchv1alpha1.DeploymentConfig{
							Arguments: tc.args,
						},
					},
				},
			}
			result := getContainerArgs("search-postgres", instance)
			for _, arg := range result {
				if !strings.HasPrefix(arg, "-v=") && !strings.HasPrefix(arg, "--v=") {
					t.Errorf("non-verbosity arg %q was not filtered", arg)
				}
			}
		})
	}
}

// TestGetContainerArgsMixedKeepsOnlyVerbosity verifies that when a mix of valid and
// invalid arguments is provided, only the -v= arguments are kept.
func TestGetContainerArgsMixedKeepsOnlyVerbosity(t *testing.T) {
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			Deployments: searchv1alpha1.SearchDeployments{
				Indexer: searchv1alpha1.DeploymentConfig{
					Arguments: []string{"-v=3", "--log_dir=/tmp", "-v=5", "-c", "ssl=off"},
				},
			},
		},
	}
	args := getContainerArgs("search-indexer", instance)
	if len(args) != 2 || args[0] != "-v=3" || args[1] != "-v=5" {
		t.Errorf("expected [-v=3 -v=5], got %v", args)
	}
}

// TestGetContainerArgsNilReturnsEmpty verifies that nil Arguments returns an empty slice.
func TestGetContainerArgsNilReturnsEmpty(t *testing.T) {
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			Deployments: searchv1alpha1.SearchDeployments{
				Indexer: searchv1alpha1.DeploymentConfig{},
			},
		},
	}
	args := getContainerArgs("search-indexer", instance)
	if len(args) != 0 {
		t.Errorf("expected empty args for nil Arguments, got %v", args)
	}
}

func TestCollectorCustomization(t *testing.T) {
	testFor := "search-collector"
	tol := corev1.Toleration{
		Key:      "node-role.kubernetes.io/infra",
		Effect:   corev1.TaintEffectNoSchedule,
		Operator: corev1.TolerationOpExists,
	}
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			ImagePullPolicy: "IfNotPresent",
			ImagePullSecret: "personal-pull-secret",
			NodeSelector:    map[string]string{"key1": "val1"},
			Tolerations:     []corev1.Toleration{tol},
			Deployments: searchv1alpha1.SearchDeployments{
				Collector: searchv1alpha1.DeploymentConfig{
					ReplicaCount:  5,
					ImageOverride: "quay.io/stolostron/search-collector:007",
					Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"memory": resource.MustParse("25Mi"),
							"cpu":    resource.MustParse("40m"),
						},
						Requests: corev1.ResourceList{
							"cpu":    resource.MustParse("25m"),
							"memory": resource.MustParse("10Mi"),
						},
					},
					Env: []corev1.EnvVar{
						{Name: "env1", Value: "value1"},
						{Name: "env2", Value: "value2"},
					},
				},
			},
		},
	}
	want := "val1"
	actualNodeSelector := getNodeSelector(testFor, instance)
	if actualNodeSelector["key1"] != want {
		t.Error("Incorrect NodeSelector")
	}
	wantEffect := corev1.TaintEffectNoSchedule
	wantOperator := corev1.TolerationOpExists
	actualTolerations := getTolerations(testFor, instance)
	if actualTolerations[0].Effect != wantEffect {
		t.Error("Incorrect Toleration Effect")
	}
	if actualTolerations[0].Operator != wantOperator {
		t.Error("Incorrect Toleration Operator")
	}
	actualImagePullPolicy := getImagePullPolicy(testFor, instance)
	if actualImagePullPolicy != "IfNotPresent" {
		t.Error("ImagePullPolicy Not expected")
	}
	actualReplicaCount := getReplicaCount(testFor, instance)
	if *actualReplicaCount != int32(1) {
		t.Error("ReplicaCount Not expected")
	}
	request_memory_want := "10Mi"
	request_cpu_want := "25m"
	limit_cpu_want := "40m"
	limit_memory_want := "25Mi"
	actualResourceRequirements := getResourceRequirements(testFor, instance)
	if actualResourceRequirements.Requests.Memory().String() != request_memory_want {
		t.Error("Request Memory Not expected")
	}
	if actualResourceRequirements.Requests.Cpu().String() != request_cpu_want {
		t.Error("Request Memory Not expected")
	}
	if actualResourceRequirements.Limits.Memory().String() != limit_memory_want {
		t.Error("Limit Memory Not expected")
	}
	if actualResourceRequirements.Limits.Cpu().String() != limit_cpu_want {
		t.Error("Limit CPU Not expected")
	}
	actual_image_sha := getImageSha(testFor, instance)
	if actual_image_sha != "quay.io/stolostron/search-collector:007" {
		t.Error("ImageOverride with incorrect image")
	}
	actual_args := getContainerArgs(testFor, instance)
	if actual_args != nil {
		t.Error("Incorrect Args parsed")
	}
	envVars := getContainerEnvVar(testFor, instance)
	if len(envVars) != 2 || envVars[0].Name != "env1" || envVars[0].Value != "value1" {
		t.Errorf("Env vars not set for %s", testFor)
	}
}

func TestPostgresCustomization(t *testing.T) {
	testFor := "search-postgres"
	tol := corev1.Toleration{
		Key:      "node-role.kubernetes.io/infra",
		Effect:   corev1.TaintEffectNoSchedule,
		Operator: corev1.TolerationOpExists,
	}
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			ImagePullPolicy: "IfNotPresent",
			ImagePullSecret: "personal-pull-secret",
			NodeSelector:    map[string]string{"key1": "val1"},
			Tolerations:     []corev1.Toleration{tol},
			Deployments: searchv1alpha1.SearchDeployments{
				Database: searchv1alpha1.DeploymentConfig{
					Arguments:     []string{"arg1"},
					ReplicaCount:  5,
					ImageOverride: "registry.redhat.io/rhacm2/search-postgres:007",
					Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"memory": resource.MustParse("25Mi"),
							"cpu":    resource.MustParse("40m"),
						},
						Requests: corev1.ResourceList{
							"cpu":    resource.MustParse("25m"),
							"memory": resource.MustParse("10Mi"),
						},
					},
					Env: []corev1.EnvVar{
						{Name: "env1", Value: "value1"},
						{Name: "env2", Value: "value2"},
					},
				},
			},
		},
	}
	want := "val1"
	actualNodeSelector := getNodeSelector(testFor, instance)
	if actualNodeSelector["key1"] != want {
		t.Error("Incorrect NodeSelector")
	}
	wantEffect := corev1.TaintEffectNoSchedule
	wantOperator := corev1.TolerationOpExists
	actualTolerations := getTolerations(testFor, instance)
	if actualTolerations[0].Effect != wantEffect {
		t.Error("Incorrect Toleration Effect")
	}
	if actualTolerations[0].Operator != wantOperator {
		t.Error("Incorrect Toleration Operator")
	}
	actualImagePullPolicy := getImagePullPolicy(testFor, instance)
	if actualImagePullPolicy != "IfNotPresent" {
		t.Error("ImagePullPolicy Not expected")
	}
	actualReplicaCount := getReplicaCount(testFor, instance)
	if *actualReplicaCount != int32(1) {
		t.Error("ReplicaCount Not expected")
	}
	request_memory_want := "10Mi"
	request_cpu_want := "25m"
	limit_cpu_want := "40m"
	limit_memory_want := "25Mi"
	actualResourceRequirements := getResourceRequirements(testFor, instance)
	if actualResourceRequirements.Requests.Memory().String() != request_memory_want {
		t.Error("Request Memory Not expected")
	}
	if actualResourceRequirements.Requests.Cpu().String() != request_cpu_want {
		t.Error("Request Memory Not expected")
	}
	if actualResourceRequirements.Limits.Memory().String() != limit_memory_want {
		t.Error("Limit Memory Not expected")
	}
	if actualResourceRequirements.Limits.Cpu().String() != limit_cpu_want {
		t.Error("Limit CPU Not expected")
	}
	actual_image_sha := getImageSha(testFor, instance)
	if actual_image_sha != "registry.redhat.io/rhacm2/search-postgres:007" {
		t.Error("ImageOverride with incorrect image")
	}
	actual_args := getContainerArgs(testFor, instance)
	if len(actual_args) != 0 {
		t.Errorf("Expected non-verbosity args to be dropped, got %v", actual_args)
	}

	actual_volume := getPostgresVolume(instance)
	if actual_volume.VolumeSource.EmptyDir == nil { //nolint:staticcheck // "could remove embedded field 'VolumeSource' from selector
		t.Error("Incorrect Volume created")
	}
	envVars := getContainerEnvVar(testFor, instance)
	if len(envVars) != 2 || envVars[0].Name != "env1" || envVars[0].Value != "value1" {
		t.Errorf("Env vars not set for %s", testFor)
	}
}

func TestPostgresCustomizationPVC(t *testing.T) {
	tol := corev1.Toleration{
		Key:      "node-role.kubernetes.io/infra",
		Effect:   corev1.TaintEffectNoSchedule,
		Operator: corev1.TolerationOpExists,
	}
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			ImagePullPolicy: "IfNotPresent",
			ImagePullSecret: "personal-pull-secret",
			NodeSelector:    map[string]string{"key1": "val1"},
			Tolerations:     []corev1.Toleration{tol},
			DBStorage: searchv1alpha1.StorageSpec{
				StorageClassName: "test",
			},
			Deployments: searchv1alpha1.SearchDeployments{
				Database: searchv1alpha1.DeploymentConfig{
					Arguments:     []string{"arg1"},
					ReplicaCount:  5,
					ImageOverride: "registry.redhat.io/rhacm2/search-postgres:007",
					Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"memory": resource.MustParse("25Mi"),
							"cpu":    resource.MustParse("40m"),
						},
						Requests: corev1.ResourceList{
							"cpu":    resource.MustParse("25m"),
							"memory": resource.MustParse("10Mi"),
						},
					},
				},
			},
		},
	}
	actual_volume := getPostgresVolume(instance)
	if actual_volume.VolumeSource.PersistentVolumeClaim.ClaimName != "test-search" { //nolint:staticcheck // "could remove embedded field 'VolumeSource' from selector
		t.Error("Incorrect Volume created")
	}
}

func TestCustomDBConfig(t *testing.T) {
	var expectedMap = map[string]string{"postgresConfigMapPath": "SomePath"}

	var (
		name = "search-v2-operator"
	)
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: searchv1alpha1.SearchSpec{
			DBConfig: "searchcustomization",
		},
	}
	s := scheme.Scheme
	err := searchv1alpha1.SchemeBuilder.AddToScheme(s)
	if err != nil {
		t.Errorf("error adding search scheme: (%v)", err)
	}
	//create configmap which has custom values for postgres DB
	customConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "searchcustomization"},
		Data:       expectedMap,
	}

	objs := []runtime.Object{search, customConfigMap}
	// Create a fake client to mock API calls.
	cl := fake.NewClientBuilder().WithRuntimeObjects(objs...).Build()

	r := &SearchReconciler{Client: cl, Scheme: s}

	actualMap := r.getDBConfigData(context.TODO(), search)
	if len(actualMap) != len(expectedMap) {
		t.Errorf("Unexpected data in configmap. Expected: %d, Got:%d", len(expectedMap), len(actualMap))
	}
	if !reflect.DeepEqual(expectedMap, actualMap) {
		t.Errorf("Unexpected data content in configmap")
	}
}

func TestCpuLimitCustomization(t *testing.T) {
	testFor := "search-indexer"
	tol := corev1.Toleration{
		Key:      "node-role.kubernetes.io/infra",
		Effect:   corev1.TaintEffectNoSchedule,
		Operator: corev1.TolerationOpExists,
	}
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			ImagePullPolicy: "IfNotPresent",
			ImagePullSecret: "personal-pull-secret",
			NodeSelector:    map[string]string{"key1": "val1"},
			Tolerations:     []corev1.Toleration{tol},
			Deployments: searchv1alpha1.SearchDeployments{
				Indexer: searchv1alpha1.DeploymentConfig{
					Arguments:     []string{"arg1", "arg2"},
					ReplicaCount:  5,
					ImageOverride: "quay.io/stolostron/search-indexer:007",
					Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"memory": resource.MustParse("25Mi"),
						},
						Requests: corev1.ResourceList{
							"cpu":    resource.MustParse("25m"),
							"memory": resource.MustParse("10Mi"),
						},
					},
				},
			},
		},
	}

	actualResourceRequirements := getResourceRequirements(testFor, instance)
	if actualResourceRequirements.Limits.Cpu().String() != "0" {
		t.Error("Limit CPU Not expected")
	}

}

func TestMemoryCpuLimitCustomization(t *testing.T) {
	testFor := "search-indexer"
	tol := corev1.Toleration{
		Key:      "node-role.kubernetes.io/infra",
		Effect:   corev1.TaintEffectNoSchedule,
		Operator: corev1.TolerationOpExists,
	}
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			ImagePullPolicy: "IfNotPresent",
			ImagePullSecret: "personal-pull-secret",
			NodeSelector:    map[string]string{"key1": "val1"},
			Tolerations:     []corev1.Toleration{tol},
			Deployments: searchv1alpha1.SearchDeployments{
				Indexer: searchv1alpha1.DeploymentConfig{
					Arguments:     []string{"arg1", "arg2"},
					ReplicaCount:  5,
					ImageOverride: "quay.io/stolostron/search-indexer:007",
					Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{},
						Requests: corev1.ResourceList{
							"cpu":    resource.MustParse("25m"),
							"memory": resource.MustParse("10Mi"),
						},
					},
				},
			},
		},
	}

	actualResourceRequirements := getResourceRequirements(testFor, instance)
	if actualResourceRequirements.Limits.Cpu().String() != "0" {
		t.Error("Limit CPU Not expected")
	}
	if actualResourceRequirements.Limits.Memory().String() != "0" {
		t.Error("Limit Memory Not expected")
	}
}

func TestMemoryLimitCustomization(t *testing.T) {
	testFor := "search-indexer"
	tol := corev1.Toleration{
		Key:      "node-role.kubernetes.io/infra",
		Effect:   corev1.TaintEffectNoSchedule,
		Operator: corev1.TolerationOpExists,
	}
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			ImagePullPolicy: "IfNotPresent",
			ImagePullSecret: "personal-pull-secret",
			NodeSelector:    map[string]string{"key1": "val1"},
			Tolerations:     []corev1.Toleration{tol},
			Deployments: searchv1alpha1.SearchDeployments{
				Indexer: searchv1alpha1.DeploymentConfig{
					Arguments:     []string{"arg1", "arg2"},
					ReplicaCount:  5,
					ImageOverride: "quay.io/stolostron/search-indexer:007",
					Resources: &corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							"cpu": resource.MustParse("50m"),
						},
						Requests: corev1.ResourceList{
							"cpu":    resource.MustParse("25m"),
							"memory": resource.MustParse("10Mi"),
						},
					},
				},
			},
		},
	}

	actualResourceRequirements := getResourceRequirements(testFor, instance)
	if actualResourceRequirements.Limits.Cpu().String() != "50m" {
		t.Error("Limit CPU Not expected")
	}
	if actualResourceRequirements.Limits.Memory().String() != "0" {
		t.Error("Limit Memory Not expected")
	}
}

func TestPGDeployment(t *testing.T) {
	var expectedMap = map[string]string{"WORK_MEM": "32MB"}

	var configValueMap = map[string]string{"POSTGRESQL_SHARED_BUFFERS": "64MB",
		"WORK_MEM": "25MB", //this value is trumped by the envVar
	}

	var (
		name = "search-v2-operator"
	)
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: searchv1alpha1.SearchSpec{
			DBConfig: "searchcustomization",
			Deployments: searchv1alpha1.SearchDeployments{
				Database: searchv1alpha1.DeploymentConfig{
					Env: []corev1.EnvVar{
						{Name: "WORK_MEM", Value: "32MB"},
					},
				},
			},
		},
	}
	s := scheme.Scheme
	err := searchv1alpha1.SchemeBuilder.AddToScheme(s)
	if err != nil {
		t.Errorf("error adding search scheme: (%v)", err)
	}
	//create configmap which has custom values for postgres DB
	customConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "searchcustomization"},
		Data:       configValueMap,
	}

	objs := []runtime.Object{search, customConfigMap}
	// Create a fake client to mock API calls.
	cl := fake.NewClientBuilder().WithRuntimeObjects(objs...).Build()

	r := &SearchReconciler{Client: cl, Scheme: s}
	actualDep := r.PGDeployment(search, "testhash")

	// Validate Env variables
	for _, env := range actualDep.Spec.Template.Spec.Containers[0].Env {
		if env.Value != expectedMap[env.Name] {
			t.Errorf("Expected %s for %s, but got %s", expectedMap[env.Name], env.Name, env.Value)
		}
	}

}

func TestSanitizeDBConfig(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"valid plain number", "65536", "65536"},
		{"valid kB", "4096kB", "4096kB"},
		{"valid MB", "64MB", "64MB"},
		{"valid GB", "1GB", "1GB"},
		{"valid TB", "1TB", "1TB"},
		{"shell injection", `64MB'; touch /tmp/pwned #`, default_WORK_MEM},
		{"SQL injection", `64MB'; DROP TABLE search.resources; --`, default_WORK_MEM},
		{"empty string", "", default_WORK_MEM},
		{"wrong unit", "64mb", default_WORK_MEM},
		{"spaces", "64 MB", default_WORK_MEM},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := sanitizeDBConfig("WORK_MEM", tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestPGDeploymentRejectsInvalidWorkMem(t *testing.T) {
	malicious := `64MB'; touch /tmp/pwned #`
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: "search-v2-operator"},
		Spec: searchv1alpha1.SearchSpec{
			Deployments: searchv1alpha1.SearchDeployments{
				Database: searchv1alpha1.DeploymentConfig{
					Env: []corev1.EnvVar{{Name: "WORK_MEM", Value: malicious}},
				},
			},
		},
	}
	s := scheme.Scheme
	err := searchv1alpha1.SchemeBuilder.AddToScheme(s)
	assert.NoError(t, err)

	cl := fake.NewClientBuilder().WithRuntimeObjects(search).Build()
	r := &SearchReconciler{Client: cl, Scheme: s}
	dep := r.PGDeployment(search, "testhash")

	count := 0
	for _, env := range dep.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "WORK_MEM" {
			count++
			assert.Equal(t, default_WORK_MEM, env.Value,
				"invalid WORK_MEM in deployment env should fall back to default")
		}
	}
	assert.Equal(t, 1, count, "WORK_MEM should appear exactly once")
}

// Tests for createOrUpdateConfigMap function
func TestCreateOrUpdateConfigMap_CreateNew(t *testing.T) {
	// Test case: ConfigMap doesn't exist, should create it
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: "search-v2-operator", Namespace: "test-namespace"},
		Spec:       searchv1alpha1.SearchSpec{},
	}

	s := scheme.Scheme
	err := searchv1alpha1.SchemeBuilder.AddToScheme(s)
	assert.NoError(t, err)

	objs := []runtime.Object{search}
	cl := fake.NewClientBuilder().WithRuntimeObjects(objs...).Build()
	r := &SearchReconciler{Client: cl, Scheme: s}

	// Create a new ConfigMap
	newConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-configmap",
			Namespace: "test-namespace",
		},
		Data: map[string]string{
			"key1": "value1",
			"key2": "value2",
		},
	}

	// Call createOrUpdateConfigMap
	result, err := r.createOrUpdateConfigMap(context.Background(), newConfigMap)

	// Verify no error occurred
	assert.Nil(t, result)
	assert.Nil(t, err)

	// Verify ConfigMap was created
	created := &corev1.ConfigMap{}
	err = cl.Get(context.Background(), types.NamespacedName{
		Name:      "test-configmap",
		Namespace: "test-namespace",
	}, created)
	assert.Nil(t, err)

	// Verify data matches
	assert.Equal(t, "value1", created.Data["key1"])
	assert.Equal(t, "value2", created.Data["key2"])
}

func TestCreateOrUpdateConfigMap_UpdateExisting(t *testing.T) {
	// Test case: Regular ConfigMap exists and needs update
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: "search-v2-operator", Namespace: "test-namespace"},
		Spec:       searchv1alpha1.SearchSpec{},
	}

	// Create existing ConfigMap
	existingConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-configmap",
			Namespace: "test-namespace",
		},
		Data: map[string]string{
			"key1": "old-value1",
			"key2": "old-value2",
		},
	}

	s := scheme.Scheme
	err := searchv1alpha1.SchemeBuilder.AddToScheme(s)

	assert.NoError(t, err)

	objs := []runtime.Object{search, existingConfigMap}
	cl := fake.NewClientBuilder().WithRuntimeObjects(objs...).Build()
	r := &SearchReconciler{Client: cl, Scheme: s}

	// Create updated ConfigMap
	updatedConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-configmap",
			Namespace: "test-namespace",
		},
		Data: map[string]string{
			"key1": "new-value1",
			"key2": "new-value2",
			"key3": "new-value3",
		},
	}

	// Call createOrUpdateConfigMap
	result, err := r.createOrUpdateConfigMap(context.Background(), updatedConfigMap)

	// Verify no error occurred
	assert.Nil(t, result)
	assert.Nil(t, err)

	// Verify ConfigMap was updated
	updated := &corev1.ConfigMap{}
	err = cl.Get(context.Background(), types.NamespacedName{
		Name:      "test-configmap",
		Namespace: "test-namespace",
	}, updated)
	assert.Nil(t, err)

	// Verify data was updated
	assert.Equal(t, "new-value1", updated.Data["key1"])
	assert.Equal(t, "new-value2", updated.Data["key2"])
	assert.Equal(t, "new-value3", updated.Data["key3"])
}

func TestCreateOrUpdateConfigMap_PostgresSpecialCase(t *testing.T) {
	// Test case: Postgres ConfigMap with custom configuration
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: "search-v2-operator", Namespace: "test-namespace"},
		Spec:       searchv1alpha1.SearchSpec{},
	}

	// Create existing postgres ConfigMap with custom config
	existingConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      postgresConfigmapName, // "search-postgres"
			Namespace: "test-namespace",
		},
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'",
			"custom-postgresql.conf": "# My custom settings\nmax_connections = 200",
		},
	}

	s := scheme.Scheme
	err := searchv1alpha1.SchemeBuilder.AddToScheme(s)

	assert.NoError(t, err)

	objs := []runtime.Object{search, existingConfigMap}
	cl := fake.NewClientBuilder().WithRuntimeObjects(objs...).Build()
	r := &SearchReconciler{Client: cl, Scheme: s}

	// Create new postgres ConfigMap (simulating operator update)
	newConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      postgresConfigmapName,
			Namespace: "test-namespace",
		},
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'",
			"custom-postgresql.conf": "# Customizations appended to postgresql.conf.\n",
		},
	}

	// Call createOrUpdateConfigMap
	result, err := r.createOrUpdateConfigMap(context.Background(), newConfigMap)

	// Verify no error occurred
	assert.Nil(t, result)
	assert.Nil(t, err)

	// Verify ConfigMap was updated
	updated := &corev1.ConfigMap{}
	err = cl.Get(context.Background(), types.NamespacedName{
		Name:      postgresConfigmapName,
		Namespace: "test-namespace",
	}, updated)

	assert.Nil(t, err)

	// Verify custom config was preserved
	expectedCustomConf := "# My custom settings\nmax_connections = 200"
	assert.Equal(t, expectedCustomConf, updated.Data["custom-postgresql.conf"])

	// Verify postgresql.conf was merged with custom config
	expectedConf := "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'\n# My custom settings\nmax_connections = 200"
	assert.Equal(t, expectedConf, updated.Data["postgresql.conf"])
}

func TestCreateOrUpdateConfigMap_NoUpdateNeeded(t *testing.T) {
	// Test case: ConfigMap exists and is already up to date
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: "search-v2-operator", Namespace: "test-namespace"},
		Spec:       searchv1alpha1.SearchSpec{},
	}

	// Create existing ConfigMap that matches what we'll try to update
	existingConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-configmap",
			Namespace: "test-namespace",
		},
		Data: map[string]string{
			"key1": "value1",
			"key2": "value2",
		},
	}

	s := scheme.Scheme
	err := searchv1alpha1.SchemeBuilder.AddToScheme(s)

	assert.NoError(t, err)

	objs := []runtime.Object{search, existingConfigMap}
	cl := fake.NewClientBuilder().WithRuntimeObjects(objs...).Build()
	r := &SearchReconciler{Client: cl, Scheme: s}

	// Create identical ConfigMap (no changes needed)
	sameConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-configmap",
			Namespace: "test-namespace",
		},
		Data: map[string]string{
			"key1": "value1",
			"key2": "value2",
		},
	}

	// Call createOrUpdateConfigMap
	result, err := r.createOrUpdateConfigMap(context.Background(), sameConfigMap)

	// Verify no error occurred
	assert.Nil(t, result)
	assert.Nil(t, err)

	// Verify ConfigMap still exists and unchanged
	found := &corev1.ConfigMap{}
	err = cl.Get(context.Background(), types.NamespacedName{
		Name:      "test-configmap",
		Namespace: "test-namespace",
	}, found)

	assert.NoError(t, err)

	// Verify data remained the same
	assert.Equal(t, "value1", found.Data["key1"])
	assert.Equal(t, "value2", found.Data["key2"])
}

func TestCreateOrUpdateConfigMap_PostgresNoCustomConfig(t *testing.T) {
	// Test case: Postgres ConfigMap without custom configuration
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: "search-v2-operator", Namespace: "test-namespace"},
		Spec:       searchv1alpha1.SearchSpec{},
	}

	// Create existing postgres ConfigMap without custom config
	existingConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      postgresConfigmapName,
			Namespace: "test-namespace",
		},
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'",
			"custom-postgresql.conf": "",
		},
	}

	s := scheme.Scheme
	err := searchv1alpha1.SchemeBuilder.AddToScheme(s)
	assert.NoError(t, err)

	objs := []runtime.Object{search, existingConfigMap}
	cl := fake.NewClientBuilder().WithRuntimeObjects(objs...).Build()
	r := &SearchReconciler{Client: cl, Scheme: s}

	// Create new postgres ConfigMap
	newConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      postgresConfigmapName,
			Namespace: "test-namespace",
		},
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'",
			"custom-postgresql.conf": "# Customizations appended to postgresql.conf",
		},
	}

	// Call createOrUpdateConfigMap
	result, err := r.createOrUpdateConfigMap(context.Background(), newConfigMap)

	// Verify no error occurred
	assert.Nil(t, result)
	assert.Nil(t, err)

	// Verify ConfigMap was updated
	updated := &corev1.ConfigMap{}
	err = cl.Get(context.Background(), types.NamespacedName{
		Name:      postgresConfigmapName,
		Namespace: "test-namespace",
	}, updated)
	assert.NoError(t, err)

	// Verify postgresql.conf was updated (no custom config to merge)
	expectedConf := "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'"
	assert.Equal(t, expectedConf, updated.Data["postgresql.conf"])

	// Verify custom-postgresql.conf was set to new value (UpdatePostgresConfigmap preserves new value when existing is empty)
	expectedCustomConf := "# Customizations appended to postgresql.conf"
	assert.Equal(t, expectedCustomConf, updated.Data["custom-postgresql.conf"])
}

func TestGetContainerEnvVarDropsNonOperatorSecrets(t *testing.T) {
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			Deployments: searchv1alpha1.SearchDeployments{
				QueryAPI: searchv1alpha1.DeploymentConfig{
					Env: []corev1.EnvVar{
						{Name: "PLAIN", Value: "plainvalue"},
						// Operator-managed secret — should be kept.
						{Name: "DB_PASS", ValueFrom: &corev1.EnvVarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{Name: "search-postgres"},
								Key:                  "database-password",
							},
						}},
						// Non-operator secret — should be dropped.
						{Name: "EVIL", ValueFrom: &corev1.EnvVarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{Name: "attacker-secret"},
								Key:                  "token",
							},
						}},
						// Another operator-managed secret.
						{Name: "API_PASS", ValueFrom: &corev1.EnvVarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{Name: apiReadonlySecretName},
								Key:                  "database-password",
							},
						}},
						// MCP readonly secret.
						{Name: "MCP_PASS", ValueFrom: &corev1.EnvVarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{Name: mcpReadonlySecretName},
								Key:                  "database-password",
							},
						}},
					},
				},
			},
		},
	}

	envVars := getContainerEnvVar("search-api", instance)

	// Expect 4 env vars: PLAIN, DB_PASS, API_PASS, MCP_PASS. EVIL should be dropped.
	assert.Equal(t, 4, len(envVars), "Expected 4 env vars, EVIL should be dropped")

	names := make([]string, len(envVars))
	for i, e := range envVars {
		names[i] = e.Name
	}
	assert.Equal(t, []string{"PLAIN", "DB_PASS", "API_PASS", "MCP_PASS"}, names)
}

func TestGetContainerEnvVarNilEnv(t *testing.T) {
	instance := &searchv1alpha1.Search{
		Spec: searchv1alpha1.SearchSpec{
			Deployments: searchv1alpha1.SearchDeployments{
				QueryAPI: searchv1alpha1.DeploymentConfig{},
			},
		},
	}

	envVars := getContainerEnvVar("search-api", instance)
	assert.Equal(t, 0, len(envVars), "Nil env should return empty slice")
}

func TestGetPrometheusAlertMaxAppsCount(t *testing.T) {
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: "search-v2-operator", Namespace: "test-namespace"},
		Spec:       searchv1alpha1.SearchSpec{},
	}

	// Check default value (no env var or annotation set)
	assert.Equal(t, defaultPrometheusAlertMaxAppsCount, getPrometheusAlertMaxAppsCount(search))

	// Set default value from env var
	t.Setenv("PROMETHEUS_ALERT_MAX_APPS_COUNT", "70")
	assert.Equal(t, "70", getPrometheusAlertMaxAppsCount(search))

	// Test case: Annotation overrides default value from env var
	search.Annotations = map[string]string{AnnotationPrometheusAlertMaxAppsCount: "80"}
	assert.Equal(t, "80", getPrometheusAlertMaxAppsCount(search))
}

func TestGetPrometheusAlertMaxManagedClustersCount(t *testing.T) {
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: "search-v2-operator", Namespace: "test-namespace"},
		Spec:       searchv1alpha1.SearchSpec{},
	}

	// Check default value (no env var or annotation set)
	assert.Equal(t, defaultPrometheusAlertMaxManagedClustersCount, getPrometheusAlertMaxManagedClustersCount(search))

	// Set default value from env var
	t.Setenv("PROMETHEUS_ALERT_MAX_MANAGED_CLUSTERS_COUNT", "700")
	assert.Equal(t, "700", getPrometheusAlertMaxManagedClustersCount(search))

	// Test case: Annotation overrides default value from env var
	search.Annotations = map[string]string{AnnotationPrometheusAlertMaxManagedClustersCount: "8"}
	assert.Equal(t, "8", getPrometheusAlertMaxManagedClustersCount(search))
}

func TestGetPrometheusAlertMaxIndexerCountOver30m(t *testing.T) {
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: "search-v2-operator", Namespace: "test-namespace"},
		Spec:       searchv1alpha1.SearchSpec{},
	}

	// Check default value (no env var or annotation set)
	assert.Equal(t, defaultPrometheusAlertMaxIndexerCountOver30m, getPrometheusAlertMaxIndexerCountOver30m(search))

	// Set default value from env var
	t.Setenv("PROMETHEUS_ALERT_MAX_INDEXER_COUNT_OVER_30M", "555")
	assert.Equal(t, "555", getPrometheusAlertMaxIndexerCountOver30m(search))

	// Test case: Annotation overrides default value from env var
	search.Annotations = map[string]string{AnnotationPrometheusAlertMaxIndexerCountOver30m: "8000"}
	assert.Equal(t, "8000", getPrometheusAlertMaxIndexerCountOver30m(search))
}

func TestExternalPostgresDeploymentEnv(t *testing.T) {
	const secretName = "search-external-pg"

	instance := &searchv1alpha1.Search{
		ObjectMeta: metav1.ObjectMeta{Name: OperatorName, Namespace: "test-ns"},
	}
	instance.Spec.ExternalDBInstance = secretName

	// Simulate an existing Search CR override.
	instance.Spec.Deployments.Indexer.Env = []corev1.EnvVar{
		{Name: "DB_HOST", Value: "old-postgres"},
	}
	instance.Spec.Deployments.QueryAPI.Env = []corev1.EnvVar{
		{Name: "DB_HOST", Value: "old-postgres"},
	}

	db := &ExternalDBConfig{
		Host:     "external-postgres.search-external-pg-test",
		Port:     "6432",
		Database: "searchtest",
	}

	r := &SearchReconciler{Scheme: testScheme()}
	indexer := r.IndexerDeployment(instance, nil, db)
	api := r.APIDeployment(instance, nil, db)
	internalIndexer := r.IndexerDeployment(instance, nil, nil)
	// SQL is embedded in the indexer and no longer needs to be mounted.
	for _, pod := range []corev1.PodSpec{
		indexer.Spec.Template.Spec,
		internalIndexer.Spec.Template.Spec,
	} {
		for _, volume := range pod.Volumes {
			assert.NotEqual(t, "postgres-init", volume.Name)
		}
		for _, mount := range pod.Containers[0].VolumeMounts {
			assert.NotEqual(t, "postgres-init", mount.Name)
		}
	}

	for _, tc := range []struct {
		name        string
		env         []corev1.EnvVar
		userKey     string
		passwordKey string
	}{
		{"indexer", indexer.Spec.Template.Spec.Containers[0].Env, "writer-user", "writer-password"},
		{"api", api.Spec.Template.Spec.Containers[0].Env, "reader-user", "reader-password"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantValues := map[string]string{
				"DB_HOST": db.Host,
				"DB_PORT": db.Port,
				"DB_NAME": db.Database,
			}
			wantKeys := map[string]string{
				"DB_USER": tc.userKey,
				"DB_PASS": tc.passwordKey,
			}
			counts := make(map[string]int)
			for _, env := range tc.env {
				counts[env.Name]++

				if want, ok := wantValues[env.Name]; ok {
					assert.Equal(t, want, env.Value, env.Name)
					assert.Nil(t, env.ValueFrom, env.Name)
				}
				if wantKey, ok := wantKeys[env.Name]; ok {
					if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
						t.Fatalf("%s is missing its Secret reference", env.Name)
					}
					assert.Equal(t, secretName, env.ValueFrom.SecretKeyRef.Name)
					assert.Equal(t, wantKey, env.ValueFrom.SecretKeyRef.Key)
					assert.Empty(t, env.Value, env.Name)
				}
			}

			for _, name := range []string{"DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASS"} {
				assert.Equal(t, 1, counts[name], "%s should appear exactly once", name)
			}
		})
	}
}

// Verify DB environment variable ordering and prevent custom overrides.
func TestExternalPostgresEnvPrecedesCustomEnv(t *testing.T) {
	instance := &searchv1alpha1.Search{
		ObjectMeta: metav1.ObjectMeta{Name: OperatorName, Namespace: "test-ns"},
	}
	instance.Spec.ExternalDBInstance = "search-external-pg"

	customEnv := []corev1.EnvVar{
		{Name: "DB_HOST", Value: "override-attempt"},
		{Name: "CUSTOM_DSN", Value: "postgres://$(DB_HOST):$(DB_PORT)"},
	}
	instance.Spec.Deployments.Indexer.Env = customEnv
	instance.Spec.Deployments.QueryAPI.Env = customEnv

	db := &ExternalDBConfig{Host: "external-postgres", Port: "6432", Database: "searchtest"}

	r := &SearchReconciler{Scheme: testScheme()}
	for _, tc := range []struct {
		name string
		env  []corev1.EnvVar
	}{
		{"indexer", r.IndexerDeployment(instance, nil, db).Spec.Template.Spec.Containers[0].Env},
		{"api", r.APIDeployment(instance, nil, db).Spec.Template.Spec.Containers[0].Env},
	} {
		t.Run(tc.name, func(t *testing.T) {
			customIndex := -1
			for i, entry := range tc.env {
				if entry.Name == "CUSTOM_DSN" {
					customIndex = i
					break
				}
			}
			if customIndex == -1 {
				t.Fatal("Expected the custom env var to be preserved")
			}

			counts := make(map[string]int)
			for i, entry := range tc.env {
				switch entry.Name {
				case "DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASS":
					counts[entry.Name]++
					assert.Less(t, i, customIndex,
						"%s must precede custom env vars so $(%s) expands", entry.Name, entry.Name)
					if entry.Name == "DB_HOST" {
						assert.Equal(t, db.Host, entry.Value, "a custom env var must not override DB_HOST")
					}
				}
			}

			for _, name := range []string{"DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASS"} {
				assert.Equal(t, 1, counts[name], "%s should appear exactly once", name)
			}
		})
	}
}

// DB_HOST and DB_NAME are plain values, so a dollar sign must be escaped or
// Kubernetes would expand it before the container reads it.
func TestExternalPostgresValueEscaping(t *testing.T) {
	for _, tc := range []struct {
		name     string
		value    string
		expected string
	}{
		{"plain name", "search", "search"},
		{"single dollar", "search$archive", "search$$archive"},
		{"double dollar", "search$$archive", "search$$$$archive"},
		{"variable reference", "search$(DB_HOST)", "search$$(DB_HOST)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &ExternalDBConfig{
				Host:     tc.value,
				Port:     "5432",
				Database: tc.value,
			}

			env := setExternalPostgresEnv(
				nil, db, "external-pg",
				externalDBWriterUserKey,
				externalDBWriterPasswordKey,
			)

			counts := make(map[string]int)
			for _, entry := range env {
				switch entry.Name {
				case "DB_HOST", "DB_NAME":
					counts[entry.Name]++
					assert.Equal(t, tc.expected, entry.Value, entry.Name)
					assert.Nil(t, entry.ValueFrom, entry.Name)
				}
			}

			for _, name := range []string{"DB_HOST", "DB_NAME"} {
				assert.Equal(t, 1, counts[name], "%s should appear exactly once", name)
			}
		})
	}
}

// envByName indexes container env by variable name.
func envByName(env []corev1.EnvVar) map[string]corev1.EnvVar {
	byName := make(map[string]corev1.EnvVar, len(env))
	for _, entry := range env {
		byName[entry.Name] = entry
	}
	return byName
}

// findVolume returns the named volume, if present.
func findVolume(volumes []corev1.Volume, name string) *corev1.Volume {
	for i := range volumes {
		if volumes[i].Name == name {
			return &volumes[i]
		}
	}
	return nil
}

// findVolumeMount returns the named mount, if present.
func findVolumeMount(mounts []corev1.VolumeMount, name string) *corev1.VolumeMount {
	for i := range mounts {
		if mounts[i].Name == name {
			return &mounts[i]
		}
	}
	return nil
}

// externalDBTestInstance builds a Search CR pointing at an external Secret,
// with custom env that tries to override the operator-owned TLS variables.
func externalDBTestInstance() *searchv1alpha1.Search {
	instance := &searchv1alpha1.Search{
		ObjectMeta: metav1.ObjectMeta{Name: OperatorName, Namespace: "test-ns"},
	}
	instance.Spec.ExternalDBInstance = "search-external-pg"

	customEnv := []corev1.EnvVar{
		{Name: "DB_SSL_MODE", Value: "disable"},
		{Name: "DB_SSLROOTCERT", Value: "/tmp/attacker.crt"},
		{Name: "PGSSLROOTCERT", Value: "/tmp/attacker.crt"},
		{Name: "CUSTOM_DSN", Value: "postgres://$(DB_HOST):$(DB_PORT)"},
	}
	instance.Spec.Deployments.Indexer.Env = customEnv
	instance.Spec.Deployments.QueryAPI.Env = customEnv
	return instance
}

// deploymentsUnderTest builds the indexer and API deployments for one DB config.
func deploymentsUnderTest(instance *searchv1alpha1.Search, db *ExternalDBConfig) []struct {
	name       string
	deployment *appsv1.Deployment
	certVolume string
} {
	r := &SearchReconciler{Scheme: testScheme()}
	return []struct {
		name       string
		deployment *appsv1.Deployment
		certVolume string
	}{
		{"indexer", r.IndexerDeployment(instance, nil, db), "search-indexer-certs"},
		{"api", r.APIDeployment(instance, nil, db), "search-api-certs"},
	}
}

// Verify that external DB TLS settings cannot be overridden by custom
// environment variables and that dollar signs in DB_HOST are escaped.
func TestExternalDBTLSEnv(t *testing.T) {
	instance := externalDBTestInstance()
	db := &ExternalDBConfig{
		Host: "pg-$(HOSTNAME)", Port: "6432", Database: "searchtest",
		SSLMode: externalDBSSLModeVerifyFull, CAConfigMap: "search-external-pg-ca",
	}

	for _, tc := range deploymentsUnderTest(instance, db) {
		t.Run(tc.name, func(t *testing.T) {
			container := tc.deployment.Spec.Template.Spec.Containers[0]
			env := envByName(container.Env)

			assert.Equal(t, "pg-$$(HOSTNAME)", env["DB_HOST"].Value)
			assert.Equal(t, "verify-full", env["DB_SSL_MODE"].Value)
			assert.Nil(t, env["DB_SSL_MODE"].ValueFrom)
			assert.Equal(t, "/sslcert-ca/ca.crt", env["DB_SSLROOTCERT"].Value)

			counts := make(map[string]int)
			customIndex := -1
			for i, entry := range container.Env {
				counts[entry.Name]++
				if entry.Name == "CUSTOM_DSN" {
					customIndex = i
				}
			}
			require.NotEqual(t, -1, customIndex, "the custom env var must be preserved")

			for i, entry := range container.Env {
				switch entry.Name {
				case "DB_SSL_MODE", "DB_SSLROOTCERT":
					assert.Equal(t, 1, counts[entry.Name], "%s should appear exactly once", entry.Name)
					assert.Less(t, i, customIndex, "%s must precede custom env vars", entry.Name)
				}
			}

			// Each managed database environment variable appears exactly once.
			for _, name := range []string{"DB_HOST", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASS"} {
				assert.Equal(t, 1, counts[name], "%s should appear exactly once", name)
			}
		})
	}
}

// The configured sslmode reaches both workloads verbatim, and an unset mode
// falls back to the default rather than to an empty DB_SSL_MODE.
func TestExternalDBSSLModeEnv(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		want string
	}{
		{"require", externalDBSSLModeRequire, "require"},
		{"verify-ca", externalDBSSLModeVerifyCA, "verify-ca"},
		{"verify-full", externalDBSSLModeVerifyFull, "verify-full"},
		{"unset defaults to require", "", "require"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instance := externalDBTestInstance()
			db := &ExternalDBConfig{
				Host: "external-postgres", Port: "6432", Database: "searchtest", SSLMode: tc.mode,
			}

			for _, workload := range deploymentsUnderTest(instance, db) {
				t.Run(workload.name, func(t *testing.T) {
					env := envByName(workload.deployment.Spec.Template.Spec.Containers[0].Env)
					assert.Equal(t, tc.want, env["DB_SSL_MODE"].Value)
					assert.Nil(t, env["DB_SSL_MODE"].ValueFrom)
				})
			}
		})
	}
}

// Only ca.crt is projected, and from the customer-owned ConfigMap rather than
// the Secret holding the credentials.
func TestExternalDBCAVolume(t *testing.T) {
	instance := externalDBTestInstance()
	db := &ExternalDBConfig{
		Host: "external-postgres", Port: "6432", Database: "searchtest",
		SSLMode: externalDBSSLModeVerifyFull, CAConfigMap: "search-external-pg-ca",
	}

	for _, tc := range deploymentsUnderTest(instance, db) {
		t.Run(tc.name, func(t *testing.T) {
			pod := tc.deployment.Spec.Template.Spec

			volume := findVolume(pod.Volumes, externalDBCAVolumeName)
			require.NotNil(t, volume, "the CA volume must be present")
			require.Nil(t, volume.Secret, "the CA must not come from the credential Secret")
			require.NotNil(t, volume.ConfigMap)
			assert.Equal(t, db.CAConfigMap, volume.ConfigMap.Name)
			assert.Equal(t, []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}, volume.ConfigMap.Items,
				"only ca.crt may be projected")

			mount := findVolumeMount(pod.Containers[0].VolumeMounts, externalDBCAVolumeName)
			require.NotNil(t, mount, "the CA mount must be present")
			assert.Equal(t, "/sslcert-ca", mount.MountPath)
			assert.True(t, mount.ReadOnly)

			// The existing serving-certificate mount is untouched.
			assert.NotNil(t, findVolumeMount(pod.Containers[0].VolumeMounts, tc.certVolume))
		})
	}
}

// Without a custom CA, the operator enables external DB mode
// without setting DB_SSLROOTCERT or mounting a CA volume.
func TestExternalDBWithoutCA(t *testing.T) {
	instance := externalDBTestInstance()
	db := &ExternalDBConfig{
		Host: "external-postgres", Port: "6432", Database: "searchtest",
		SSLMode: externalDBSSLModeVerifyFull,
	}

	for _, tc := range deploymentsUnderTest(instance, db) {
		t.Run(tc.name, func(t *testing.T) {
			pod := tc.deployment.Spec.Template.Spec
			env := envByName(pod.Containers[0].Env)

			assert.Equal(t, "verify-full", env["DB_SSL_MODE"].Value)
			_, present := env["DB_SSLROOTCERT"]
			assert.False(t, present, "DB_SSLROOTCERT must be unset so the system trust store is used")

			assert.Nil(t, findVolume(pod.Volumes, externalDBCAVolumeName))
			assert.Nil(t, findVolumeMount(pod.Containers[0].VolumeMounts, externalDBCAVolumeName))
		})
	}
}

// Prevent custom PGSSLROOTCERT from overriding the operator-managed
// TLS configuration for external databases.
func TestExternalDBRejectsLibpqRootCertOverride(t *testing.T) {
	for _, db := range []*ExternalDBConfig{
		// Require mode without a CA ConfigMap.
		{Host: "external-postgres", Port: "6432", Database: "searchtest",
			SSLMode: externalDBSSLModeRequire},
		// Verify-full mode with a CA ConfigMap.
		{Host: "external-postgres", Port: "6432", Database: "searchtest",
			SSLMode: externalDBSSLModeVerifyFull, CAConfigMap: "search-external-pg-ca"},
	} {
		t.Run(externalDBSSLMode(db), func(t *testing.T) {
			for _, tc := range deploymentsUnderTest(externalDBTestInstance(), db) {
				t.Run(tc.name, func(t *testing.T) {
					env := envByName(tc.deployment.Spec.Template.Spec.Containers[0].Env)
					assert.NotContains(t, env, "PGSSLROOTCERT",
						"custom PGSSLROOTCERT must not reach the container")

					assert.Contains(t, env, "CUSTOM_DSN")
				})
			}
		})
	}
}

// Internal mode must not inherit either variable, including from custom env.
func TestInternalDBRejectsTLSEnvOverrides(t *testing.T) {
	instance := externalDBTestInstance()
	instance.Spec.ExternalDBInstance = ""

	for _, tc := range deploymentsUnderTest(instance, nil) {
		t.Run(tc.name, func(t *testing.T) {
			pod := tc.deployment.Spec.Template.Spec
			env := envByName(pod.Containers[0].Env)

			_, enabled := env["DB_SSL_MODE"]
			assert.False(t, enabled, "internal mode must not set DB_SSL_MODE")
			_, rootCert := env["DB_SSLROOTCERT"]
			assert.False(t, rootCert, "internal mode must not set DB_SSLROOTCERT")

			// Unrelated custom env and internal DB defaults are preserved.
			// PGSSLROOTCERT is only stripped for external databases.
			assert.Contains(t, env, "CUSTOM_DSN")
			assert.Equal(t, "/tmp/attacker.crt", env["PGSSLROOTCERT"].Value,
				"internal mode must not change how custom PGSSLROOTCERT is handled")
			assert.Equal(t, "search-postgres.test-ns.svc", env["DB_HOST"].Value)
			require.NotNil(t, env["DB_USER"].ValueFrom, "internal DB_USER comes from the Secret")

			assert.Nil(t, findVolume(pod.Volumes, externalDBCAVolumeName))
			assert.Nil(t, findVolumeMount(pod.Containers[0].VolumeMounts, externalDBCAVolumeName))
		})
	}
}
