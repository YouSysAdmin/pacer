-- +goose Up
-- user_data_pre is an operator script that runs before the runner starts.
ALTER TABLE pools ADD COLUMN user_data_pre TEXT;

-- +goose Down
ALTER TABLE pools DROP COLUMN user_data_pre;
