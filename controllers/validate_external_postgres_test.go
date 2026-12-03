// Copyright Contributors to the Open Cluster Management project
package controllers

import (
	"context"
	"testing"

	monitorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	searchv1alpha1 "github.com/stolostron/search-v2-operator/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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

	r := &SearchReconciler{
		Client: fake.NewClientBuilder().WithObjects(secret).Build(),
	}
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
	r.reportExternalDBStatus(context.Background(), instance, nil, validationErr)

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
	r.reportExternalDBStatus(context.Background(), instance, nil, validationErr)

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
	r.reportExternalDBStatus(context.Background(), instance, db, nil)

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

	r.reportExternalDBStatus(context.Background(), instance, nil, nil)

	assert.Nil(t, storedCondition(t, r, instance, CONDITION_EXTERNAL_DB))
	assert.NotNil(t, storedCondition(t, r, instance, CONDITION_GLOBAL_SEARCH),
		"unrelated conditions must be preserved")
}

// Reconciles are frequent, so an unchanged outcome must not write the status on every pass.
func TestReportExternalDBStatusDoesNotRewriteUnchangedCondition(t *testing.T) {
	instance := searchInstance("test-namespace")
	r := statusReconciler(t, instance)

	_, validationErr := parseExternalDBSecret(externalDBSecret(map[string]string{}))

	r.reportExternalDBStatus(context.Background(), instance, nil, validationErr)
	afterFirst := storedResourceVersion(t, r, instance)

	r.reportExternalDBStatus(context.Background(), instance, nil, validationErr)
	assert.Equal(t, afterFirst, storedResourceVersion(t, r, instance))

	db, err := parseExternalDBSecret(externalDBSecret(validExternalDBData()))
	assert.NoError(t, err)
	r.reportExternalDBStatus(context.Background(), instance, db, nil)
	assert.NotEqual(t, afterFirst, storedResourceVersion(t, r, instance))
}

func TestReportExternalDBStatusIsSilentWhenNotConfigured(t *testing.T) {
	instance := searchInstance("test-namespace")
	r := statusReconciler(t, instance)
	before := storedResourceVersion(t, r, instance)

	r.reportExternalDBStatus(context.Background(), instance, nil, nil)

	assert.Nil(t, storedCondition(t, r, instance, CONDITION_EXTERNAL_DB))
	assert.Equal(t, before, storedResourceVersion(t, r, instance))
}

// externalDBReconciler builds a reconciler able to run a full Reconcile over the given objects.
func externalDBReconciler(t *testing.T, objs ...runtime.Object) *SearchReconciler {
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
		WithStatusSubresource(&searchv1alpha1.Search{}).WithRuntimeObjects(objs...).Build()
	return &SearchReconciler{Client: cl, DynamicClient: fakeDynClient(), Scheme: s}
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
