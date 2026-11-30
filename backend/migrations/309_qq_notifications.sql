INSERT INTO settings(key,value,updated_at) VALUES('qq_notification_config','{"version":0,"enabled":false,"auto_delete":false,"endpoint":"","access_token":"","routes":[]}',NOW()) ON CONFLICT(key) DO NOTHING;

CREATE TABLE IF NOT EXISTS qq_notification_events (
 id BIGSERIAL PRIMARY KEY,
 dedup_key TEXT NOT NULL UNIQUE,
 kind TEXT NOT NULL,
 account_id BIGINT,
 group_ids BIGINT[] NOT NULL DEFAULT '{}',
 payload JSONB NOT NULL DEFAULT '{}',
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 processed_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS qq_notification_events_pending ON qq_notification_events(id) WHERE processed_at IS NULL;
CREATE INDEX IF NOT EXISTS qq_notification_events_history ON qq_notification_events(created_at,id) WHERE processed_at IS NOT NULL;
CREATE TABLE IF NOT EXISTS qq_notification_deliveries (
 id BIGSERIAL PRIMARY KEY,
 event_id BIGINT NOT NULL REFERENCES qq_notification_events(id) ON DELETE CASCADE,
 qq_group_id TEXT NOT NULL,
 route_ids TEXT[] NOT NULL,
 status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','sending','sent','cancelled','failed')),
 attempts INTEGER NOT NULL DEFAULT 0,
 next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 lease_until TIMESTAMPTZ,
 claim_version BIGINT NOT NULL DEFAULT 0,
 message_id TEXT NOT NULL DEFAULT '',
 sent_at TIMESTAMPTZ,
 last_error TEXT NOT NULL DEFAULT '',
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 UNIQUE(event_id,qq_group_id)
);
CREATE INDEX IF NOT EXISTS qq_notification_delivery_due ON qq_notification_deliveries(next_attempt_at,id) WHERE status IN ('pending','sending');
CREATE TABLE IF NOT EXISTS qq_notification_states (
 scope TEXT NOT NULL CHECK(scope IN ('account','group')),
 subject_id BIGINT NOT NULL,
 cycle TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL DEFAULT '',
 generation BIGINT NOT NULL DEFAULT 0,
 next_check_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 observed_status TEXT NOT NULL DEFAULT '',
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY(scope,subject_id)
);
CREATE INDEX IF NOT EXISTS qq_short_account_candidates ON accounts(id)
 WHERE deleted_at IS NULL AND platform='openai' AND type='oauth'
 AND parent_account_id IS NULL AND extra->'openai_short_term_enabled'='true'::jsonb;

-- Rare persisted state transitions only: successful requests do no extra work.
CREATE OR REPLACE FUNCTION enqueue_qq_account_error() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
 cfg JSONB;
 monitored BIGINT[];
BEGIN
 IF NEW.status<>'error' THEN
  UPDATE qq_notification_states SET observed_status=NEW.status WHERE scope='account' AND subject_id=NEW.id;
  RETURN NEW;
 END IF;
 SELECT value::jsonb INTO cfg FROM settings WHERE key='qq_notification_config';
 IF COALESCE(cfg->'enabled','false'::jsonb)<>'true'::jsonb THEN
  UPDATE qq_notification_states SET observed_status='' WHERE scope='account' AND subject_id=NEW.id;
  RETURN NEW;
 END IF;
 SELECT array_agg(DISTINCT ag.group_id) INTO monitored
 FROM account_groups ag
 JOIN groups g ON g.id=ag.group_id AND g.deleted_at IS NULL
 WHERE ag.account_id=NEW.id AND EXISTS (
  SELECT 1 FROM jsonb_array_elements(COALESCE(cfg->'routes','[]'::jsonb)) r
  WHERE r->'enabled'='true'::jsonb AND (r->'group_ids') @> to_jsonb(ARRAY[ag.group_id])
 );
 IF monitored IS NULL THEN
  UPDATE qq_notification_states SET observed_status='' WHERE scope='account' AND subject_id=NEW.id;
  RETURN NEW;
 END IF;
 INSERT INTO qq_notification_events(dedup_key,kind,account_id,group_ids,payload)
 VALUES('error:'||NEW.id||':'||gen_random_uuid(),'account_error',NEW.id,monitored,
 jsonb_build_object('account_name',NEW.name,'group_names',(SELECT jsonb_agg(name ORDER BY id) FROM groups WHERE id=ANY(monitored)),'status','error','expected_expires_at',
 CASE WHEN NEW.extra->'openai_short_term_enabled'='true'::jsonb THEN NEW.extra->>'openai_expected_expires_at' END));
 INSERT INTO qq_notification_states(scope,subject_id,observed_status) VALUES('account',NEW.id,'error')
 ON CONFLICT(scope,subject_id) DO UPDATE SET observed_status='error';
 RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS qq_account_error ON accounts;
CREATE TRIGGER qq_account_error AFTER UPDATE OF status ON accounts
 FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status AND NEW.type='oauth' AND NEW.deleted_at IS NULL)
 EXECUTE FUNCTION enqueue_qq_account_error();
