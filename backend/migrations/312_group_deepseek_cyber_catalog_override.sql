ALTER TABLE groups ADD COLUMN IF NOT EXISTS deepseek_cyber_catalog_override BOOLEAN NOT NULL DEFAULT FALSE;

COMMENT ON COLUMN groups.deepseek_cyber_catalog_override IS 'Opt-in DeepSeek Flash Cyber client model catalog override';
