-- Grafana integrations: the platform check of integrations accepts grafana.
ALTER TABLE integrations DROP CONSTRAINT integrations_platform_check;
ALTER TABLE integrations ADD CONSTRAINT integrations_platform_check CHECK (platform IN ('dynatrace', 'grafana'));
