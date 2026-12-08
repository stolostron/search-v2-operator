// Copyright Contributors to the Open Cluster Management project
package controllers

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/stolostron/search-v2-operator/controllers/postgres"

	searchv1alpha1 "github.com/stolostron/search-v2-operator/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPostgresConfigmapRejectsInvalidWorkMem(t *testing.T) {
	// WORK_MEM containing shell/SQL metacharacters must not be embedded in postgresql-start.sh.
	malicious := `64MB'"; touch /tmp/pwned #`
	search := &searchv1alpha1.Search{
		TypeMeta:   metav1.TypeMeta{Kind: "Search"},
		ObjectMeta: metav1.ObjectMeta{Name: "search-v2-operator", Namespace: "test-namespace"},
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

	configMap := r.PostgresConfigmap(search, PostgresTLSConfig{})
	startScript := configMap.Data["postgresql-start.sh"]

	assert.NotContains(t, startScript, "touch /tmp/pwned",
		"untrusted WORK_MEM payload must not reach postgresql-start.sh")
	assert.Contains(t, startScript, "ALTER ROLE searchuser set work_mem='"+default_WORK_MEM+"'",
		"invalid WORK_MEM should fall back to the default")

	// Valid values are still accepted.
	for _, valid := range []string{"64MB", "4096kB", "1GB", "65536"} {
		assert.True(t, workMemPattern.MatchString(valid), "expected %q to be accepted", valid)
	}
}

func TestPostgresConfigmapWithStatementTimeout(t *testing.T) {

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

	configMap := r.PostgresConfigmap(search, PostgresTLSConfig{
		SSLMinProtocolVersion: "TLSv1.2",
		SSLCiphers:            "HIGH:!aNULL",
	})

	// Verify that statement_timeout is included in postgresql.conf
	postgresConf := configMap.Data["postgresql.conf"]
	assert.Contains(t, postgresConf, "statement_timeout = '60000")

	// Verify other expected settings are still present
	expectedSettings := []string{
		"ssl = 'on'",
		"ssl_cert_file = '/sslcert/tls.crt'",
		"ssl_key_file = '/sslcert/tls.key'",
		"max_parallel_workers_per_gather = '8'",
		"maintenance_work_mem = '256MB'",
		"autovacuum_work_mem = '256MB'",
		"autovacuum_vacuum_scale_factor = '0.05'",
		"autovacuum_vacuum_threshold = '1000'",
		"autovacuum_analyze_scale_factor = '0.02'",
	}

	for _, setting := range expectedSettings {
		assert.Contains(t, postgresConf, setting)
	}
}

func TestUpdatePostgresConfigmapNewInstallation(t *testing.T) {
	// Test case: New installation - no existing custom config
	existing := &corev1.ConfigMap{
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'",
			"custom-postgresql.conf": "",
		},
	}

	new := &corev1.ConfigMap{
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'",
			"custom-postgresql.conf": "# Customizations appended to postgresql.conf.\n",
		},
	}

	UpdatePostgresConfigmap(existing, new)

	// Should use the new postgresql.conf with statement_timeout
	expectedConf := "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'"
	assert.Equal(t, expectedConf, new.Data["postgresql.conf"])
}

func TestUpdatePostgresConfigmapMigrationNeeded(t *testing.T) {
	// Test case: Migration needed - existing config has custom changes but no custom-postgresql.conf
	existing := &corev1.ConfigMap{
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\ncustom_setting = 'custom_value'",
			"custom-postgresql.conf": "",
		},
	}

	new := &corev1.ConfigMap{
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'",
			"custom-postgresql.conf": "# Customizations appended to postgresql.conf.\n",
		},
	}

	UpdatePostgresConfigmap(existing, new)

	// Should migrate custom setting to custom-postgresql.conf
	expectedCustomConf := "# Customizations appended to postgresql.conf\ncustom_setting = 'custom_value'"
	assert.Equal(t, expectedCustomConf, new.Data["custom-postgresql.conf"])

	// postgresql.conf should remain as the new default
	expectedConf := "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'"
	assert.Equal(t, expectedConf, new.Data["postgresql.conf"])
}

func TestUpdatePostgresConfigmapExistingCustomConfig(t *testing.T) {
	// Test case: Existing installation with custom-postgresql.conf
	existing := &corev1.ConfigMap{
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'",
			"custom-postgresql.conf": "# My custom settings\nmax_connections = 200",
		},
	}

	new := &corev1.ConfigMap{
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'",
			"custom-postgresql.conf": "# Customizations appended to postgresql.conf.\n",
		},
	}

	UpdatePostgresConfigmap(existing, new)

	// Should preserve existing custom config
	expectedCustomConf := "# My custom settings\nmax_connections = 200"
	assert.Equal(t, expectedCustomConf, new.Data["custom-postgresql.conf"])

	// Should merge custom config with new postgresql.conf
	expectedConf := "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'\n# My custom settings\nmax_connections = 200"
	assert.Equal(t, expectedConf, new.Data["postgresql.conf"])
}

func TestUpdatePostgresConfigmapCustomConfigAlreadyMerged(t *testing.T) {
	// Test case: Custom config already included in postgresql.conf
	customConfig := "# My custom settings\nmax_connections = 200"
	existing := &corev1.ConfigMap{
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\n" + customConfig,
			"custom-postgresql.conf": customConfig,
		},
	}

	new := &corev1.ConfigMap{
		Data: map[string]string{
			"postgresql.conf":        "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'",
			"custom-postgresql.conf": "# Customizations appended to postgresql.conf.\n",
		},
	}

	UpdatePostgresConfigmap(existing, new)

	// Should preserve existing custom config
	assert.Equal(t, customConfig, new.Data["custom-postgresql.conf"])

	// Should merge custom config with new postgresql.conf
	expectedConf := "ssl = 'on'\nssl_cert_file = '/sslcert/tls.crt'\nstatement_timeout = '60000'\n" + customConfig
	assert.Equal(t, expectedConf, new.Data["postgresql.conf"])
}

func TestPostgresConfigmapHash(t *testing.T) {
	data := map[string]string{
		"pregresql.conf":      "adsf =ghjk",
		"postgresql.conf":     "thing = on",
		"postpostgresql.conf": "qwer=tyui",
	}
	hash := sha256.Sum256([]byte(data["postgresql.conf"]))
	expectedHash := fmt.Sprintf("%x", hash[:8])

	returnedHash := postgresConfigHash(data)

	assert.Equal(t, expectedHash, returnedHash)
}

func TestPostgresConfigmapPublishesSQLAndScriptFiles(t *testing.T) {
	r := &SearchReconciler{Scheme: testScheme()}
	instance := &searchv1alpha1.Search{
		ObjectMeta: metav1.ObjectMeta{
			Name:      OperatorName,
			Namespace: "test-namespace",
		},
	}

	cm := r.PostgresConfigmap(instance, PostgresTLSConfig{})

	assert.Equal(t, postgres.SchemaSQL, cm.Data["schema.sql"])
	assert.Equal(t, postgres.FunctionsAndTriggersSQL, cm.Data["postgresql.sql"])
	assert.Equal(t, postgresPreStartScript, cm.Data["postgresql-pre-start.sh"])

	assert.Contains(t, cm.Data["schema.sql"], "CREATE SCHEMA IF NOT EXISTS search")
	assert.Contains(t, cm.Data["schema.sql"], "CREATE TABLE IF NOT EXISTS search.resources")
	assert.Contains(t, cm.Data["schema.sql"], "CREATE TABLE IF NOT EXISTS search.edges")

	assert.Contains(t, cm.Data["postgresql.sql"], "CREATE OR REPLACE FUNCTION search.intercluster_edges()")
	assert.Contains(t, cm.Data["postgresql.sql"], "CREATE OR REPLACE FUNCTION search.notify_resources_change()")

	assert.Contains(t, cm.Data["postgresql-pre-start.sh"], "#!/bin/bash")
	assert.Contains(t, cm.Data["postgresql-pre-start.sh"], "PG_VERSION mismatch")

	startScript := cm.Data["postgresql-start.sh"]
	assert.NotContains(t, startScript, "__WORK_MEM__")
	assert.Contains(t, startScript, "ALTER ROLE searchuser set work_mem='"+default_WORK_MEM+"'")
}

func TestPostgresConfigmapStartScriptOrder(t *testing.T) {
	r := &SearchReconciler{Scheme: testScheme()}
	instance := &searchv1alpha1.Search{
		ObjectMeta: metav1.ObjectMeta{
			Name:      OperatorName,
			Namespace: "test-namespace",
		},
	}

	startScript := r.PostgresConfigmap(instance, PostgresTLSConfig{}).Data["postgresql-start.sh"]

	steps := []string{
		"psql -d search -U searchuser -f /opt/app-root/src/postgresql-start/schema.sql",
		"psql -d search -U searchuser -f /opt/app-root/src/postgresql-start/postgresql.sql",
		"ALTER ROLE searchuser set work_mem=",
		"CREATE ROLE search_api_ro WITH LOGIN PASSWORD",
		"GRANT USAGE ON SCHEMA search TO search_api_ro, search_mcp_ro;",
	}

	previous := -1
	for _, step := range steps {
		at := strings.Index(startScript, step)
		if !assert.Greater(t, at, previous, "out of order or missing: %s", step) {
			return
		}
		previous = at
	}

	assert.NotContains(t, startScript, "--single-transaction")
	assert.NotContains(t, startScript, "ON_ERROR_STOP")

	assert.Contains(t, startScript, "psql -d search -U postgres")
	assert.Contains(t, startScript, `-v "READONLY_API_PASSWORD=$READONLY_API_PASSWORD"`)
	assert.Contains(t, startScript, `-v "READONLY_MCP_PASSWORD=$READONLY_MCP_PASSWORD"`)
	assert.Contains(t, startScript, "ALTER DEFAULT PRIVILEGES IN SCHEMA search GRANT SELECT ON TABLES TO search_api_ro, search_mcp_ro;")
}
