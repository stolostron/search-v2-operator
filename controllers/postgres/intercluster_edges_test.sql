-- Copyright Contributors to the Open Cluster Management project
-- Run against an empty test database:
-- psql -X -d <test-db> -f controllers/postgres/intercluster_edges_test.sql
\set ON_ERROR_STOP on
BEGIN;
-- Fail rather than touching an existing Search schema.
CREATE SCHEMA search;
\ir schema.sql
\ir functions_and_triggers.sql

INSERT INTO search.resources (uid, cluster, data) VALUES
  ('old-host', 'hub', '{"kind":"Subscription","namespace":"apps","name":"old"}'),
  ('new-host', 'hub', '{"kind":"Subscription","namespace":"apps","name":"new"}'),
  ('child', 'managed', '{"kind":"Subscription","_hostingSubscription":"apps/old"}');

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

ROLLBACK;
