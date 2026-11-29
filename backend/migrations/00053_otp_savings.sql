-- +goose Up
-- Hemat kuota SMS: kode login lewat Telegram Gateway dulu (SMS hanya cadangan), batas per IP & per hari,
-- batas total SMS per hari untuk seluruh Phsar (platform_settings 'otp_limits', diatur super admin).
ALTER TABLE otp_codes ADD COLUMN IF NOT EXISTS ip inet;
CREATE INDEX IF NOT EXISTS otp_codes_ip_idx ON otp_codes (ip, created_at DESC) WHERE ip IS NOT NULL;
CREATE INDEX IF NOT EXISTS otp_codes_channel_day_idx ON otp_codes (channel, created_at DESC);

ALTER TABLE integrations DROP CONSTRAINT IF EXISTS integrations_code_check;
ALTER TABLE integrations ADD CONSTRAINT integrations_code_check
  CHECK (code IN ('plasgate', 'facebook', 'anthropic', 'gemini', 'google_maps', 'google', 'apple', 'tg_gateway'));

ALTER TABLE integration_usage DROP CONSTRAINT IF EXISTS integration_usage_provider_check;
ALTER TABLE integration_usage ADD CONSTRAINT integration_usage_provider_check
  CHECK (provider IN ('anthropic', 'gemini', 'plasgate', 'tg_gateway'));

-- +goose Down
DELETE FROM integration_usage WHERE provider = 'tg_gateway';
ALTER TABLE integration_usage DROP CONSTRAINT IF EXISTS integration_usage_provider_check;
ALTER TABLE integration_usage ADD CONSTRAINT integration_usage_provider_check CHECK (provider IN ('anthropic', 'gemini', 'plasgate'));
DELETE FROM integrations WHERE code = 'tg_gateway';
ALTER TABLE integrations DROP CONSTRAINT IF EXISTS integrations_code_check;
ALTER TABLE integrations ADD CONSTRAINT integrations_code_check
  CHECK (code IN ('plasgate', 'facebook', 'anthropic', 'gemini', 'google_maps', 'google', 'apple'));
DELETE FROM platform_settings WHERE key = 'otp_limits';
DROP INDEX IF EXISTS otp_codes_channel_day_idx;
DROP INDEX IF EXISTS otp_codes_ip_idx;
ALTER TABLE otp_codes DROP COLUMN IF EXISTS ip;
