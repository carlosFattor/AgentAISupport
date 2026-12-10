-- The scope of an integration: the Dynatrace management zone whose services
-- make up the application environment. Empty means no scope.
ALTER TABLE integrations ADD COLUMN management_zone text NOT NULL DEFAULT '';
