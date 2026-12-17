// Copyright Contributors to the Open Cluster Management project
package controllers

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	searchv1alpha1 "github.com/stolostron/search-v2-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Status condition reported on the Search CR for external PostgreSQL.
const (
	CONDITION_EXTERNAL_DB            = "ExternalDatabaseReady"
	reasonExternalDBValidationFailed = "ExternalDatabaseValidationFailed"
)

// Keys of the customer-provided external PostgreSQL Secret referenced by
// Search.spec.externalDBInstance. The Secret is owned by the customer: the
// operator only reads it and never creates, mutates, or takes ownership of it.
const (
	// The endpoint is shared by both roles: search-indexer and search-v2-api
	// connect to the same host, port and database with different credentials.
	// A separate reader endpoint is handled in a later PR.
	externalDBHostKey = "database-host" // Required.
	externalDBPortKey = "database-port" // Optional, defaults to 5432.
	externalDBNameKey = "database-name" // Required.

	// Writer credentials are used by search-indexer. Required.
	externalDBWriterUserKey     = "writer-user"
	externalDBWriterPasswordKey = "writer-password" // #nosec G101 - this is a secret key name, not a password

	// Reader credentials are used by search-v2-api. Required.
	externalDBReaderUserKey     = "reader-user"
	externalDBReaderPasswordKey = "reader-password" // #nosec G101 - this is a secret key name, not a password

	// Optional PostgreSQL sslmode. Defaults to "require".
	externalDBSSLModeKey = "db-ssl-mode"

	// Optional name of a customer-owned ConfigMap in the same namespace.
	externalDBCAConfigMapKey = "ca-configmap"

	// Key holding the PEM CA bundle inside the referenced ConfigMap.
	externalDBCAKey = "ca.crt"
)

// Supported sslmode values. These match the modes accepted by search-indexer
// and search-v2-api, which reject anything else at startup. Modes that permit
// a plaintext connection (disable, allow, prefer) are intentionally excluded.
const (
	externalDBSSLModeRequire    = "require"
	externalDBSSLModeVerifyCA   = "verify-ca"
	externalDBSSLModeVerifyFull = "verify-full"
)

const defaultExternalDBPort = "5432"

// ExternalDBConfig is the validated content of the customer-provided external
// PostgreSQL Secret.
//
// It holds plaintext credentials. Never log this struct or any of its password
// fields, and never format it with %v or %+v; log individual non-credential
// fields such as Host, Port and Database instead.
type ExternalDBConfig struct {
	Host     string
	Port     string
	Database string

	WriterUser     string
	WriterPassword string

	ReaderUser     string
	ReaderPassword string

	SSLMode     string // SSL mode shared by the operator and workloads.
	CAConfigMap string // Optional customer-provided CA ConfigMap.
	CACert      string // Resolved PEM bundle for connection validation.
}

// externalDBSecretLookup reads a key from the Secret, preferring Data and falling
// back to StringData, and reports whether the key is present at all. Values are
// returned verbatim: trimming would silently alter credentials that legitimately
// contain leading or trailing whitespace.
//
// Presence is distinct from emptiness for optional keys: an absent key means
// "use the default", while a key the customer set to an empty value is a mistake
// worth reporting rather than papering over.
func externalDBSecretLookup(secret *corev1.Secret, key string) (string, bool) {
	if v, ok := secret.Data[key]; ok {
		return string(v), true
	}
	v, ok := secret.StringData[key]
	return v, ok
}

// externalDBSecretValue returns the value of a key, or "" when it is absent.
func externalDBSecretValue(secret *corev1.Secret, key string) string {
	v, _ := externalDBSecretLookup(secret, key)
	return v
}

// parseExternalDBSecret validates a customer-provided external PostgreSQL Secret
// and returns its contents. Errors name only the offending Secret keys, never
// their values, so they are safe to surface in logs and CR status.
//
// This performs structural validation only. Use checkExternalPostgresVersion
// to validate connectivity and the server version.
func parseExternalDBSecret(secret *corev1.Secret) (*ExternalDBConfig, error) {
	if secret == nil {
		return nil, fmt.Errorf("external database secret is nil")
	}

	port, portSet := externalDBSecretLookup(secret, externalDBPortKey)

	config := &ExternalDBConfig{
		Host:           externalDBSecretValue(secret, externalDBHostKey),
		Port:           port,
		Database:       externalDBSecretValue(secret, externalDBNameKey),
		WriterUser:     externalDBSecretValue(secret, externalDBWriterUserKey),
		WriterPassword: externalDBSecretValue(secret, externalDBWriterPasswordKey),
		ReaderUser:     externalDBSecretValue(secret, externalDBReaderUserKey),
		ReaderPassword: externalDBSecretValue(secret, externalDBReaderPasswordKey),
	}

	// Report every missing required key at once so the customer can fix the
	// Secret in a single edit.
	var missing []string
	for _, required := range []struct {
		key   string
		value string
	}{
		{externalDBHostKey, config.Host},
		{externalDBNameKey, config.Database},
		{externalDBWriterUserKey, config.WriterUser},
		{externalDBWriterPasswordKey, config.WriterPassword},
		{externalDBReaderUserKey, config.ReaderUser},
		{externalDBReaderPasswordKey, config.ReaderPassword},
	} {
		if required.value == "" {
			missing = append(missing, required.key)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("external database secret %q is missing required key(s): %s",
			secret.GetName(), strings.Join(missing, ", "))
	}

	// Omitting the key is the common case; a key the customer did set must be a
	// usable TCP port, otherwise every connection attempt would fail later with
	// an error far from its cause. An explicitly empty value is a mistake, not a
	// request for the default.
	if !portSet {
		config.Port = defaultExternalDBPort
	} else {
		portNumber, err := strconv.Atoi(config.Port)
		if err != nil || portNumber < 1 || portNumber > 65535 {
			return nil, fmt.Errorf("external database secret %q has an invalid %q: must be a number between 1 and 65535",
				secret.GetName(), externalDBPortKey)
		}
	}

	// Omitting the mode selects the default. A key the customer did set must
	// name a supported mode: silently falling back would quietly change how
	// much the server certificate is trusted.
	mode, modeSet := externalDBSecretLookup(secret, externalDBSSLModeKey)
	config.SSLMode = externalDBSSLModeRequire
	if modeSet {
		switch mode {
		case externalDBSSLModeRequire, externalDBSSLModeVerifyCA, externalDBSSLModeVerifyFull:
			config.SSLMode = mode
		default:
			return nil, fmt.Errorf("external database secret %q has an invalid %q: must be one of %q, %q, or %q",
				secret.GetName(), externalDBSSLModeKey,
				externalDBSSLModeRequire, externalDBSSLModeVerifyCA, externalDBSSLModeVerifyFull)
		}
	}

	// The CA reference is optional, but a key the customer did set must name a
	// ConfigMap. An explicitly empty value is a mistake, not a request for the
	// system trust store.
	if caConfigMap, caSet := externalDBSecretLookup(secret, externalDBCAConfigMapKey); caSet {
		if strings.TrimSpace(caConfigMap) == "" {
			return nil, fmt.Errorf("external database secret %q has an invalid %q: the ConfigMap name is empty",
				secret.GetName(), externalDBCAConfigMapKey)
		}
		config.CAConfigMap = caConfigMap
	}

	return config, nil
}

// externalDBSSLMode returns the configured sslmode, defaulting to require.
// Normalizing here keeps an unset value from reaching the connection settings.
func externalDBSSLMode(db *ExternalDBConfig) string {
	if db == nil || db.SSLMode == "" {
		return externalDBSSLModeRequire
	}
	return db.SSLMode
}

// externalDBVerificationMode returns the guarantees the validation connection
// must meet. pgconn natively treats require with a CA as verify-ca, so the
// operator's preflight check must do the same as the workloads will.
func externalDBVerificationMode(db *ExternalDBConfig) string {
	mode := externalDBSSLMode(db)
	if mode == externalDBSSLModeRequire && db.CACert != "" {
		return externalDBSSLModeVerifyCA
	}
	return mode
}

// externalDBCAFromConfigMap reads and validates the PEM CA bundle from the
// customer-owned ConfigMap. Errors name only the ConfigMap and its key.
func externalDBCAFromConfigMap(cm *corev1.ConfigMap) (string, error) {
	caPEM, ok := cm.Data[externalDBCAKey]
	if !ok {
		if raw, binary := cm.BinaryData[externalDBCAKey]; binary {
			caPEM, ok = string(raw), true
		}
	}
	if !ok {
		return "", fmt.Errorf("external database CA ConfigMap %q is missing required key %q",
			cm.GetName(), externalDBCAKey)
	}
	if _, err := externalDBCertPool(caPEM); err != nil {
		return "", fmt.Errorf("external database CA ConfigMap %q has an invalid %q: %w",
			cm.GetName(), externalDBCAKey, err)
	}
	return caPEM, nil
}

// externalDBCertPool builds a trust store from a PEM CA bundle. Errors describe
// the problem without echoing the certificate content.
func externalDBCertPool(caPEM string) (*x509.CertPool, error) {
	if strings.TrimSpace(caPEM) == "" {
		return nil, errors.New("the CA certificate is empty")
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(caPEM)) {
		return nil, errors.New("no PEM-encoded certificate could be parsed")
	}
	return pool, nil
}

// externalDBConnConfig builds the connection configuration using pgx's
// native TLS settings and an optional custom CA.
func externalDBConnConfig(db *ExternalDBConfig) (*pgx.ConnConfig, error) {
	port, err := strconv.Atoi(db.Port)
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("invalid external PostgreSQL port")
	}

	// Resolve the effective SSL mode because the custom CA is supplied
	// in memory. Ignore any ambient PGSSLROOTCERT setting.
	endpoint := url.URL{
		Scheme: "postgresql",
		Host:   net.JoinHostPort(db.Host, strconv.Itoa(port)),
		RawQuery: url.Values{
			"sslmode":     []string{externalDBVerificationMode(db)},
			"sslrootcert": []string{""},
		}.Encode(),
	}

	poolConfig, err := pgxpool.ParseConfig(endpoint.String())
	if err != nil {
		return nil, errors.New("could not parse external PostgreSQL connection settings")
	}

	connConfig := poolConfig.ConnConfig
	connConfig.Database = db.Database

	// Reject connections without TLS, including Unix sockets.
	if connConfig.TLSConfig == nil {
		return nil, errors.New("external PostgreSQL host does not accept a TLS connection")
	}
	connConfig.TLSConfig.MinVersion = tls.VersionTLS12

	// pgx's verify-ca callback reads RootCAs at verification time,
	// allowing the custom CA to be injected after parsing.
	if db.CACert != "" {
		roots, err := externalDBCertPool(db.CACert)
		if err != nil {
			return nil, fmt.Errorf("invalid external PostgreSQL CA certificate: %w", err)
		}
		connConfig.TLSConfig.RootCAs = roots
	}

	// Prevent fallback to an unencrypted connection.
	connConfig.Fallbacks = nil

	return connConfig, nil
}

// externalDBValidationTTL limits reuse of successful validation results.
const externalDBValidationTTL = 10 * time.Minute

// externalDBValidationIdentity identifies what a validation ran against: the
// Secret revision and, when one is referenced, the CA ConfigMap revision.
// Metadata only, so no credentials are retained.
type externalDBValidationIdentity struct {
	namespace         string
	name              string
	uid               types.UID
	resourceVersion   string
	caUID             types.UID
	caResourceVersion string
}

// externalDBValidationCache stores the last successful validation.
// Concurrent cache misses may trigger duplicate connection checks.
type externalDBValidationCache struct {
	mu          sync.Mutex
	identity    externalDBValidationIdentity
	validatedAt time.Time
}

// valid reports whether these exact inputs validated successfully within the
// TTL.
func (c *externalDBValidationCache) valid(id externalDBValidationIdentity, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.identity == (externalDBValidationIdentity{}) || c.identity != id {
		return false
	}
	return now.Sub(c.validatedAt) < externalDBValidationTTL
}

// record stores a successful validation.
func (c *externalDBValidationCache) record(id externalDBValidationIdentity, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.identity = id
	c.validatedAt = now
}

// clear forgets any cached result, forcing the next reconcile to revalidate.
// Fields are reset individually because the mutex must not be overwritten.
func (c *externalDBValidationCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.identity = externalDBValidationIdentity{}
	c.validatedAt = time.Time{}
}

const minimumExternalPostgresVersion = 160000

func (r *SearchReconciler) validateExternalPostgres(
	ctx context.Context, instance *searchv1alpha1.Search,
) (*ExternalDBConfig, error) {
	secretName := instance.Spec.ExternalDBInstance
	if secretName == "" {
		r.externalDBCache.clear()
		return nil, nil
	}

	// Never fall back to the cached client for external DB Secrets.
	if r.APIReader == nil {
		r.externalDBCache.clear()
		return nil, fmt.Errorf(
			"cannot read the external PostgreSQL Secret: no uncached reader is configured")
	}

	key := types.NamespacedName{
		Namespace: instance.Namespace,
		Name:      secretName,
	}
	secret := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, key, secret); err != nil {
		r.externalDBCache.clear()
		return nil, fmt.Errorf("get external PostgreSQL Secret %s: %w", key, err)
	}

	// Deployments need the parsed config even on a cache hit.
	db, err := parseExternalDBSecret(secret)
	if err != nil {
		r.externalDBCache.clear()
		return nil, err
	}

	identity := externalDBValidationIdentity{
		namespace:       secret.Namespace,
		name:            secret.Name,
		uid:             secret.UID,
		resourceVersion: secret.ResourceVersion,
	}

	// Resolve the customer-owned CA before the cache check so a missing or
	// unusable ConfigMap is reported on every reconcile, not only on a miss.
	if db.CAConfigMap != "" {
		caKey := types.NamespacedName{
			Namespace: instance.Namespace,
			Name:      db.CAConfigMap,
		}
		caConfigMap := &corev1.ConfigMap{}
		if err := r.APIReader.Get(ctx, caKey, caConfigMap); err != nil {
			r.externalDBCache.clear()
			return nil, fmt.Errorf("get external PostgreSQL CA ConfigMap %s: %w", caKey, err)
		}
		caPEM, caErr := externalDBCAFromConfigMap(caConfigMap)
		if caErr != nil {
			r.externalDBCache.clear()
			return nil, caErr
		}
		db.CACert = caPEM

		// The Secret's revision does not change when the bundle rotates.
		identity.caUID = caConfigMap.UID
		identity.caResourceVersion = caConfigMap.ResourceVersion
	}

	if r.externalDBCache.valid(identity, time.Now()) {
		return db, nil
	}

	if err := r.checkExternalDBConnection(ctx, db); err != nil {
		r.externalDBCache.clear()
		return nil, err
	}

	r.externalDBCache.record(identity, time.Now())
	return db, nil
}

// checkExternalPostgresVersion checks the server version as the writer and verifies that the reader can connect.
func checkExternalPostgresVersion(ctx context.Context, db *ExternalDBConfig) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	connConfig, err := externalDBConnConfig(db)
	if err != nil {
		return err
	}
	connConfig.User = db.WriterUser
	connConfig.Password = db.WriterPassword

	conn, err := pgx.ConnectConfig(ctx, connConfig)
	if err != nil {
		return errors.New("could not connect to external PostgreSQL with writer credentials")
	}
	defer func() {
		closeCtx, cancelClose := context.WithTimeout(context.Background(), time.Second)
		defer cancelClose()
		_ = conn.Close(closeCtx)
	}()

	var version int
	if err := conn.QueryRow(ctx, "SELECT current_setting('server_version_num')::integer").
		Scan(&version); err != nil {
		return errors.New("could not read external PostgreSQL server version")
	}

	if err := validateExternalPostgresVersion(version); err != nil {
		return err
	}

	readerConfig := connConfig.Copy()
	readerConfig.User = db.ReaderUser
	readerConfig.Password = db.ReaderPassword

	readerConn, err := pgx.ConnectConfig(ctx, readerConfig)
	if err != nil {
		return errors.New("could not connect to external PostgreSQL with reader credentials")
	}

	closeCtx, cancelClose := context.WithTimeout(context.Background(), time.Second)
	defer cancelClose()
	_ = readerConn.Close(closeCtx)

	return nil
}

func validateExternalPostgresVersion(version int) error {
	if version < minimumExternalPostgresVersion {
		return fmt.Errorf(
			"external PostgreSQL must be version 16 or later (server_version_num: %d)",
			version,
		)
	}
	return nil
}

// reportExternalDBStatus reports external PostgreSQL validation results on the Search CR.
func (r *SearchReconciler) reportExternalDBStatus(ctx context.Context, instance *searchv1alpha1.Search,
	db *ExternalDBConfig, validationErr error) error {
	// Leave the original object untouched if the write fails: later reconcilers
	// may also update Search status during this pass.
	updated := instance.DeepCopy()
	var changed bool
	switch {
	case validationErr != nil:
		changed = meta.SetStatusCondition(&updated.Status.Conditions, metav1.Condition{
			Type:    CONDITION_EXTERNAL_DB,
			Status:  metav1.ConditionFalse,
			Reason:  reasonExternalDBValidationFailed,
			Message: "Failed to validate external PostgreSQL. " + validationErr.Error(),
		})
	case db != nil:
		changed = meta.SetStatusCondition(&updated.Status.Conditions, metav1.Condition{
			Type:    CONDITION_EXTERNAL_DB,
			Status:  metav1.ConditionTrue,
			Reason:  "None",
			Message: "External PostgreSQL validation succeeded.",
		})
	default:
		changed = meta.RemoveStatusCondition(&updated.Status.Conditions, CONDITION_EXTERNAL_DB)
	}
	if !changed {
		return nil
	}
	if err := r.commitSearchCRInstanceState(ctx, updated); err != nil {
		return fmt.Errorf("write %s condition: %w", CONDITION_EXTERNAL_DB, err)
	}
	*instance = *updated
	return nil
}
