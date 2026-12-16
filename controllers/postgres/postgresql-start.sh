# Copyright Contributors to the Open Cluster Management project

# Initialize the schema before creating functions and triggers.
# Preserve autocommit and stop on schema initialization errors.
psql -d search -U searchuser -v ON_ERROR_STOP=1 -f /opt/app-root/src/postgresql-start/schema.sql
psql -d search -U searchuser -f /opt/app-root/src/postgresql-start/postgresql.sql

# Configure work_mem using the environment variable.
psql -d search -U searchuser -c "ALTER ROLE searchuser set work_mem='$WORK_MEM'"

# Provision read-only roles for search-v2-api and search-mcp-server.
# Passwords are supplied via environment variables from the readonly Secrets.
# Run as postgres because CREATE ROLE requires elevated privileges.
# Use psql meta-commands because variable substitution is not supported
# inside PL/pgSQL DO blocks.
psql -d search -U postgres \
  -v "READONLY_API_PASSWORD=$READONLY_API_PASSWORD" \
  -v "READONLY_MCP_PASSWORD=$READONLY_MCP_PASSWORD" << 'EOSQL'
SELECT NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'search_api_ro') AS create_api_role \gset
\if :create_api_role
  CREATE ROLE search_api_ro WITH LOGIN PASSWORD :'READONLY_API_PASSWORD';
\else
  ALTER ROLE search_api_ro WITH PASSWORD :'READONLY_API_PASSWORD';
\endif
SELECT NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'search_mcp_ro') AS create_mcp_role \gset
\if :create_mcp_role
  CREATE ROLE search_mcp_ro WITH LOGIN PASSWORD :'READONLY_MCP_PASSWORD';
\else
  ALTER ROLE search_mcp_ro WITH PASSWORD :'READONLY_MCP_PASSWORD';
\endif
GRANT USAGE ON SCHEMA search TO search_api_ro, search_mcp_ro;
GRANT SELECT ON search.resources TO search_api_ro, search_mcp_ro;
DO $$
BEGIN
  IF EXISTS (
    SELECT FROM information_schema.tables
    WHERE table_schema = 'search' AND table_name = 'edges'
  ) THEN
    EXECUTE 'GRANT SELECT ON search.edges TO search_api_ro, search_mcp_ro';
  END IF;
END $$;
ALTER DEFAULT PRIVILEGES IN SCHEMA search GRANT SELECT ON TABLES TO search_api_ro, search_mcp_ro;
EOSQL
