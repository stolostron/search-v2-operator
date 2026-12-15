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

	// Optional PEM CA bundle. Defaults to the system trust store when absent.
	externalDBCAKey = "ca.crt"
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

	// CACert contains the optional PEM CA bundle.
	CACert string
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

	// The CA is optional, but a key the customer did set must be usable. An
	// explicitly empty or unparseable value is a mistake: silently falling back
	// to the system trust store would quietly weaken verification.
	if caPEM, caSet := externalDBSecretLookup(secret, externalDBCAKey); caSet {
		if _, err := externalDBCertPool(caPEM); err != nil {
			return nil, fmt.Errorf("external database secret %q has an invalid %q: %w",
				secret.GetName(), externalDBCAKey, err)
		}
		config.CACert = caPEM
	}

	return config, nil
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

// externalDBConnConfig builds a verified TLS connection configuration.
// Uses the system trust store when no custom CA is provided.
func externalDBConnConfig(db *ExternalDBConfig) (*pgx.ConnConfig, error) {
	port, err := strconv.Atoi(db.Port)
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("invalid external PostgreSQL port")
	}

	endpoint := url.URL{
		Scheme:   "postgresql",
		Host:     net.JoinHostPort(db.Host, strconv.Itoa(port)),
		RawQuery: "sslmode=verify-full",
	}

	poolConfig, err := pgxpool.ParseConfig(endpoint.String())
	if err != nil {
		return nil, errors.New("could not parse external PostgreSQL connection settings")
	}

	// A nil RootCAs means the system trust store.
	var roots *x509.CertPool
	if db.CACert != "" {
		roots, err = externalDBCertPool(db.CACert)
		if err != nil {
			return nil, fmt.Errorf("invalid external PostgreSQL CA certificate: %w", err)
		}
	}

	connConfig := poolConfig.ConnConfig
	connConfig.Database = db.Database
	connConfig.TLSConfig = &tls.Config{
		ServerName: db.Host,
		RootCAs:    roots,
		MinVersion: tls.VersionTLS12,
	}
	// Defensive: verify-full yields no fallbacks, so nothing may downgrade.
	connConfig.Fallbacks = nil

	return connConfig, nil
}

// externalDBValidationTTL limits reuse of successful validation results.
const externalDBValidationTTL = 10 * time.Minute

// externalDBSecretIdentity identifies a specific Secret revision
// using metadata only, without retaining credentials.
type externalDBSecretIdentity struct {
	namespace       string
	name            string
	uid             types.UID
	resourceVersion string
}

// externalDBValidationCache stores the last successful validation.
// Concurrent cache misses may trigger duplicate connection checks.
type externalDBValidationCache struct {
	mu          sync.Mutex
	identity    externalDBSecretIdentity
	validatedAt time.Time
}

// valid reports whether this exact Secret revision validated successfully
// within the TTL.
func (c *externalDBValidationCache) valid(id externalDBSecretIdentity, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.identity == (externalDBSecretIdentity{}) || c.identity != id {
		return false
	}
	return now.Sub(c.validatedAt) < externalDBValidationTTL
}

// record stores a successful validation.
func (c *externalDBValidationCache) record(id externalDBSecretIdentity, now time.Time) {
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

	c.identity = externalDBSecretIdentity{}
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

	identity := externalDBSecretIdentity{
		namespace:       secret.Namespace,
		name:            secret.Name,
		uid:             secret.UID,
		resourceVersion: secret.ResourceVersion,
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
