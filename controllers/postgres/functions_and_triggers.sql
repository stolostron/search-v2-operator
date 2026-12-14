-- Copyright Contributors to the Open Cluster Management project
--
-- Functions and triggers for inter-cluster resource relationships
-- and Search API resource change notifications.
-- Must be applied after schema.sql.
CREATE OR REPLACE FUNCTION search.intercluster_edges()
  RETURNS TRIGGER AS
$BODY$
BEGIN
IF (TG_OP = 'UPDATE')
THEN
  IF coalesce(NEW.data->>'_hostingSubscription','') <> coalesce(OLD.data->>'_hostingSubscription','')
  THEN
    DELETE FROM search.edges WHERE (sourceid=OLD.uid OR destid=OLD.uid) AND edgetype='interCluster';
  ELSE
    RETURN NEW;
  END IF;
END IF;
IF (TG_OP = 'INSERT') OR (TG_OP = 'UPDATE')
THEN
  IF NEW.data->>'_hostingSubscription' is not null
  THEN
    INSERT INTO search.edges(sourceid ,sourcekind,destid ,destkind ,edgetype ,cluster)
    SELECT NEW.uid AS sourceid, NEW.data ->> 'kind'::text AS sourcekind, res.uid AS destid,
      res.data ->> 'kind'::text AS destkind,'interCluster'::text AS edgetype, NEW.cluster
    FROM search.resources res
    WHERE res.data->>'kind' = 'Subscription'
    AND res.data->>'apigroup' = 'apps.open-cluster-management.io'
    AND split_part(NEW.data ->> '_hostingSubscription'::text, '/'::text, 1) = res.data->>'namespace'
    AND split_part(NEW.data ->> '_hostingSubscription'::text, '/'::text, 2) = res.data->>'name'
    AND res.uid <> NEW.uid AND res.cluster <> NEW.cluster AND res.data ->> '_hostingSubscription' IS NULL
    ON CONFLICT (sourceid, destid, edgetype) DO NOTHING;
  ELSEIF NEW.data->>'_hostingSubscription' is null
  THEN
    INSERT INTO search.edges(sourceid ,sourcekind,destid ,destkind ,edgetype ,cluster)
    SELECT res.uid AS sourceid, res.data ->> 'kind'::text AS sourcekind, NEW.uid AS destid,
      NEW.data ->> 'kind'::text AS destkind, 'interCluster'::text AS edgetype, res.cluster
    FROM search.resources res
    WHERE res.data->>'kind' = 'Subscription'
    AND res.data->>'apigroup' = 'apps.open-cluster-management.io'
    AND split_part(res.data ->> '_hostingSubscription'::text, '/'::text, 1) = NEW.data->>'namespace'
    AND split_part(res.data ->> '_hostingSubscription'::text, '/'::text, 2) = NEW.data->>'name'
    AND res.uid <> NEW.uid AND res.cluster <> NEW.cluster
    ON CONFLICT (sourceid, destid, edgetype) DO NOTHING;
  END IF;
  RETURN NEW;
ELSEIF (TG_OP = 'DELETE')
THEN
  DELETE FROM search.edges WHERE sourceid=OLD.uid OR destid=OLD.uid AND edgetype='interCluster';
  RETURN OLD;
END IF;
END;
$BODY$
language plpgsql;
DROP TRIGGER IF EXISTS resources_upsert on search.resources;
CREATE TRIGGER resources_upsert AFTER INSERT OR UPDATE ON search.resources FOR EACH ROW
    WHEN (NEW.data->>'kind' = 'Subscription' AND NEW.data->>'apigroup' = 'apps.open-cluster-management.io')
    EXECUTE FUNCTION search.intercluster_edges();
DROP TRIGGER IF EXISTS resources_delete on search.resources;
CREATE TRIGGER resources_delete AFTER DELETE ON search.resources FOR EACH ROW
    WHEN (OLD.data->>'kind' = 'Subscription' AND OLD.data->>'apigroup' = 'apps.open-cluster-management.io')
    EXECUTE FUNCTION search.intercluster_edges();
-- LISTEN/NOTIFY trigger for search-v2-api WebSocket subscription support.
-- Provisioned here so search-v2-api can connect with a read-only role (search_api_ro)
-- and does not require CREATE TRIGGER privilege on search.resources.
DROP TRIGGER IF EXISTS search_resources_notify_trigger ON search.resources;
DROP FUNCTION IF EXISTS search.notify_resources_change();
CREATE OR REPLACE FUNCTION search.notify_resources_change()
RETURNS trigger AS $$
DECLARE
    notification_payload json;
    new_data_json json;
    old_data_json json;
    new_data_size integer;
    old_data_size integer;
BEGIN
    -- NEW is NULL for DELETE and OLD is NULL for INSERT; OCTET_LENGTH(NULL) returns NULL,
    -- which is safe here because each branch only uses the size variable valid for its operation.
    new_data_size := OCTET_LENGTH(NEW.data::text);
    old_data_size := OCTET_LENGTH(OLD.data::text);
    IF TG_OP = 'DELETE' THEN
        new_data_json := NULL;
        IF old_data_size < 7000 THEN
            old_data_json := OLD.data;
        ELSE
            old_data_json := NULL;
        END IF;
    ELSEIF TG_OP = 'INSERT' THEN
        IF new_data_size < 7000 THEN
            new_data_json := NEW.data;
        ELSE
            new_data_json := NULL;
        END IF;
        old_data_json := NULL;
    ELSEIF TG_OP = 'UPDATE' THEN
        IF (new_data_size + old_data_size) < 7000 THEN
            new_data_json := NEW.data;
            old_data_json := OLD.data;
        ELSEIF old_data_size < 7000 THEN
            new_data_json := NULL;
            old_data_json := OLD.data;
        ELSE
            new_data_json := NULL;
            old_data_json := NULL;
        END IF;
    END IF;
    notification_payload := json_build_object(
        'operation', TG_OP,
        'uid', COALESCE(NEW.uid, OLD.uid),
        'cluster', COALESCE(NEW.cluster, OLD.cluster),
        'newData', new_data_json,
        'oldData', old_data_json,
        'timestamp', NOW()
    );
    IF OCTET_LENGTH(notification_payload::text) < 7500 THEN
        PERFORM pg_notify('search_resources_notify', notification_payload::text);
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    ELSE
        RETURN NEW;
    END IF;
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER search_resources_notify_trigger
    AFTER INSERT OR UPDATE OR DELETE ON search.resources
    FOR EACH ROW
    EXECUTE FUNCTION search.notify_resources_change();
