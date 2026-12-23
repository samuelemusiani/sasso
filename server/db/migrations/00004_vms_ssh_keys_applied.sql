-- +goose Up
ALTER TABLE vms ADD COLUMN ssh_keys_applied varchar(64);
