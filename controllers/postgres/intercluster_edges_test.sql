-- Copyright Contributors to the Open Cluster Management project
-- Run against a disposable database with no existing Search schema:
-- psql -X -d <test-db> -f controllers/postgres/intercluster_edges_test.sql
\set ON_ERROR_STOP on
BEGIN;
-- Fail rather than touching an existing Search schema.
DO $$
BEGIN
  IF to_regnamespace('search') IS NOT NULL THEN
    RAISE EXCEPTION 'Run this test in a disposable database without a Search schema';
  END IF;
END;
$$;
\ir schema.sql

-- Verify the keys used by indexer upserts and the indexes created at startup.
DO $$
DECLARE
  missing_indexes text;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'search.resources'::regclass
                 AND contype = 'p' AND pg_get_constraintdef(oid) = 'PRIMARY KEY (uid)') THEN
    RAISE EXCEPTION 'Missing resources primary key on uid';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'search.edges'::regclass
                 AND contype = 'p' AND pg_get_constraintdef(oid) = 'PRIMARY KEY (sourceid, destid, edgetype)') THEN
    RAISE EXCEPTION 'Missing edges primary key on sourceid, destid, edgetype';
  END IF;
  SELECT string_agg(expected.name, ', ' ORDER BY expected.name) INTO missing_indexes
  FROM (VALUES ('resources', 'data_kind_idx'), ('resources', 'data_namespace_idx'),
               ('resources', 'data_name_idx'), ('resources', 'data_cluster_idx'),
               ('resources', 'data_composite_idx'), ('resources', 'data_hubcluster_idx'),
               ('edges', 'edges_sourceid_idx'), ('edges', 'edges_destid_idx'),
               ('edges', 'edges_cluster_idx')) AS expected(tbl, name)
  WHERE NOT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = 'search'
                    AND tablename = expected.tbl AND indexname = expected.name);
  IF missing_indexes IS NOT NULL THEN
    RAISE EXCEPTION 'Missing Search indexes: %', missing_indexes;
  END IF;
END;
$$;

\ir functions_and_triggers.sql

INSERT INTO search.resources (uid, cluster, data) VALUES
  ('old-host', 'hub', '{"kind":"Subscription","apigroup":"apps.open-cluster-management.io","namespace":"apps","name":"old"}'),
  ('new-host', 'hub', '{"kind":"Subscription","apigroup":"apps.open-cluster-management.io","namespace":"apps","name":"new"}'),
  ('olm-host', 'hub', '{"kind":"Subscription","apigroup":"operators.coreos.com","namespace":"apps","name":"new"}'),
  ('child', 'managed', '{"kind":"Subscription","apigroup":"apps.open-cluster-management.io","_hostingSubscription":"apps/old"}'),
  ('olm-child', 'managed', '{"kind":"Subscription","apigroup":"operators.coreos.com","_hostingSubscription":"apps/later"}'),
  ('later-host', 'hub', '{"kind":"Subscription","apigroup":"apps.open-cluster-management.io","namespace":"apps","name":"later"}');

-- The trigger creates child -> old-host. Seed an incoming stale edge as well
-- to exercise destination matching, plus unrelated edge types in both directions.
INSERT INTO search.edges (sourceid, destid, edgetype) VALUES
  ('old-host', 'child', 'interCluster'),
  ('child', 'old-host', 'owner'),
  ('old-host', 'child', 'owner');

UPDATE search.resources
SET data = jsonb_set(data, '{_hostingSubscription}', '"apps/new"')
WHERE uid = 'child';

DO $$
BEGIN
  IF (SELECT count(*) FROM search.edges WHERE edgetype = 'owner') <> 2 THEN
    RAISE EXCEPTION 'Changing the hosting Subscription removed non-interCluster edges';
  END IF;
  IF EXISTS (SELECT 1 FROM search.edges WHERE edgetype = 'interCluster'
             AND (sourceid = 'old-host' OR destid = 'old-host')) THEN
    RAISE EXCEPTION 'Stale interCluster edges were not removed in both directions';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM search.edges WHERE edgetype = 'interCluster'
                 AND sourceid = 'child' AND destid = 'new-host') THEN
    RAISE EXCEPTION 'The replacement interCluster edge was not created';
  END IF;
END;
$$;

INSERT INTO search.edges (sourceid, destid, edgetype)
VALUES ('new-host', 'child', 'interCluster');

UPDATE search.resources
SET data = data || '{"name":"renamed"}'::jsonb
WHERE uid = 'child';

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM search.edges WHERE edgetype = 'interCluster'
                 AND sourceid = 'new-host' AND destid = 'child') THEN
    RAISE EXCEPTION 'An unrelated update triggered interCluster edge cleanup';
  END IF;
END;
$$;

-- Verify neither lookup can select an OLM Subscription, and the upsert
-- trigger ignores an OLM Subscription even if its hosting reference changes.
UPDATE search.resources
SET data = jsonb_set(data, '{_hostingSubscription}', '"apps/new"')
WHERE uid = 'olm-child';

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM search.edges WHERE edgetype = 'interCluster'
             AND (sourceid IN ('olm-host', 'olm-child') OR destid IN ('olm-host', 'olm-child'))) THEN
    RAISE EXCEPTION 'An interCluster edge was created for an OLM Subscription';
  END IF;
END;
$$;

-- Isolate the trigger from indexer cleanup: deleting an OLM Subscription
-- must not invoke the ACM trigger and remove its outgoing edge.
INSERT INTO search.edges (sourceid, destid, edgetype) VALUES ('olm-child', 'child', 'owner');
DELETE FROM search.resources WHERE uid = 'olm-child';

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM search.edges WHERE sourceid = 'olm-child'
                 AND destid = 'child' AND edgetype = 'owner') THEN
    RAISE EXCEPTION 'Deleting an OLM Subscription invoked ACM edge cleanup';
  END IF;
END;
$$;

COMMIT;

-- NOTIFY is delivered only on commit. Listen after the edge tests so psql
-- prints only the notifications for this fixture. CI checks its output.
LISTEN search_resources_notify;
BEGIN;
INSERT INTO search.resources (uid, cluster, data)
VALUES ('notification-fixture', 'hub', '{"kind":"ConfigMap","name":"before"}');
UPDATE search.resources SET data = jsonb_set(data, '{name}', '"after"')
WHERE uid = 'notification-fixture';
DELETE FROM search.resources WHERE uid = 'notification-fixture';
COMMIT;
UNLISTEN search_resources_notify;

DROP SCHEMA search CASCADE;
