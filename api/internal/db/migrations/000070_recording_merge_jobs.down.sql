DROP INDEX IF EXISTS recording_media_merge_job_slot;

ALTER TABLE recording_media_runs
    DROP COLUMN IF EXISTS merge_job_slot,
    DROP COLUMN IF EXISTS merge_execution_backend,
    DROP COLUMN IF EXISTS merge_backend;
