-- Copyright Contributors to the Open Cluster Management project
--
-- Schema, tables and indexes for the Search database.
-- Keep in sync with search-indexer's InitializeTables(),
-- which recreates missing schema objects at startup.
CREATE SCHEMA IF NOT EXISTS search;
CREATE TABLE IF NOT EXISTS search.resources (uid TEXT PRIMARY KEY, cluster TEXT, data JSONB);
CREATE TABLE IF NOT EXISTS search.edges (sourceId TEXT, sourceKind TEXT,destId TEXT,destKind TEXT,edgeType TEXT,cluster TEXT, PRIMARY KEY(sourceId, destId, edgeType));
CREATE INDEX IF NOT EXISTS data_kind_idx ON search.resources USING GIN ((data -> 'kind'));
CREATE INDEX IF NOT EXISTS data_namespace_idx ON search.resources USING GIN ((data -> 'namespace'));
CREATE INDEX IF NOT EXISTS data_name_idx ON search.resources USING GIN ((data ->  'name'));
CREATE INDEX IF NOT EXISTS data_cluster_idx ON search.resources USING btree (cluster);
CREATE INDEX IF NOT EXISTS data_composite_idx ON search.resources USING GIN ((data -> '_hubClusterResource'::text), (data -> 'namespace'::text), (data -> 'apigroup'::text), (data -> 'kind_plural'::text));
CREATE INDEX IF NOT EXISTS data_hubCluster_idx ON search.resources USING GIN ((data ->  '_hubClusterResource')) WHERE data ? '_hubClusterResource';
CREATE INDEX IF NOT EXISTS edges_sourceid_idx ON search.edges USING btree (sourceid);
CREATE INDEX IF NOT EXISTS edges_destid_idx ON search.edges USING btree (destid);
CREATE INDEX IF NOT EXISTS edges_cluster_idx ON search.edges USING btree (cluster);
