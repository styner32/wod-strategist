ALTER TABLE chunk_reanalysis_runs
    ADD COLUMN IF NOT EXISTS queue_backend TEXT NOT NULL DEFAULT ''
        CHECK (queue_backend IN ('', 'redis', 'cloud_tasks')),
    ADD COLUMN IF NOT EXISTS execution_backend TEXT NOT NULL DEFAULT ''
        CHECK (execution_backend IN ('', 'redis', 'cloud_tasks')),
    ADD COLUMN IF NOT EXISTS next_check_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_chunk_reanalysis_runs_open_check
    ON chunk_reanalysis_runs (next_check_at, id)
    WHERE status IN ('QUEUED', 'RUNNING');
