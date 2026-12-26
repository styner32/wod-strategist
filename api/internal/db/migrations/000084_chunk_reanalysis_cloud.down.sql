DROP INDEX IF EXISTS idx_chunk_reanalysis_runs_open_check;

ALTER TABLE chunk_reanalysis_runs
    DROP COLUMN IF EXISTS next_check_at,
    DROP COLUMN IF EXISTS execution_backend,
    DROP COLUMN IF EXISTS queue_backend;
