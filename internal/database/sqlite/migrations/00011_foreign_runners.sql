-- +goose Up
-- Set when GitHub ran the job on a runner Pacer did not launch.
ALTER TABLE jobs ADD COLUMN foreign_runner INTEGER NOT NULL DEFAULT 0;

-- From now on an unprocessed row means the process died while handling
-- the delivery.
UPDATE webhook_deliveries SET processed = 1;

-- +goose Down
ALTER TABLE jobs DROP COLUMN foreign_runner;
