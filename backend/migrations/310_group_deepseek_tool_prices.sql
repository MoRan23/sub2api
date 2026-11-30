ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS deepseek_search_price_per_1k NUMERIC(20,8),
    ADD COLUMN IF NOT EXISTS deepseek_fetch_price_per_1k NUMERIC(20,8);

COMMENT ON COLUMN groups.deepseek_search_price_per_1k IS 'DeepSeek Search USD per 1000 successful calls; NULL defaults to 5, zero is free';
COMMENT ON COLUMN groups.deepseek_fetch_price_per_1k IS 'DeepSeek Fetch USD per 1000 successful calls; NULL defaults to 5, zero is free';
