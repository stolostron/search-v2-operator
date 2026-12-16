# External PostgreSQL for Search

> **Support status:** External PostgreSQL is not supported in Development Preview. This guide describes the upstream operator implementation from [PR #963](https://github.com/stolostron/search-v2-operator/pull/963) and [PR #967](https://github.com/stolostron/search-v2-operator/pull/967); it does not imply support in a product release.

Set `spec.externalDBInstance` on the hub's `Search` resource to point the Search Indexer and Search API at an external PostgreSQL database. Both components use the same host, port, and database, but the Indexer uses a writer account and the API uses a reader account. If the field is unset, Search uses its internal PostgreSQL instance.

## Prerequisites

- Provision PostgreSQL 16 or later and create the target database. Make sure the Search operator, Indexer, and API on the hub can resolve and reach the database endpoint.
- Provision two PostgreSQL login roles. The Indexer needs read/write access to Search data; the API needs read-only access. Prepare the Search schema and role grants separately. The operator checks that both accounts can connect, but does not verify their permissions on the Search schema.
- Configure the server for TLS 1.2 or later. The operator verifies the server certificate chain and checks that the certificate matches `database-host`. For a private CA, provide its PEM bundle in `ca.crt`; otherwise the operator uses its system trust store. This check does not configure TLS verification in the Indexer or API pods. Workload TLS verification is tracked separately in [ACM-53062](https://redhat.atlassian.net/browse/ACM-53062).

## Configure Search

1. Create an `Opaque` Secret in the same namespace as the `Search` resource. The operator reads the Secret but does not create, modify, or own it.

   | Key | Required | Value |
   | --- | --- | --- |
   | `database-host` | Yes | PostgreSQL hostname, without a scheme or port. |
   | `database-name` | Yes | Target database name. |
   | `writer-user` | Yes | Indexer login role. |
   | `writer-password` | Yes | Password for the Indexer role. |
   | `reader-user` | Yes | Search API login role. |
   | `reader-password` | Yes | Password for the Search API role. |
   | `database-port` | No | Defaults to `5432` if omitted. If set, use an integer from `1` to `65535`; an empty value is invalid. |
   | `ca.crt` | No | PEM-encoded CA bundle for the operator's TLS validation. Omit it to use system trust. An empty bundle or one with no parseable certificates is invalid. |

   Required values must not be empty. Passwords are used as provided, including leading and trailing whitespace.

   The following example uses the default port and system trust. Replace `open-cluster-management` with the namespace of your `Search` resource if different. Supply the real passwords through your secret management process; do not commit a filled-in manifest.

   ```yaml
   apiVersion: v1
   kind: Secret
   metadata:
     name: search-external-postgres
     namespace: open-cluster-management
   type: Opaque
   stringData:
     database-host: pg.example.com
     database-name: searchdb
     writer-user: search_writer
     writer-password: "<writer password>"
     reader-user: search_reader
     reader-password: "<reader password>"
   ```

2. After creating the Secret, patch the existing `Search` resource. Use the same namespace as the Secret:

   ```sh
   oc -n open-cluster-management patch search search-v2-operator --type=merge \
     -p '{"spec":{"externalDBInstance":"search-external-postgres"}}'
   ```

## Verify the switch

Inspect the external database condition:

```sh
oc -n open-cluster-management get search search-v2-operator \
  -o jsonpath='{.status.conditions[?(@.type=="ExternalDatabaseReady")]}{"\n"}'
```

- **`ExternalDatabaseReady=True`:** The operator connected over verified TLS with both accounts and confirmed PostgreSQL 16 or later. It then configures the `search-indexer` and `search-api` deployments with the external connection settings. The condition reports database validation, not workload health.
- **`ExternalDatabaseReady=False`** with reason `ExternalDatabaseValidationFailed`: Read the condition message. Check the Secret name and namespace, required keys, database version, network access, certificate trust and hostname, and both logins. The operator skips creating or updating the Indexer and API deployments on that pass. Existing deployments keep their previous configuration; there is no automatic fallback to the internal database.

After validation succeeds, check both deployment rollouts and run a Search query for a known resource:

```sh
oc -n open-cluster-management rollout status deployment/search-indexer
oc -n open-cluster-management rollout status deployment/search-api
```

The operator revalidates when the referenced Secret changes. For an unchanged Secret revision, it can reuse a successful connection check for up to 10 minutes during reconciliation. This is not a periodic health probe. Secret revalidation does not automatically restart running pods to pick up rotated credentials.

## Return to internal PostgreSQL

Clear `spec.externalDBInstance` to explicitly switch the Indexer and API back to the internal database:

```sh
oc -n open-cluster-management patch search search-v2-operator --type=merge \
  -p '{"spec":{"externalDBInstance":null}}'
```

The operator removes the `ExternalDatabaseReady` condition on reconciliation. The internal PostgreSQL deployment remains in place while external PostgreSQL is configured. Switching the endpoint in either direction does not migrate or synchronize data between the databases.
