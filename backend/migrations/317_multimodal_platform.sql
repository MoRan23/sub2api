-- Only sanitized catalog metadata and an opaque account revision are stored here.
CREATE TABLE IF NOT EXISTS multimodal_catalogs (
    account_id BIGINT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    revision TEXT NOT NULL,
    catalog JSONB NOT NULL,
    synced_at TIMESTAMPTZ NOT NULL,
    last_error TEXT NOT NULL DEFAULT '',
    next_sync_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS multimodal_prices (
    scope TEXT NOT NULL CHECK (scope IN ('group','channel')),
    owner_id BIGINT NOT NULL,
    version BIGINT NOT NULL DEFAULT 1,
    rules JSONB NOT NULL DEFAULT '{}',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (scope,owner_id)
);

CREATE TABLE IF NOT EXISTS multimodal_assets (
    id TEXT PRIMARY KEY,
    user_id BIGINT NOT NULL,
    api_key_id BIGINT NOT NULL,
    group_id BIGINT NOT NULL,
    account_id BIGINT NOT NULL,
    revision TEXT NOT NULL,
    upstream_id TEXT NOT NULL,
    mime_type TEXT NOT NULL,
    size_bytes BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- A submission is persisted before dispatch. Workers retry with the same
-- idempotency key until an upstream task ID has been recorded.
CREATE TABLE IF NOT EXISTS multimodal_tasks (
    id TEXT PRIMARY KEY,
    user_id BIGINT NOT NULL,
    api_key_id BIGINT NOT NULL,
    group_id BIGINT NOT NULL,
    account_id BIGINT NOT NULL,
    subscription_id BIGINT,
    client_key TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('submitting','queued','running','reconciling','succeeded','failed','cancelled')),
    upstream_id TEXT NOT NULL DEFAULT '',
    payload BYTEA,
    snapshot JSONB NOT NULL,
    reserved NUMERIC(20,8) NOT NULL CHECK (reserved >= 0),
    receipt JSONB NOT NULL DEFAULT '{}',
    result JSONB NOT NULL DEFAULT '{}',
    settled_amount NUMERIC(20,8),
    settled_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    next_poll_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    attempts INTEGER NOT NULL DEFAULT 0,
    lease BIGINT NOT NULL DEFAULT 0,
    UNIQUE (user_id, api_key_id, group_id, client_key)
);
CREATE INDEX IF NOT EXISTS multimodal_poll_due ON multimodal_tasks (next_poll_at,id)
    WHERE settled_at IS NULL;
CREATE INDEX IF NOT EXISTS multimodal_inflight_account ON multimodal_tasks (account_id)
    WHERE settled_at IS NULL;
CREATE INDEX IF NOT EXISTS multimodal_inflight_key ON multimodal_tasks (api_key_id)
    WHERE settled_at IS NULL;
CREATE INDEX IF NOT EXISTS multimodal_user_history ON multimodal_tasks (user_id,created_at DESC);

ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS media_detail JSONB;

-- Per-image catalogs may use pixel bands or additional sizes such as 1.5K and 8K.
ALTER TABLE usage_logs DROP CONSTRAINT IF EXISTS usage_logs_image_billing_size_check;
ALTER TABLE usage_logs ADD CONSTRAINT usage_logs_image_billing_size_check CHECK (
    image_count <= 0 OR billing_mode IN ('video', 'per_image') OR COALESCE(video_count, 0) > 0
    OR (image_size IS NOT NULL AND image_size IN ('1K', '2K', '4K', 'mixed'))
) NOT VALID;
