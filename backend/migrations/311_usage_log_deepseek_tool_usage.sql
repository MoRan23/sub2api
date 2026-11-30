ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS deepseek_tool_usage JSONB;
COMMENT ON COLUMN usage_logs.deepseek_tool_usage IS 'Successful independent DeepSeek tool operation billing evidence; scalar metadata only';
