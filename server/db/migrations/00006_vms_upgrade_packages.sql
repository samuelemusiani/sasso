-- +goose Up
ALTER TABLE vms ADD COLUMN upgrade_packages boolean DEFAULT true NOT NULL;
ALTER TABLE vms ALTER COLUMN upgrade_packages DROP DEFAULT;
