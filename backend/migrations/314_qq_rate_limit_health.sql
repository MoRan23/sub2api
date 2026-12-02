-- Account-wide limits need the same durable health recheck as account errors.
-- Repeated extensions within one unavailable period do not enqueue more work.
CREATE OR REPLACE FUNCTION enqueue_qq_account_availability_change() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
 cfg JSONB;
 monitored BIGINT[];
BEGIN
 -- Coordinate with SaveConfig's initial scan so concurrent enabling cannot miss this update.
 SELECT value::jsonb INTO cfg FROM settings WHERE key='qq_notification_config' FOR SHARE;
 IF COALESCE(cfg->'enabled','false'::jsonb)<>'true'::jsonb THEN
  RETURN NEW;
 END IF;
 SELECT array_agg(DISTINCT ag.group_id) INTO monitored
 FROM account_groups ag
 JOIN groups g ON g.id=ag.group_id AND g.deleted_at IS NULL AND g.status='active'
 WHERE ag.account_id IN (
  SELECT NEW.id
  UNION ALL
  SELECT shadow.id FROM accounts shadow WHERE shadow.parent_account_id=NEW.id
   AND shadow.platform='openai' AND shadow.type='oauth' AND shadow.deleted_at IS NULL
   AND COALESCE(OLD.temp_unschedulable_until>CURRENT_TIMESTAMP,false) IS DISTINCT FROM
    COALESCE(NEW.temp_unschedulable_until>CURRENT_TIMESTAMP,false)
 ) AND EXISTS (
  SELECT 1 FROM jsonb_array_elements(COALESCE(cfg->'routes','[]'::jsonb)) r
  WHERE r->'enabled'='true'::jsonb AND (r->'group_ids') @> to_jsonb(ARRAY[ag.group_id])
 );
 IF monitored IS NULL THEN
  RETURN NEW;
 END IF;
 INSERT INTO qq_notification_events(dedup_key,kind,account_id,group_ids)
 VALUES('availability:'||NEW.id||':'||gen_random_uuid(),'account_availability_changed',NEW.id,monitored);
 RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS qq_account_availability_change ON accounts;
CREATE TRIGGER qq_account_availability_change
 AFTER UPDATE OF rate_limit_reset_at,temp_unschedulable_until,overload_until ON accounts
 FOR EACH ROW WHEN (NEW.type='oauth' AND NEW.deleted_at IS NULL AND (
  COALESCE(GREATEST(OLD.rate_limit_reset_at,OLD.temp_unschedulable_until,OLD.overload_until)>CURRENT_TIMESTAMP,false)
  IS DISTINCT FROM
  COALESCE(GREATEST(NEW.rate_limit_reset_at,NEW.temp_unschedulable_until,NEW.overload_until)>CURRENT_TIMESTAMP,false)
  OR COALESCE(OLD.temp_unschedulable_until>CURRENT_TIMESTAMP,false) IS DISTINCT FROM
   COALESCE(NEW.temp_unschedulable_until>CURRENT_TIMESTAMP,false)))
 EXECUTE FUNCTION enqueue_qq_account_availability_change();

-- Catch limits that were already active when this migration was applied.
WITH cfg AS (
 SELECT value::jsonb AS value FROM settings WHERE key='qq_notification_config'
), limited_groups AS (
 SELECT DISTINCT ag.group_id
 FROM account_groups ag
 JOIN accounts a ON a.id=ag.account_id AND a.type='oauth' AND a.deleted_at IS NULL
 LEFT JOIN accounts p ON p.id=a.parent_account_id
 JOIN groups g ON g.id=ag.group_id AND g.deleted_at IS NULL AND g.status='active'
 CROSS JOIN cfg
 WHERE cfg.value->'enabled'='true'::jsonb
  AND GREATEST(a.rate_limit_reset_at,a.temp_unschedulable_until,a.overload_until,p.temp_unschedulable_until)>NOW()
  AND EXISTS (
   SELECT 1 FROM jsonb_array_elements(COALESCE(cfg.value->'routes','[]'::jsonb)) r
   WHERE r->'enabled'='true'::jsonb AND (r->'group_ids') @> to_jsonb(ARRAY[ag.group_id])
  )
)
INSERT INTO qq_notification_events(dedup_key,kind,group_ids)
SELECT 'availability-bootstrap:314','account_availability_changed',array_agg(group_id ORDER BY group_id)
FROM limited_groups HAVING COUNT(*)>0
ON CONFLICT(dedup_key) DO NOTHING;
