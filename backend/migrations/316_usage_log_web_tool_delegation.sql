ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS web_tool_delegation JSONB;
COMMENT ON COLUMN usage_logs.web_tool_delegation IS 'Delegated web tool billing and routing metadata, without search payloads';
