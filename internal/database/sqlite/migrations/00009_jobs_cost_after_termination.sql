-- +goose Up
-- Recompute the cost of jobs settled after their instance ended. They
-- were billed until the moment they were settled, not until the
-- instance ended.
UPDATE jobs
SET estimated_cost_usd = (
    SELECT i.price_per_hour * 24 * MAX(0,
        julianday(substr(i.terminated_at, 1, 19)) - julianday(substr(i.launched_at, 1, 19)))
    FROM instances i
    WHERE i.id = jobs.instance_id
)
WHERE status IN ('completed','failed','cancelled','reaped')
  AND EXISTS (
      SELECT 1 FROM instances i
      WHERE i.id = jobs.instance_id
        AND i.price_per_hour IS NOT NULL
        AND julianday(substr(jobs.completed_at, 1, 19)) > julianday(substr(i.terminated_at, 1, 19))
  );

-- +goose Down
SELECT 1;
