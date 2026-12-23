ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS temporary_rates JSONB NOT NULL DEFAULT '[]'::jsonb;
