-- +goose Up
-- spot_fallback lets a spot pool launch on-demand when spot capacity
-- stays unavailable. Off by default because it costs more.
ALTER TABLE pools ADD COLUMN spot_fallback INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE pools DROP COLUMN spot_fallback;
