-- +goose Up
ALTER TABLE notifications ALTER COLUMN status DROP DEFAULT;
