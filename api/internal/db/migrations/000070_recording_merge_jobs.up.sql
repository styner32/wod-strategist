ALTER TABLE recording_media_runs
    ADD COLUMN merge_backend TEXT NOT NULL DEFAULT '' CHECK (merge_backend IN ('', 'redis', 'cloud_run_jobs')),
    ADD COLUMN merge_execution_backend TEXT NOT NULL DEFAULT '' CHECK (merge_execution_backend IN ('', 'redis', 'cloud_run_jobs')),
    ADD COLUMN merge_job_slot SMALLINT NOT NULL DEFAULT 0 CHECK (merge_job_slot BETWEEN 0 AND 2);

-- One Cloud SQL connection per reserved or running merge. A terminal state
-- (including cancellation) releases capacity even if the worker never exits.
CREATE UNIQUE INDEX recording_media_merge_job_slot
    ON recording_media_runs (merge_job_slot)
    WHERE state = 'MERGING' AND merge_job_slot > 0;
