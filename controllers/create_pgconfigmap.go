// Copyright Contributors to the Open Cluster Management project
package controllers

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"strings"

	searchv1alpha1 "github.com/stolostron/search-v2-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

//go:embed postgres/schema.sql
var postgresSchemaSQL string

//go:embed postgres/functions_and_triggers.sql
var postgresFunctionsAndTriggersSQL string

//go:embed postgres/postgresql-pre-start.sh
var postgresPreStartScript string

//go:embed postgres/postgresql-start.sh
var postgresStartScript string

// PostgresConfigmap returns a configmap object for the search postgres controller for the operator.
func (r *SearchReconciler) PostgresConfigmap(instance *searchv1alpha1.Search, pgTLS PostgresTLSConfig) *corev1.ConfigMap {
	ns := instance.GetNamespace()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				backupLabel: "",
			},
			Name:      postgresConfigmapName,
			Namespace: ns,
		},
	}

	work_mem := r.GetDBConfigFromSearchCR(context.TODO(), instance, "WORK_MEM")
	data := map[string]string{}
	data["custom-postgresql.conf"] = `# Customizations appended to postgresql.conf.
`

	// Default PostgreSQL settings tuned for our Search workload.
	//
	// - SSL
	//   Enable and configure SSL.
	// - max_parallel_workers_per_gather = 8
	//   Increased to improve query parallelism. Postgres default is 2
	// - maintenance_work_mem = 256MB
	//   Increased to improve VACUUM/CREATE INDEX throughput. Postgres default is 64MB
	// - autovacuum_work_mem = 256MB
	//   Explicitly pinned to avoid future increases in per-autovacuum-worker memory usage. Postgres default is -1 which
	//   means use maintenance_work_mem
	// - autovacuum_vacuum_scale_factor = 0.05
	//   Aggressive autovacuum/analyze for high-churn tables to reduce dead tuples. Postgres default is 0.2
	// - autovacuum_vacuum_threshold = 1000
	//   Aggressive autovacuum/analyze for high-churn tables to reduce dead tuples. Postgres default is 50
	// - autovacuum_analyze_scale_factor = 0.02
	//   More aggressive autovacuum/analyze for high-churn tables to reduce dead tuples. Postgres default is 0.1
	// - statement_timeout = 60000
	//   Safety default for long-running statements. Postgres default is 0
	// - logging_collector = false
	//   Disable logging collector, directs output to stderr or pod's logs. Makes it easier for must-gather to collect
	//   logs and prevents the log files from filling up the PVC. Postgres default is true
	data["postgresql.conf"] = fmt.Sprintf(`ssl = 'on'
ssl_cert_file = '/sslcert/tls.crt'
ssl_key_file = '/sslcert/tls.key'
ssl_min_protocol_version = '%s'
ssl_ciphers = '%s'
max_parallel_workers_per_gather = '8'
maintenance_work_mem = '256MB'
autovacuum_work_mem = '256MB'
autovacuum_vacuum_scale_factor = '0.05'
autovacuum_vacuum_threshold = '1000'
autovacuum_analyze_scale_factor = '0.02'
statement_timeout = '60000'
logging_collector = 'false'`, pgTLS.SSLMinProtocolVersion, pgTLS.SSLCiphers)

	// Publish initialization SQL and startup scripts in the ConfigMap.
	data["postgresql-pre-start.sh"] = postgresPreStartScript
	data["schema.sql"] = postgresSchemaSQL
	data["postgresql.sql"] = postgresFunctionsAndTriggersSQL

	// Render the startup script with the configured work_mem.
	data["postgresql-start.sh"] = strings.ReplaceAll(postgresStartScript, "__WORK_MEM__", work_mem)

	cm.Data = data
	log.V(2).Info("Postgres configmap data populated")

	err := controllerutil.SetControllerReference(instance, cm, r.Scheme)
	if err != nil {
		log.V(2).Info("Could not set control for search-postgres configmap")
	}
	return cm
}

func UpdatePostgresConfigmap(existing, new *corev1.ConfigMap) {
	currentPostgresConfig := existing.Data["postgresql.conf"]
	customPostgresConfig := existing.Data["custom-postgresql.conf"]
	defaultPostgresConfig := new.Data["postgresql.conf"]

	// Check if migration is needed custom-postgres.conf was added in ACM 2.15.
	if customPostgresConfig == "" && currentPostgresConfig != defaultPostgresConfig {
		newCustomPostgresConfig := "# Customizations appended to postgresql.conf"
		for _, line := range strings.Split(currentPostgresConfig, "\n") {
			if !strings.Contains(defaultPostgresConfig, line) {
				newCustomPostgresConfig += "\n" + line
			}
		}
		new.Data["custom-postgresql.conf"] = newCustomPostgresConfig
		log.Info("Migrated ConfigMap search-postgres. Moved custom changes to custom-postgresql.conf")
	} else {
		// Merge custom-postgresql.conf into postgresql.conf
		if !strings.Contains(defaultPostgresConfig, customPostgresConfig) {
			new.Data["postgresql.conf"] = defaultPostgresConfig + "\n" + customPostgresConfig
		}
		// Preserve user-defined data in [custom-postgresql.conf]
		if customPostgresConfig != "" {
			new.Data["custom-postgresql.conf"] = customPostgresConfig
		}
	}
}

// postgresConfigHash returns a short hex hash of postgresql.conf for use as a pod annotation.
// custom-postgresql.conf is already merged into postgresql.conf by UpdatePostgresConfigmap,
// and startup scripts don't require a pod restart, so only this key is hashed.
func postgresConfigHash(data map[string]string) string {
	sum := sha256.Sum256([]byte(data["postgresql.conf"]))
	return fmt.Sprintf("%x", sum[:8])
}
