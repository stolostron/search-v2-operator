// Copyright Contributors to the Open Cluster Management project
package controllers

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	monitorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	searchv1alpha1 "github.com/stolostron/search-v2-operator/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const testWriterPassword = "wr1ter-p4ss" // #nosec G101 - test fixture, not a real credential
const testReaderPassword = "re4der-p4ss" // #nosec G101 - test fixture, not a real credential

// externalDBSecret builds a customer-provided Secret from the given keys.
func externalDBSecret(data map[string]string) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "my-external-pg", Namespace: "test-namespace"},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{},
	}
	for k, v := range data {
		secret.Data[k] = []byte(v)
	}
	return secret
}

// validExternalDBData returns the minimum set of keys for a valid external DB Secret.
func validExternalDBData() map[string]string {
	return map[string]string{
		"database-host":   "pg.example.com",
		"database-port":   "5432",
		"database-name":   "searchdb",
		"writer-user":     "search_writer",
		"writer-password": testWriterPassword,
		"reader-user":     "search_reader",
		"reader-password": testReaderPassword,
	}
}

func TestParseExternalDBSecretParsesAllFields(t *testing.T) {
	data := validExternalDBData()

	config, err := parseExternalDBSecret(externalDBSecret(data))

	assert.NoError(t, err)
	assert.Equal(t, "pg.example.com", config.Host)
	assert.Equal(t, "5432", config.Port)
	assert.Equal(t, "searchdb", config.Database)
	assert.Equal(t, "search_writer", config.WriterUser)
	assert.Equal(t, testWriterPassword, config.WriterPassword)
	assert.Equal(t, "search_reader", config.ReaderUser)
	assert.Equal(t, testReaderPassword, config.ReaderPassword)
}

// The default applies only when the key is absent.
func TestParseExternalDBSecretDefaultsPortWhenKeyAbsent(t *testing.T) {
	data := validExternalDBData()
	delete(data, "database-port")

	config, err := parseExternalDBSecret(externalDBSecret(data))

	assert.NoError(t, err)
	assert.Equal(t, defaultExternalDBPort, config.Port)
}

func TestParseExternalDBSecretDefaultsPortWhenKeyAbsentFromStringData(t *testing.T) {
	data := validExternalDBData()
	delete(data, "database-port")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "my-external-pg", Namespace: "test-namespace"},
		StringData: data,
	}

	config, err := parseExternalDBSecret(secret)

	assert.NoError(t, err)
	assert.Equal(t, defaultExternalDBPort, config.Port)
}

// A present-but-empty database-port is a mistake, not a request for the default:
// silently falling back to 5432 would hide a broken Secret.
func TestParseExternalDBSecretRejectsEmptyPort(t *testing.T) {
	data := validExternalDBData()
	data["database-port"] = ""

	config, err := parseExternalDBSecret(externalDBSecret(data))

	assert.Nil(t, config)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "database-port")
}

// Presence is resolved against StringData too when Data does not carry the key.
func TestParseExternalDBSecretRejectsEmptyPortInStringData(t *testing.T) {
	data := validExternalDBData()
	data["database-port"] = ""
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "my-external-pg", Namespace: "test-namespace"},
		StringData: data,
	}

	config, err := parseExternalDBSecret(secret)

	assert.Nil(t, config)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "database-port")
}

// Data wins over StringData for the same key, including for presence checks.
func TestParseExternalDBSecretPrefersDataOverStringData(t *testing.T) {
	secret := externalDBSecret(validExternalDBData())
	secret.Data["database-port"] = []byte("6432")
	secret.StringData = map[string]string{"database-port": "5433"}

	config, err := parseExternalDBSecret(secret)

	assert.NoError(t, err)
	assert.Equal(t, "6432", config.Port)
}

func TestParseExternalDBSecretAcceptsNonDefaultPort(t *testing.T) {
	data := validExternalDBData()
	data["database-port"] = "6432"

	config, err := parseExternalDBSecret(externalDBSecret(data))

	assert.NoError(t, err)
	assert.Equal(t, "6432", config.Port)
}

func TestParseExternalDBSecretReadsStringData(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "my-external-pg", Namespace: "test-namespace"},
		StringData: validExternalDBData(),
	}

	config, err := parseExternalDBSecret(secret)

	assert.NoError(t, err)
	assert.Equal(t, "search_writer", config.WriterUser)
}

// Secret values are used verbatim. Trimming credentials would silently change a
// password that legitimately contains leading or trailing whitespace, turning a
// valid Secret into an authentication failure the customer cannot explain.
func TestParseExternalDBSecretPreservesCredentialWhitespace(t *testing.T) {
	padded := "  " + testWriterPassword + "  "
	data := validExternalDBData()
	data["writer-password"] = padded

	config, err := parseExternalDBSecret(externalDBSecret(data))

	assert.NoError(t, err)
	assert.Equal(t, padded, config.WriterPassword)
}

func TestParseExternalDBSecretRejectsNilSecret(t *testing.T) {
	config, err := parseExternalDBSecret(nil)

	assert.Nil(t, config)
	assert.Error(t, err)
}

func TestParseExternalDBSecretReportsAllMissingRequiredKeys(t *testing.T) {
	config, err := parseExternalDBSecret(externalDBSecret(map[string]string{}))

	assert.Nil(t, config)
	assert.Error(t, err)
	for _, key := range []string{
		"database-host", "database-name",
		"writer-user", "writer-password",
		"reader-user", "reader-password",
	} {
		assert.Contains(t, err.Error(), key, "error should name every missing required key")
	}
	assert.NotContains(t, err.Error(), "database-port", "database-port is optional")
}

func TestParseExternalDBSecretRejectsEmptyRequiredValue(t *testing.T) {
	for _, key := range []string{"database-host", "database-name", "reader-password"} {
		data := validExternalDBData()
		data[key] = ""

		config, err := parseExternalDBSecret(externalDBSecret(data))

		assert.Nil(t, config, "empty %q should be rejected", key)
		assert.Error(t, err, "empty %q should be rejected", key)
		assert.Contains(t, err.Error(), key)
	}
}

func TestParseExternalDBSecretRejectsInvalidPort(t *testing.T) {
	for _, port := range []string{"abc", "0", "70000", "-1", "54 32", "5432.0"} {
		data := validExternalDBData()
		data["database-port"] = port

		config, err := parseExternalDBSecret(externalDBSecret(data))

		assert.Nil(t, config, "port %q should be rejected", port)
		assert.Error(t, err, "port %q should be rejected", port)
		assert.Contains(t, err.Error(), "database-port")
		assert.NotContains(t, err.Error(), port, "error must not echo the offending value")
	}
}

// Errors are surfaced in logs and CR status, so they name keys only.
func TestParseExternalDBSecretErrorsDoNotEchoCredentials(t *testing.T) {
	data := validExternalDBData()
	data["database-port"] = "notaport"
	data["writer-password"] = "sup3r-s3cret" // #nosec G101 - test fixture, not a real credential

	_, err := parseExternalDBSecret(externalDBSecret(data))

	assert.Error(t, err)
	assert.NotContains(t, err.Error(), "sup3r-s3cret")
}

// The operator must never mount a customer-owned secret through CR env vars.
// operatorManagedSecrets stays limited to secrets the operator itself creates.
func TestExternalDBSecretIsNotOperatorManaged(t *testing.T) {
	_, ok := operatorManagedSecrets["my-external-pg"]
	assert.False(t, ok)
}

func TestValidateExternalPostgresVersion(t *testing.T) {
	if err := validateExternalPostgresVersion(150009); err == nil {
		t.Fatal("expected PostgreSQL 15.9 to be rejected")
	}

	for _, version := range []int{160000, 160015} {
		if err := validateExternalPostgresVersion(version); err != nil {
			t.Errorf("expected server_version_num %d to be accepted: %v", version, err)
		}
	}
}

func TestReconcilerValidateExternalPostgres(t *testing.T) {
	ctx := context.Background()
	secret := externalDBSecret(validExternalDBData())
	delete(secret.Data, "database-host")

	cl := fake.NewClientBuilder().WithObjects(secret).Build()
	r := &SearchReconciler{Client: cl, APIReader: cl}
	instance := &searchv1alpha1.Search{}
	instance.Namespace = "other-namespace"

	// No external Secret configured.
	db, err := r.validateExternalPostgres(ctx, instance)
	assert.Nil(t, db)
	assert.NoError(t, err)

	// The Secret is in a different namespace.
	instance.Spec.ExternalDBInstance = secret.Name
	db, err = r.validateExternalPostgres(ctx, instance)
	assert.Nil(t, db)
	assert.ErrorContains(t, err, "get external PostgreSQL Secret")

	// The Secret exists in this namespace but is missing a required key.
	instance.Namespace = secret.Namespace
	db, err = r.validateExternalPostgres(ctx, instance)
	assert.Nil(t, db)
	assert.ErrorContains(t, err, "database-host")

	// An explicitly empty optional key is a mistake, not a request for the default.
	secret.Data["database-host"] = []byte("pg.example.com")
	secret.Data["database-port"] = []byte("")
	assert.NoError(t, r.Update(ctx, secret))
	db, err = r.validateExternalPostgres(ctx, instance)
	assert.Nil(t, db)
	assert.ErrorContains(t, err, "database-port")
}

// searchInstance returns a Search CR carrying the given status conditions.
func searchInstance(namespace string, conditions ...metav1.Condition) *searchv1alpha1.Search {
	return &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: OperatorName, Namespace: namespace},
		Status:     searchv1alpha1.SearchStatus{Conditions: conditions},
	}
}

// statusReconciler returns a reconciler whose fake client can write the Search status subresource.
func statusReconciler(t *testing.T, instance *searchv1alpha1.Search) *SearchReconciler {
	t.Helper()
	s := scheme.Scheme
	if err := searchv1alpha1.SchemeBuilder.AddToScheme(s); err != nil {
		t.Fatalf("error adding search scheme: %v", err)
	}
	cl := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(instance).WithObjects(instance).Build()
	return &SearchReconciler{Client: cl, Scheme: s}
}

// storedCondition reads a condition back from the API to confirm it was persisted,
// rather than only mutated in memory.
func storedCondition(t *testing.T, r *SearchReconciler, instance *searchv1alpha1.Search,
	conditionType string) *metav1.Condition {
	t.Helper()
	stored := &searchv1alpha1.Search{}
	key := types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}
	if err := r.Get(context.Background(), key, stored); err != nil {
		t.Fatalf("unable to read back the Search CR: %v", err)
	}
	for i, condition := range stored.Status.Conditions {
		if condition.Type == conditionType {
			return &stored.Status.Conditions[i]
		}
	}
	return nil
}

func storedResourceVersion(t *testing.T, r *SearchReconciler, instance *searchv1alpha1.Search) string {
	t.Helper()
	stored := &searchv1alpha1.Search{}
	key := types.NamespacedName{Name: instance.Name, Namespace: instance.Namespace}
	if err := r.Get(context.Background(), key, stored); err != nil {
		t.Fatalf("unable to read back the Search CR: %v", err)
	}
	return stored.ResourceVersion
}

func TestReportExternalDBStatusFailureSetsConditionFalse(t *testing.T) {
	instance := searchInstance("test-namespace")
	r := statusReconciler(t, instance)

	_, validationErr := parseExternalDBSecret(externalDBSecret(map[string]string{}))
	require.NoError(t, r.reportExternalDBStatus(context.Background(), instance, nil, validationErr))

	condition := storedCondition(t, r, instance, CONDITION_EXTERNAL_DB)
	if condition == nil {
		t.Fatal("expected the ExternalDatabaseReady condition to be set")
	}
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, reasonExternalDBValidationFailed, condition.Reason)
	assert.Contains(t, condition.Message, "Failed to validate external PostgreSQL.")
	assert.Contains(t, condition.Message, "database-host")
	assert.Contains(t, condition.Message, "writer-password")
}

// Credentials must not be exposed in the Search CR status.
func TestReportExternalDBStatusDoesNotLeakCredentials(t *testing.T) {
	instance := searchInstance("test-namespace")
	r := statusReconciler(t, instance)

	data := validExternalDBData()
	data["database-port"] = "notaport"
	_, validationErr := parseExternalDBSecret(externalDBSecret(data))
	require.NoError(t, r.reportExternalDBStatus(context.Background(), instance, nil, validationErr))

	condition := storedCondition(t, r, instance, CONDITION_EXTERNAL_DB)
	if condition == nil {
		t.Fatal("expected the ExternalDatabaseReady condition to be set")
	}
	assert.NotContains(t, condition.Message, testWriterPassword)
	assert.NotContains(t, condition.Message, testReaderPassword)
}

func TestReportExternalDBStatusSuccessSetsConditionTrue(t *testing.T) {
	instance := searchInstance("test-namespace")
	r := statusReconciler(t, instance)

	db, err := parseExternalDBSecret(externalDBSecret(validExternalDBData()))
	assert.NoError(t, err)
	require.NoError(t, r.reportExternalDBStatus(context.Background(), instance, db, nil))

	condition := storedCondition(t, r, instance, CONDITION_EXTERNAL_DB)
	if condition == nil {
		t.Fatal("expected the ExternalDatabaseReady condition to be set")
	}
	assert.Equal(t, metav1.ConditionTrue, condition.Status)
	assert.Equal(t, "None", condition.Reason)
}

func TestReportExternalDBStatusRemovesConditionWhenNotConfigured(t *testing.T) {
	unrelated := metav1.Condition{
		Type: CONDITION_GLOBAL_SEARCH, Status: metav1.ConditionTrue,
		Reason: "None", Message: "None", LastTransitionTime: metav1.Now(),
	}
	stale := metav1.Condition{
		Type: CONDITION_EXTERNAL_DB, Status: metav1.ConditionFalse,
		Reason: reasonExternalDBValidationFailed, Message: "Failed to validate external PostgreSQL.",
		LastTransitionTime: metav1.Now(),
	}
	instance := searchInstance("test-namespace", unrelated, stale)
	r := statusReconciler(t, instance)

	require.NoError(t, r.reportExternalDBStatus(context.Background(), instance, nil, nil))

	assert.Nil(t, storedCondition(t, r, instance, CONDITION_EXTERNAL_DB))
	assert.NotNil(t, storedCondition(t, r, instance, CONDITION_GLOBAL_SEARCH),
		"unrelated conditions must be preserved")
}

// Reconciles are frequent, so an unchanged outcome must not write the status on every pass.
func TestReportExternalDBStatusDoesNotRewriteUnchangedCondition(t *testing.T) {
	instance := searchInstance("test-namespace")
	r := statusReconciler(t, instance)

	_, validationErr := parseExternalDBSecret(externalDBSecret(map[string]string{}))

	require.NoError(t, r.reportExternalDBStatus(context.Background(), instance, nil, validationErr))
	afterFirst := storedResourceVersion(t, r, instance)

	require.NoError(t, r.reportExternalDBStatus(context.Background(), instance, nil, validationErr))
	assert.Equal(t, afterFirst, storedResourceVersion(t, r, instance))

	db, err := parseExternalDBSecret(externalDBSecret(validExternalDBData()))
	assert.NoError(t, err)
	require.NoError(t, r.reportExternalDBStatus(context.Background(), instance, db, nil))
	assert.NotEqual(t, afterFirst, storedResourceVersion(t, r, instance))
}

func TestReportExternalDBStatusIsSilentWhenNotConfigured(t *testing.T) {
	instance := searchInstance("test-namespace")
	r := statusReconciler(t, instance)
	before := storedResourceVersion(t, r, instance)

	require.NoError(t, r.reportExternalDBStatus(context.Background(), instance, nil, nil))

	assert.Nil(t, storedCondition(t, r, instance, CONDITION_EXTERNAL_DB))
	assert.Equal(t, before, storedResourceVersion(t, r, instance))
}

// externalDBReconciler builds a reconciler able to run a full Reconcile over the given objects.
func externalDBReconciler(t *testing.T, objs ...runtime.Object) *SearchReconciler {
	t.Helper()
	return externalDBReconcilerWithInterceptor(t, interceptor.Funcs{}, objs...)
}

func externalDBReconcilerWithInterceptor(t *testing.T, funcs interceptor.Funcs, objs ...runtime.Object) *SearchReconciler {
	t.Helper()
	s := scheme.Scheme
	if err := searchv1alpha1.SchemeBuilder.AddToScheme(s); err != nil {
		t.Fatalf("error adding search scheme: %v", err)
	}
	if err := addonv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("error adding addon scheme: %v", err)
	}
	if err := monitorv1.AddToScheme(s); err != nil {
		t.Fatalf("error adding monitor scheme: %v", err)
	}
	cl := fake.NewClientBuilder().WithScheme(s).
		WithStatusSubresource(&searchv1alpha1.Search{}).WithRuntimeObjects(objs...).WithInterceptorFuncs(funcs).Build()
	return &SearchReconciler{Client: cl, APIReader: cl, DynamicClient: fakeDynClient(), Scheme: s}
}

func reconcileSearch(t *testing.T, r *SearchReconciler, namespace string) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: OperatorName, Namespace: namespace},
	})
	return err
}

// dbHostEnv returns the DB_HOST value of a deployment's first container.
func dbHostEnv(t *testing.T, r *SearchReconciler, name, namespace string) string {
	t.Helper()
	deploy := &appsv1.Deployment{}
	key := types.NamespacedName{Name: name, Namespace: namespace}
	if err := r.Get(context.Background(), key, deploy); err != nil {
		t.Fatalf("unable to get deployment %s: %v", name, err)
	}
	for _, env := range deploy.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "DB_HOST" {
			return env.Value
		}
	}
	return ""
}

// storedDeploymentSpec returns a snapshot of the persisted deployment spec.
func storedDeploymentSpec(t *testing.T, r *SearchReconciler, name, namespace string) appsv1.DeploymentSpec {
	t.Helper()
	deploy := &appsv1.Deployment{}
	key := types.NamespacedName{Name: name, Namespace: namespace}
	if err := r.Get(context.Background(), key, deploy); err != nil {
		t.Fatalf("unable to get deployment %s: %v", name, err)
	}
	return *deploy.Spec.DeepCopy()
}

// dbDeployment uses a distinct image to detect unintended deployment updates.
func dbDeployment(name, namespace, dbHost string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"name": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"name": name}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name:  name,
					Image: "registry.example.com/" + name,
					Env:   []corev1.EnvVar{{Name: "DB_HOST", Value: dbHost}},
				}}},
			},
		},
	}
}

// internalDBHost is the in-cluster PostgreSQL Service the Indexer and API point at by default.
func internalDBHost(namespace string) string {
	return "search-postgres." + namespace + ".svc"
}

// On a first install with an unusable external Secret, Search must not deploy the Indexer or
// the API against the internal database.
func TestReconcileExternalDBFailureSkipsIndexerAndAPI(t *testing.T) {
	namespace := "test-external-db-initial"
	instance := searchInstance(namespace)
	instance.Spec.ExternalDBInstance = "missing-external-pg"
	r := externalDBReconciler(t, instance)

	err := reconcileSearch(t, r, namespace)
	assert.ErrorContains(t, err, "get external PostgreSQL Secret",
		"the validation error must drive the requeue")

	for _, name := range []string{indexerDeploymentName, apiDeploymentName} {
		getErr := r.Get(context.Background(),
			types.NamespacedName{Name: name, Namespace: namespace}, &appsv1.Deployment{})
		assert.True(t, apierrors.IsNotFound(getErr),
			"%s must not be deployed while external PostgreSQL is unusable", name)
	}

	condition := storedCondition(t, r, instance, CONDITION_EXTERNAL_DB)
	if condition == nil {
		t.Fatal("expected the ExternalDatabaseReady condition to be set")
	}
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, reasonExternalDBValidationFailed, condition.Reason)
}

// Preserve existing external database configuration when validation fails.
func TestReconcileExternalDBFailureDoesNotFallBackToInternal(t *testing.T) {
	namespace := "test-external-db-existing"
	instance := searchInstance(namespace)
	instance.Spec.ExternalDBInstance = "my-external-pg"

	secret := externalDBSecret(validExternalDBData())
	secret.Namespace = namespace
	delete(secret.Data, "writer-password")

	r := externalDBReconciler(t, instance, secret,
		dbDeployment(indexerDeploymentName, namespace, "pg.example.com"),
		dbDeployment(apiDeploymentName, namespace, "pg.example.com"))

	specsBefore := map[string]appsv1.DeploymentSpec{}
	for _, name := range []string{indexerDeploymentName, apiDeploymentName} {
		specsBefore[name] = storedDeploymentSpec(t, r, name, namespace)
	}

	err := reconcileSearch(t, r, namespace)
	assert.ErrorContains(t, err, "writer-password")

	for _, name := range []string{indexerDeploymentName, apiDeploymentName} {
		assert.Equal(t, "pg.example.com", dbHostEnv(t, r, name, namespace),
			"%s must not be reverted to the internal database", name)
		assert.Equal(t, specsBefore[name], storedDeploymentSpec(t, r, name, namespace),
			"%s must be left untouched while external PostgreSQL is unusable", name)
	}

	condition := storedCondition(t, r, instance, CONDITION_EXTERNAL_DB)
	if condition == nil {
		t.Fatal("expected the ExternalDatabaseReady condition to be set")
	}
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Contains(t, condition.Message, "writer-password")
}

// Validation failures also block unrelated deployment updates, such as image changes.
func TestReconcileExternalDBFailureLeavesInternalDeploymentsUnchanged(t *testing.T) {
	namespace := "test-external-db-internal-existing"
	instance := searchInstance(namespace)
	instance.Spec.ExternalDBInstance = "my-external-pg"

	data := validExternalDBData()
	delete(data, "reader-user")
	delete(data, "reader-password")
	secret := externalDBSecret(data)
	secret.Namespace = namespace

	r := externalDBReconciler(t, instance, secret,
		dbDeployment(indexerDeploymentName, namespace, internalDBHost(namespace)),
		dbDeployment(apiDeploymentName, namespace, internalDBHost(namespace)))

	specsBefore := map[string]appsv1.DeploymentSpec{}
	for _, name := range []string{indexerDeploymentName, apiDeploymentName} {
		specsBefore[name] = storedDeploymentSpec(t, r, name, namespace)
	}

	err := reconcileSearch(t, r, namespace)
	assert.ErrorContains(t, err, "reader-user")
	assert.ErrorContains(t, err, "reader-password")

	for _, name := range []string{indexerDeploymentName, apiDeploymentName} {
		assert.Equal(t, internalDBHost(namespace), dbHostEnv(t, r, name, namespace),
			"%s must stay on the internal database", name)
		assert.Equal(t, specsBefore[name], storedDeploymentSpec(t, r, name, namespace),
			"%s must be left untouched while external PostgreSQL is unusable", name)
	}

	condition := storedCondition(t, r, instance, CONDITION_EXTERNAL_DB)
	if condition == nil {
		t.Fatal("expected the ExternalDatabaseReady condition to be set")
	}
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, reasonExternalDBValidationFailed, condition.Reason)
	assert.Contains(t, condition.Message, "reader-user")
	assert.Contains(t, condition.Message, "reader-password")
}

func TestReconcileRetriesExternalDBStatusWrite(t *testing.T) {
	for _, tc := range []struct {
		name       string
		oldStatus  metav1.ConditionStatus
		wantStatus metav1.ConditionStatus
		configured bool
		invalid    bool
	}{
		{name: "enable", oldStatus: metav1.ConditionFalse, wantStatus: metav1.ConditionTrue, configured: true},
		{name: "disable", oldStatus: metav1.ConditionTrue},
		{name: "reject", oldStatus: metav1.ConditionTrue, wantStatus: metav1.ConditionFalse, configured: true, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespace := "test-db-status-" + tc.name
			instance := searchInstance(namespace, metav1.Condition{
				Type: CONDITION_EXTERNAL_DB, Status: tc.oldStatus, Reason: "Test", LastTransitionTime: metav1.Now(),
			})
			secret := externalDBSecret(validExternalDBData())
			secret.Namespace = namespace
			if tc.configured {
				instance.Spec.ExternalDBInstance = secret.Name
			}
			if tc.invalid {
				delete(secret.Data, externalDBWriterPasswordKey)
			}
			writeErr := errors.New("injected status write failure")
			failWrite := true
			r := externalDBReconcilerWithInterceptor(t, interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, cl client.Client, subResource string, obj client.Object,
					opts ...client.SubResourceUpdateOption) error {
					if _, ok := obj.(*searchv1alpha1.Search); ok && subResource == "status" && failWrite {
						failWrite = false
						return writeErr
					}
					return cl.SubResource(subResource).Update(ctx, obj, opts...)
				},
			}, instance, secret,
				dbDeployment(indexerDeploymentName, namespace, "previous.example.com"),
				dbDeployment(apiDeploymentName, namespace, "previous.example.com"))
			r.validateExternalDBConn = func(context.Context, *ExternalDBConfig) error { return nil }

			err := reconcileSearch(t, r, namespace)
			assert.ErrorIs(t, err, writeErr, "controller-runtime must retry the failed status write")
			if tc.invalid {
				assert.ErrorContains(t, err, externalDBWriterPasswordKey, "keep the validation error too")
			}
			if condition := storedCondition(t, r, instance, CONDITION_EXTERNAL_DB); assert.NotNil(t, condition) {
				assert.Equal(t, tc.oldStatus, condition.Status, "the failed write must not leak into later status updates")
			}
			wantHost := internalDBHost(namespace)
			if tc.invalid {
				wantHost = "previous.example.com"
			} else if tc.configured {
				wantHost = string(secret.Data[externalDBHostKey])
			}
			for _, name := range []string{indexerDeploymentName, apiDeploymentName} {
				assert.Equal(t, wantHost, dbHostEnv(t, r, name, namespace), "%s must follow the validation result", name)
			}

			err = reconcileSearch(t, r, namespace)
			if tc.invalid {
				assert.ErrorContains(t, err, externalDBWriterPasswordKey)
				assert.NotErrorIs(t, err, writeErr)
			} else {
				assert.NoError(t, err)
			}
			condition := storedCondition(t, r, instance, CONDITION_EXTERNAL_DB)
			if tc.wantStatus == "" {
				assert.Nil(t, condition, "the retry must remove the stale condition")
			} else if assert.NotNil(t, condition) {
				assert.Equal(t, tc.wantStatus, condition.Status, "the retry must persist the correct condition")
			}
		})
	}
}

// --- External PostgreSQL validation caching -------------------------------

// countingValidator returns a connection validator that records how many times
// it ran and returns errs[n] on the nth call (nil once errs is exhausted).
func countingValidator(calls *int, errs ...error) func(context.Context, *ExternalDBConfig) error {
	return func(context.Context, *ExternalDBConfig) error {
		index := *calls
		*calls++
		if index < len(errs) {
			return errs[index]
		}
		return nil
	}
}

// cachingReconciler returns a reconciler wired to a counting validator and
// preloaded with the given objects.
func cachingReconciler(calls *int, errs []error, objects ...client.Object) *SearchReconciler {
	cl := fake.NewClientBuilder().WithObjects(objects...).Build()
	return &SearchReconciler{
		Client:                 cl,
		APIReader:              cl,
		validateExternalDBConn: countingValidator(calls, errs...),
	}
}

func externalDBInstance(namespace, secretName string) *searchv1alpha1.Search {
	instance := &searchv1alpha1.Search{}
	instance.Namespace = namespace
	instance.Spec.ExternalDBInstance = secretName
	return instance
}

func TestExternalDBValidationIsCachedForUnchangedSecret(t *testing.T) {
	ctx := context.Background()
	secret := externalDBSecret(validExternalDBData())
	calls := 0
	r := cachingReconciler(&calls, nil, secret)
	instance := externalDBInstance(secret.Namespace, secret.Name)

	for i := 0; i < 3; i++ {
		db, err := r.validateExternalPostgres(ctx, instance)
		assert.NoError(t, err)
		assert.NotNil(t, db, "config must still be returned on a cache hit")
		assert.Equal(t, "pg.example.com", db.Host)
	}

	assert.Equal(t, 1, calls, "unchanged Secret must be validated only once")
}

func TestExternalDBValidationRerunsWhenSecretChanges(t *testing.T) {
	ctx := context.Background()
	secret := externalDBSecret(validExternalDBData())
	calls := 0
	r := cachingReconciler(&calls, nil, secret)
	instance := externalDBInstance(secret.Namespace, secret.Name)

	_, err := r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err)

	secret.Data["database-name"] = []byte("search2")
	assert.NoError(t, r.Update(ctx, secret))

	db, err := r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err)
	assert.Equal(t, "search2", db.Database)
	assert.Equal(t, 2, calls, "a changed Secret must be revalidated")
}

// Editing a TLS key bumps the Secret's resourceVersion like any other write, so
// the result cached for the previous revision must not be reused.
func TestExternalDBValidationRerunsWhenTLSKeysChange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		key    string
		value  string
		verify func(*testing.T, *ExternalDBConfig)
	}{
		{
			name: "db-ssl-mode", key: externalDBSSLModeKey, value: externalDBSSLModeVerifyFull,
			verify: func(t *testing.T, db *ExternalDBConfig) {
				assert.Equal(t, externalDBSSLModeVerifyFull, db.SSLMode)
			},
		},
		{
			name: "ca-configmap", key: externalDBCAConfigMapKey, value: "search-external-pg-ca",
			verify: func(t *testing.T, db *ExternalDBConfig) {
				assert.Equal(t, "search-external-pg-ca", db.CAConfigMap)
				assert.NotEmpty(t, db.CACert, "the referenced CA must be resolved")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			secret := externalDBSecret(validExternalDBData())
			caConfigMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name: "search-external-pg-ca", Namespace: secret.Namespace,
				},
				Data: map[string]string{externalDBCAKey: testCAPEM(t)},
			}
			calls := 0
			r := cachingReconciler(&calls, nil, secret, caConfigMap)
			instance := externalDBInstance(secret.Namespace, secret.Name)

			_, err := r.validateExternalPostgres(ctx, instance)
			require.NoError(t, err)
			require.Equal(t, 1, calls)

			// A second pass without changes must reuse the cached result.
			_, err = r.validateExternalPostgres(ctx, instance)
			require.NoError(t, err)
			require.Equal(t, 1, calls, "an unchanged Secret must not be revalidated")

			secret.Data[tc.key] = []byte(tc.value)
			require.NoError(t, r.Update(ctx, secret))

			db, err := r.validateExternalPostgres(ctx, instance)
			require.NoError(t, err)
			assert.Equal(t, 2, calls, "a changed TLS key must be revalidated")
			tc.verify(t, db)
		})
	}
}

// Rotating the CA bundle leaves the Secret untouched, so the cache must key on
// the ConfigMap revision too or the operator keeps trusting the old bundle
// until the TTL expires.
func TestExternalDBValidationRerunsWhenCAConfigMapChanges(t *testing.T) {
	ctx := context.Background()
	data := validExternalDBData()
	data[externalDBCAConfigMapKey] = "search-external-pg-ca"
	secret := externalDBSecret(data)

	firstCA := testCAPEM(t)
	caConfigMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "search-external-pg-ca", Namespace: secret.Namespace},
		Data:       map[string]string{externalDBCAKey: firstCA},
	}
	calls := 0
	r := cachingReconciler(&calls, nil, secret, caConfigMap)
	instance := externalDBInstance(secret.Namespace, secret.Name)

	db, err := r.validateExternalPostgres(ctx, instance)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, firstCA, db.CACert)

	// An unchanged ConfigMap must still hit the cache.
	_, err = r.validateExternalPostgres(ctx, instance)
	require.NoError(t, err)
	require.Equal(t, 1, calls, "an unchanged CA must not be revalidated")

	rotatedCA := testCAPEM(t)
	require.NotEqual(t, firstCA, rotatedCA)
	caConfigMap.Data[externalDBCAKey] = rotatedCA
	require.NoError(t, r.Update(ctx, caConfigMap))

	db, err = r.validateExternalPostgres(ctx, instance)
	require.NoError(t, err)
	assert.Equal(t, 2, calls, "a rotated CA bundle must be revalidated")
	assert.Equal(t, rotatedCA, db.CACert, "the rotated bundle must be the one used")
}

func TestExternalDBValidationRerunsAfterTTLExpires(t *testing.T) {
	ctx := context.Background()
	secret := externalDBSecret(validExternalDBData())
	calls := 0
	r := cachingReconciler(&calls, nil, secret)
	instance := externalDBInstance(secret.Namespace, secret.Name)

	_, err := r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err)

	// Age the cached result past the TTL.
	r.externalDBCache.mu.Lock()
	r.externalDBCache.validatedAt = time.Now().Add(-externalDBValidationTTL - time.Second)
	r.externalDBCache.mu.Unlock()

	_, err = r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err)
	assert.Equal(t, 2, calls, "an expired result must be revalidated")
}

func TestExternalDBValidationRerunsAfterFailure(t *testing.T) {
	ctx := context.Background()
	secret := externalDBSecret(validExternalDBData())
	calls := 0
	r := cachingReconciler(&calls, []error{errors.New("connection refused")}, secret)
	instance := externalDBInstance(secret.Namespace, secret.Name)

	db, err := r.validateExternalPostgres(ctx, instance)
	assert.Nil(t, db, "a failed validation must not return a usable config")
	assert.ErrorContains(t, err, "connection refused")

	db, err = r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err)
	assert.NotNil(t, db)
	assert.Equal(t, 2, calls, "a failed validation must never be cached")
}

func TestExternalDBValidationRerunsWhenSecretSwitches(t *testing.T) {
	ctx := context.Background()
	first := externalDBSecret(validExternalDBData())
	second := externalDBSecret(validExternalDBData())
	second.Name = "other-external-pg"
	second.Data["database-host"] = []byte("pg2.example.com")

	calls := 0
	r := cachingReconciler(&calls, nil, first, second)
	instance := externalDBInstance(first.Namespace, first.Name)

	_, err := r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err)

	instance.Spec.ExternalDBInstance = second.Name
	db, err := r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err)
	assert.Equal(t, "pg2.example.com", db.Host)
	assert.Equal(t, 2, calls, "switching to a different Secret must revalidate")
}

func TestExternalDBValidationRevalidatesAfterExternalDBRemoved(t *testing.T) {
	ctx := context.Background()
	secret := externalDBSecret(validExternalDBData())
	calls := 0
	r := cachingReconciler(&calls, nil, secret)
	instance := externalDBInstance(secret.Namespace, secret.Name)

	_, err := r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err)

	// External PostgreSQL is removed from the CR.
	instance.Spec.ExternalDBInstance = ""
	db, err := r.validateExternalPostgres(ctx, instance)
	assert.Nil(t, db)
	assert.NoError(t, err)
	assert.Equal(t, 1, calls, "removing the config must not trigger validation")

	// Re-enabling it must validate again rather than reuse the stale result.
	instance.Spec.ExternalDBInstance = secret.Name
	_, err = r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err)
	assert.Equal(t, 2, calls, "re-enabling must revalidate")
}

func TestExternalDBValidationRevalidatesAfterSecretDeleted(t *testing.T) {
	ctx := context.Background()
	secret := externalDBSecret(validExternalDBData())
	calls := 0
	r := cachingReconciler(&calls, nil, secret)
	instance := externalDBInstance(secret.Namespace, secret.Name)

	_, err := r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err)

	assert.NoError(t, r.Delete(ctx, secret))
	db, err := r.validateExternalPostgres(ctx, instance)
	assert.Nil(t, db)
	assert.ErrorContains(t, err, "get external PostgreSQL Secret")

	recreated := externalDBSecret(validExternalDBData())
	assert.NoError(t, r.Create(ctx, recreated))
	_, err = r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err)
	assert.Equal(t, 2, calls, "a recreated Secret must be revalidated")
}

// --- Uncached Secret reads -------------------------------------------------

// strippedSecret mimics what the manager's Secret cache transform stores:
// identity is preserved, Data and StringData are dropped.
func strippedSecret(secret *corev1.Secret) *corev1.Secret {
	stripped := secret.DeepCopy()
	stripped.Data = nil
	stripped.StringData = nil
	return stripped
}

func TestValidateExternalPostgresRequiresUncachedReader(t *testing.T) {
	ctx := context.Background()
	secret := externalDBSecret(validExternalDBData())
	calls := 0
	r := &SearchReconciler{
		Client:                 fake.NewClientBuilder().WithObjects(secret).Build(),
		validateExternalDBConn: countingValidator(&calls),
	}
	instance := externalDBInstance(secret.Namespace, secret.Name)

	db, err := r.validateExternalPostgres(ctx, instance)
	assert.Nil(t, db, "must not validate without an uncached reader")
	assert.ErrorContains(t, err, "uncached reader")
	assert.Equal(t, 0, calls, "must not dial the database without an uncached reader")
}

// The manager's Secret cache strips Data, so the customer Secret must be read
// straight from the API server.
func TestValidateExternalPostgresBypassesCachedClient(t *testing.T) {
	ctx := context.Background()
	secret := externalDBSecret(validExternalDBData())
	calls := 0
	r := &SearchReconciler{
		Client:                 fake.NewClientBuilder().WithObjects(strippedSecret(secret)).Build(),
		APIReader:              fake.NewClientBuilder().WithObjects(secret).Build(),
		validateExternalDBConn: countingValidator(&calls),
	}
	instance := externalDBInstance(secret.Namespace, secret.Name)

	db, err := r.validateExternalPostgres(ctx, instance)
	assert.NoError(t, err, "reading through the cached client would drop every key")
	assert.NotNil(t, db)
	assert.Equal(t, "pg.example.com", db.Host)
	assert.Equal(t, 1, calls)
}

// --- Cache identity --------------------------------------------------------

func TestExternalDBValidationCacheIdentity(t *testing.T) {
	base := externalDBValidationIdentity{
		namespace: "test-namespace", name: "my-external-pg", uid: "uid-1", resourceVersion: "7",
		caUID: "ca-uid-1", caResourceVersion: "3",
	}
	with := func(mutate func(*externalDBValidationIdentity)) externalDBValidationIdentity {
		other := base
		mutate(&other)
		return other
	}

	for _, tc := range []struct {
		name  string
		other externalDBValidationIdentity
		hit   bool
	}{
		{"identical", base, true},
		{"different namespace", with(func(i *externalDBValidationIdentity) { i.namespace = "other-ns" }), false},
		{"different name", with(func(i *externalDBValidationIdentity) { i.name = "other-pg" }), false},
		{"recreated with same name and revision",
			with(func(i *externalDBValidationIdentity) { i.uid = "uid-2" }), false},
		{"edited", with(func(i *externalDBValidationIdentity) { i.resourceVersion = "8" }), false},
		// The Secret is untouched when the customer rotates the CA bundle.
		{"rotated CA bundle", with(func(i *externalDBValidationIdentity) { i.caResourceVersion = "4" }), false},
		{"recreated CA ConfigMap", with(func(i *externalDBValidationIdentity) { i.caUID = "ca-uid-2" }), false},
		{"CA reference dropped", with(func(i *externalDBValidationIdentity) {
			i.caUID, i.caResourceVersion = "", ""
		}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := &externalDBValidationCache{}
			cache.record(base, time.Now())
			assert.Equal(t, tc.hit, cache.valid(tc.other, time.Now()))
		})
	}
}

func TestExternalDBValidationCacheRejectsEmptyIdentity(t *testing.T) {
	cache := &externalDBValidationCache{}
	assert.False(t, cache.valid(externalDBValidationIdentity{}, time.Now()),
		"an empty cache must never report a hit")
}

// --- Mapped watch on the referenced customer Secret ------------------------

func TestMapExternalDBSecret(t *testing.T) {
	namespace := "test-namespace"
	instance := searchInstance(namespace)
	instance.Spec.ExternalDBInstance = "my-external-pg"

	s := scheme.Scheme
	if err := searchv1alpha1.SchemeBuilder.AddToScheme(s); err != nil {
		t.Fatalf("error adding search scheme: %v", err)
	}
	r := &SearchReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithObjects(instance).Build(),
		Scheme: s,
	}

	secretIn := func(name, ns string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	}

	t.Run("referenced Secret enqueues the Search CR", func(t *testing.T) {
		got := r.mapExternalDBSecret(context.Background(), secretIn("my-external-pg", namespace))
		assert.Equal(t, []reconcile.Request{{
			NamespacedName: types.NamespacedName{Name: OperatorName, Namespace: namespace},
		}}, got)
	})

	t.Run("unrelated Secret is ignored", func(t *testing.T) {
		assert.Empty(t, r.mapExternalDBSecret(context.Background(), secretIn("search-postgres", namespace)))
	})

	t.Run("operator-managed Secret is ignored", func(t *testing.T) {
		assert.Empty(t, r.mapExternalDBSecret(context.Background(), secretIn(apiReadonlySecretName, namespace)))
	})

	t.Run("same name in another namespace is ignored", func(t *testing.T) {
		assert.Empty(t, r.mapExternalDBSecret(context.Background(), secretIn("my-external-pg", "other-ns")))
	})
}

func TestMapExternalDBSecretIgnoresSearchWithoutExternalDB(t *testing.T) {
	namespace := "test-namespace"
	instance := searchInstance(namespace) // no externalDBInstance set

	s := scheme.Scheme
	if err := searchv1alpha1.SchemeBuilder.AddToScheme(s); err != nil {
		t.Fatalf("error adding search scheme: %v", err)
	}
	r := &SearchReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithObjects(instance).Build(),
		Scheme: s,
	}

	// An empty externalDBInstance must not match a Secret with an empty name.
	assert.Empty(t, r.mapExternalDBSecret(context.Background(),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "", Namespace: namespace}}))
	assert.Empty(t, r.mapExternalDBSecret(context.Background(),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "my-external-pg", Namespace: namespace}}))
}

// --- Mapped watch on the referenced customer CA ConfigMap -----------------

func TestMapExternalDBCAConfigMap(t *testing.T) {
	namespace := "test-namespace"
	instance := searchInstance(namespace)
	instance.Spec.ExternalDBInstance = "my-external-pg"

	data := validExternalDBData()
	data[externalDBCAConfigMapKey] = "search-external-pg-ca"
	secret := externalDBSecret(data)
	secret.Namespace = namespace

	s := scheme.Scheme
	if err := searchv1alpha1.SchemeBuilder.AddToScheme(s); err != nil {
		t.Fatalf("error adding search scheme: %v", err)
	}
	// The manager's cache strips Data and StringData from Secrets, so only the
	// uncached reader can see the CA reference.
	r := &SearchReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).
			WithObjects(instance, strippedSecret(secret)).Build(),
		APIReader: fake.NewClientBuilder().WithScheme(s).WithObjects(secret).Build(),
		Scheme:    s,
	}

	configMapIn := func(name, ns string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	}

	t.Run("referenced CA ConfigMap enqueues the Search CR", func(t *testing.T) {
		got := r.mapExternalDBCAConfigMap(context.Background(),
			configMapIn("search-external-pg-ca", namespace))
		assert.Equal(t, []reconcile.Request{{
			NamespacedName: types.NamespacedName{Name: OperatorName, Namespace: namespace},
		}}, got)
	})

	// Deletion is mapped like any other change to the CA.
	t.Run("a deleted CA ConfigMap enqueues the Search CR", func(t *testing.T) {
		deleted := configMapIn("search-external-pg-ca", namespace)
		deleted.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		got := r.mapExternalDBCAConfigMap(context.Background(), deleted)
		assert.Equal(t, []reconcile.Request{{
			NamespacedName: types.NamespacedName{Name: OperatorName, Namespace: namespace},
		}}, got)
	})

	t.Run("the stripped cached Secret is not enough", func(t *testing.T) {
		cachedOnly := &SearchReconciler{Client: r.Client, APIReader: r.Client, Scheme: s}
		assert.Empty(t, cachedOnly.mapExternalDBCAConfigMap(context.Background(),
			configMapIn("search-external-pg-ca", namespace)),
			"a Secret without Data carries no CA reference")
	})

	t.Run("no uncached reader is configured", func(t *testing.T) {
		noReader := &SearchReconciler{Client: r.Client, Scheme: s}
		assert.Empty(t, noReader.mapExternalDBCAConfigMap(context.Background(),
			configMapIn("search-external-pg-ca", namespace)))
	})

	t.Run("unrelated ConfigMap is ignored", func(t *testing.T) {
		assert.Empty(t, r.mapExternalDBCAConfigMap(context.Background(),
			configMapIn("search-indexer-config", namespace)))
	})

	t.Run("same name in another namespace is ignored", func(t *testing.T) {
		assert.Empty(t, r.mapExternalDBCAConfigMap(context.Background(),
			configMapIn("search-external-pg-ca", "other-ns")))
	})

	t.Run("an unnamed ConfigMap is ignored", func(t *testing.T) {
		assert.Empty(t, r.mapExternalDBCAConfigMap(context.Background(), configMapIn("", namespace)))
	})
}

// A Secret without a ca-configmap key must not match a ConfigMap, and a Search
// CR without an external DB must not be enqueued at all.
func TestMapExternalDBCAConfigMapWithoutCAReference(t *testing.T) {
	namespace := "test-namespace"
	withExternalDB := searchInstance(namespace)
	withExternalDB.Spec.ExternalDBInstance = "my-external-pg"

	secret := externalDBSecret(validExternalDBData()) // no ca-configmap key
	secret.Namespace = namespace

	s := scheme.Scheme
	if err := searchv1alpha1.SchemeBuilder.AddToScheme(s); err != nil {
		t.Fatalf("error adding search scheme: %v", err)
	}

	t.Run("Secret without a CA reference", func(t *testing.T) {
		r := &SearchReconciler{
			Client: fake.NewClientBuilder().WithScheme(s).
				WithObjects(withExternalDB, strippedSecret(secret)).Build(),
			APIReader: fake.NewClientBuilder().WithScheme(s).WithObjects(secret).Build(),
			Scheme:    s,
		}
		assert.Empty(t, r.mapExternalDBCAConfigMap(context.Background(),
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: "search-external-pg-ca", Namespace: namespace}}))
	})

	t.Run("Search CR without an external database", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(searchInstance(namespace)).Build()
		r := &SearchReconciler{Client: cl, APIReader: cl, Scheme: s}
		assert.Empty(t, r.mapExternalDBCAConfigMap(context.Background(),
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: "search-external-pg-ca", Namespace: namespace}}))
	})

	t.Run("referenced Secret is missing", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(withExternalDB).Build()
		r := &SearchReconciler{Client: cl, APIReader: cl, Scheme: s}
		assert.Empty(t, r.mapExternalDBCAConfigMap(context.Background(),
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: "search-external-pg-ca", Namespace: namespace}}))
	})
}

// --- External PostgreSQL TLS ----------------------------------------------

// testCAPEM returns a self-signed CA certificate in PEM form.
func testCAPEM(t *testing.T) string {
	t.Helper()

	caPEM, _ := testCAIssuer(t)
	return caPEM
}

func TestParseExternalDBSecretSSLMode(t *testing.T) {
	t.Run("absent key defaults to require", func(t *testing.T) {
		config, err := parseExternalDBSecret(externalDBSecret(validExternalDBData()))
		assert.NoError(t, err)
		assert.Equal(t, externalDBSSLModeRequire, config.SSLMode)
	})

	for _, mode := range []string{
		externalDBSSLModeRequire, externalDBSSLModeVerifyCA, externalDBSSLModeVerifyFull,
	} {
		t.Run("accepts "+mode, func(t *testing.T) {
			data := validExternalDBData()
			data[externalDBSSLModeKey] = mode
			config, err := parseExternalDBSecret(externalDBSecret(data))
			assert.NoError(t, err)
			assert.Equal(t, mode, config.SSLMode)
		})
	}

	// An empty value is explicitly set, so it is malformed rather than unset.
	// The modes that permit a plaintext connection must never be accepted.
	for _, invalid := range []string{"", " ", "disable", "allow", "prefer", "Verify-Full", "yes"} {
		t.Run("rejects "+invalid, func(t *testing.T) {
			data := validExternalDBData()
			data[externalDBSSLModeKey] = invalid
			_, err := parseExternalDBSecret(externalDBSecret(data))
			assert.ErrorContains(t, err, externalDBSSLModeKey)
		})
	}
}

func TestParseExternalDBSecretCAConfigMap(t *testing.T) {
	t.Run("absent key falls back to system trust", func(t *testing.T) {
		config, err := parseExternalDBSecret(externalDBSecret(validExternalDBData()))
		assert.NoError(t, err)
		assert.Empty(t, config.CAConfigMap, "no CA reference means the system trust store")
		assert.Empty(t, config.CACert)
	})

	t.Run("a ConfigMap name is accepted", func(t *testing.T) {
		data := validExternalDBData()
		data[externalDBCAConfigMapKey] = "search-external-pg-ca"
		config, err := parseExternalDBSecret(externalDBSecret(data))
		assert.NoError(t, err)
		assert.Equal(t, "search-external-pg-ca", config.CAConfigMap)
	})

	for _, invalid := range []string{"", "   "} {
		t.Run("rejects an empty name", func(t *testing.T) {
			data := validExternalDBData()
			data[externalDBCAConfigMapKey] = invalid
			_, err := parseExternalDBSecret(externalDBSecret(data))
			assert.ErrorContains(t, err, externalDBCAConfigMapKey)
		})
	}
}

func TestExternalDBCAFromConfigMap(t *testing.T) {
	validCA := testCAPEM(t)
	configMap := func(data map[string]string, binary map[string][]byte) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "search-external-pg-ca", Namespace: "test-ns"},
			Data:       data,
			BinaryData: binary,
		}
	}

	t.Run("valid CA from Data", func(t *testing.T) {
		caPEM, err := externalDBCAFromConfigMap(configMap(map[string]string{externalDBCAKey: validCA}, nil))
		assert.NoError(t, err)
		assert.Equal(t, validCA, caPEM)
	})

	t.Run("valid CA from BinaryData", func(t *testing.T) {
		caPEM, err := externalDBCAFromConfigMap(
			configMap(nil, map[string][]byte{externalDBCAKey: []byte(validCA)}))
		assert.NoError(t, err)
		assert.Equal(t, validCA, caPEM)
	})

	t.Run("missing key is rejected", func(t *testing.T) {
		_, err := externalDBCAFromConfigMap(configMap(map[string]string{"other": validCA}, nil))
		assert.ErrorContains(t, err, externalDBCAKey)
	})

	t.Run("empty CA is rejected", func(t *testing.T) {
		_, err := externalDBCAFromConfigMap(configMap(map[string]string{externalDBCAKey: ""}, nil))
		assert.ErrorContains(t, err, externalDBCAKey)
	})

	t.Run("unparseable CA is rejected without echoing it", func(t *testing.T) {
		_, err := externalDBCAFromConfigMap(
			configMap(map[string]string{externalDBCAKey: "totally bogus content"}, nil))
		if assert.Error(t, err) {
			assert.NotContains(t, err.Error(), "totally bogus content")
		}
	})
}

// The validation connection must build the same TLS guarantees that
// search-indexer and search-v2-api get from pgconn for the same mode.
func TestExternalDBConnConfigPerMode(t *testing.T) {
	validCA := testCAPEM(t)

	for _, tc := range []struct {
		name           string
		mode           string
		caCert         string
		wantSkipVerify bool
		wantCallback   bool
		wantRoots      bool
	}{
		{"require without a CA does not verify", externalDBSSLModeRequire, "", true, false, false},
		{"require with a CA behaves like verify-ca", externalDBSSLModeRequire, validCA, true, true, true},
		{"verify-ca checks the chain only", externalDBSSLModeVerifyCA, "", true, true, false},
		{"verify-ca trusts a custom CA", externalDBSSLModeVerifyCA, validCA, true, true, true},
		{"verify-full checks the hostname", externalDBSSLModeVerifyFull, "", false, false, false},
		{"verify-full trusts a custom CA", externalDBSSLModeVerifyFull, validCA, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &ExternalDBConfig{
				Host: "pg.example.com", Port: "5432", Database: "search",
				WriterUser: "writer-1", WriterPassword: testWriterPassword,
				ReaderUser: "reader-1", ReaderPassword: testReaderPassword,
				SSLMode: tc.mode, CACert: tc.caCert,
			}

			connConfig, err := externalDBConnConfig(db)
			require.NoError(t, err)
			require.NotNil(t, connConfig.TLSConfig, "TLS must never be disabled")

			assert.Equal(t, tc.wantSkipVerify, connConfig.TLSConfig.InsecureSkipVerify)
			assert.Equal(t, tc.wantCallback, connConfig.TLSConfig.VerifyPeerCertificate != nil,
				"verify-ca must verify the chain through a callback")
			assert.Equal(t, tc.wantRoots, connConfig.TLSConfig.RootCAs != nil,
				"a nil pool means the system trust store")
			assert.Equal(t, db.Host, connConfig.TLSConfig.ServerName)
			assert.GreaterOrEqual(t, int(connConfig.TLSConfig.MinVersion), int(tls.VersionTLS12))
			assert.Empty(t, connConfig.Fallbacks, "no plaintext fallback is permitted")
			assert.Equal(t, db.Database, connConfig.Database)
		})
	}

	t.Run("an unset mode defaults to require", func(t *testing.T) {
		db := &ExternalDBConfig{Host: "pg.example.com", Port: "5432", Database: "search"}
		connConfig, err := externalDBConnConfig(db)
		require.NoError(t, err)
		require.NotNil(t, connConfig.TLSConfig)
		assert.True(t, connConfig.TLSConfig.InsecureSkipVerify)
		assert.Empty(t, connConfig.Fallbacks)
	})
}

// testCAIssuer mints a CA and returns it in PEM form plus a function that
// issues leaf certificates signed by it for an arbitrary host.
func testCAIssuer(t *testing.T) (string, func(host string) []byte) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "search-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))

	serial := int64(1)
	issueLeaf := func(host string) []byte {
		serial++
		leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		leafTemplate := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: host},
			DNSNames:     []string{host},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
		require.NoError(t, err)
		return leafDER
	}

	return caPEM, issueLeaf
}

// externalDBTestConfig returns a connection configuration for the given mode
// and CA, as the validation connection would build it.
func externalDBTestConfig(t *testing.T, mode, caPEM string) *pgx.ConnConfig {
	t.Helper()

	connConfig, err := externalDBConnConfig(&ExternalDBConfig{
		Host: "pg.example.com", Port: "5432", Database: "search",
		WriterUser: "writer-1", WriterPassword: testWriterPassword,
		ReaderUser: "reader-1", ReaderPassword: testReaderPassword,
		SSLMode: mode, CACert: caPEM,
	})
	require.NoError(t, err)
	require.NotNil(t, connConfig.TLSConfig, "TLS must never be disabled")
	return connConfig
}

// verify-ca authenticates the issuer, not the name. The verification pgx
// installs must accept any certificate that chains to the CA we injected,
// including one issued for a different host, and reject anything else. This
// exercises the configuration the validation connection actually uses, so it
// also pins that injecting RootCAs after parsing reaches the verification.
func TestExternalDBVerifyChain(t *testing.T) {
	trustedCA, issueTrusted := testCAIssuer(t)
	_, issueUntrusted := testCAIssuer(t)

	connConfig := externalDBTestConfig(t, externalDBSSLModeVerifyCA, trustedCA)
	verify := connConfig.TLSConfig.VerifyPeerCertificate
	require.NotNil(t, verify, "verify-ca must verify the chain through a callback")

	t.Run("a trusted chain is accepted", func(t *testing.T) {
		assert.NoError(t, verify([][]byte{issueTrusted("pg.example.com")}, nil))
	})

	t.Run("a hostname mismatch is accepted for a trusted chain", func(t *testing.T) {
		assert.NoError(t, verify([][]byte{issueTrusted("someone-else.example.com")}, nil),
			"verify-ca must not check the hostname")
	})

	t.Run("an untrusted chain is rejected", func(t *testing.T) {
		err := verify([][]byte{issueUntrusted("pg.example.com")}, nil)
		assert.Error(t, err, "a certificate from an unknown CA must not be trusted")
	})

	t.Run("an unparseable certificate is rejected", func(t *testing.T) {
		err := verify([][]byte{[]byte("not a certificate")}, nil)
		assert.Error(t, err)
	})

	t.Run("require with a CA verifies the same chain", func(t *testing.T) {
		requireConfig := externalDBTestConfig(t, externalDBSSLModeRequire, trustedCA)
		require.NotNil(t, requireConfig.TLSConfig.VerifyPeerCertificate)
		assert.NoError(t, requireConfig.TLSConfig.VerifyPeerCertificate(
			[][]byte{issueTrusted("pg.example.com")}, nil))
		assert.Error(t, requireConfig.TLSConfig.VerifyPeerCertificate(
			[][]byte{issueUntrusted("pg.example.com")}, nil))
	})

	// The reader connection is a Copy() of the writer's, which clones the TLS
	// settings. The clone must keep verifying against the same CA.
	t.Run("a copied configuration still verifies", func(t *testing.T) {
		clone := connConfig.Copy()
		require.NotNil(t, clone.TLSConfig.VerifyPeerCertificate)
		assert.NotNil(t, clone.TLSConfig.RootCAs)
		assert.NoError(t, clone.TLSConfig.VerifyPeerCertificate(
			[][]byte{issueTrusted("pg.example.com")}, nil))
		assert.Error(t, clone.TLSConfig.VerifyPeerCertificate(
			[][]byte{issueUntrusted("pg.example.com")}, nil))
	})
}

// The CA comes from the referenced ConfigMap only. A PGSSLROOTCERT left in the
// operator's environment must neither replace the trust store nor break the
// connection settings.
func TestExternalDBConnConfigIgnoresAmbientRootCert(t *testing.T) {
	t.Setenv("PGSSLROOTCERT", filepath.Join(t.TempDir(), "does-not-exist.crt"))

	trustedCA, issueTrusted := testCAIssuer(t)

	// Both cases also pin that the unreadable ambient path does not make
	// ParseConfig fail: externalDBTestConfig requires it to succeed.
	t.Run("no CA still means the system trust store", func(t *testing.T) {
		connConfig := externalDBTestConfig(t, externalDBSSLModeVerifyFull, "")
		assert.Nil(t, connConfig.TLSConfig.RootCAs)
	})

	t.Run("the configured CA is the trust store", func(t *testing.T) {
		connConfig := externalDBTestConfig(t, externalDBSSLModeVerifyCA, trustedCA)
		require.NotNil(t, connConfig.TLSConfig.VerifyPeerCertificate)
		assert.NoError(t, connConfig.TLSConfig.VerifyPeerCertificate(
			[][]byte{issueTrusted("pg.example.com")}, nil))
	})
}

// A host pgx resolves to a Unix socket gets no TLS settings at all, which would
// send the credentials in the clear.
func TestExternalDBConnConfigRejectsUnixSocket(t *testing.T) {
	_, err := externalDBConnConfig(&ExternalDBConfig{
		Host: "/var/run/postgresql", Port: "5432", Database: "search",
		WriterUser: "writer-1", WriterPassword: testWriterPassword,
		ReaderUser: "reader-1", ReaderPassword: testReaderPassword,
		SSLMode: externalDBSSLModeVerifyFull,
	})
	assert.ErrorContains(t, err, "does not accept a TLS connection")
}

// A referenced CA ConfigMap that does not exist must fail validation rather
// than silently falling back to the system trust store.
func TestExternalDBValidationMissingCAConfigMap(t *testing.T) {
	ctx := context.Background()
	data := validExternalDBData()
	data[externalDBCAConfigMapKey] = "search-external-pg-ca"
	secret := externalDBSecret(data)

	calls := 0
	r := cachingReconciler(&calls, nil, secret)

	_, err := r.validateExternalPostgres(ctx, externalDBInstance(secret.Namespace, secret.Name))
	require.Error(t, err)
	assert.ErrorContains(t, err, "search-external-pg-ca")
	assert.Equal(t, 0, calls, "the connection must not be attempted without the referenced CA")
}
