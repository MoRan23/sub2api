-- Upgrades may run 254 after 317, while fresh databases run them in order.
-- Keep both the standard 8K tier and catalog-specific per-image sizes.
ALTER TABLE usage_logs DROP CONSTRAINT IF EXISTS usage_logs_image_billing_size_check;
ALTER TABLE usage_logs ADD CONSTRAINT usage_logs_image_billing_size_check CHECK (
    image_count <= 0 OR billing_mode IN ('video', 'per_image') OR COALESCE(video_count, 0) > 0
    OR (image_size IS NOT NULL AND image_size IN ('1K', '2K', '4K', '8K', 'mixed'))
) NOT VALID;
