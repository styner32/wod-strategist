-- Drain cloud-owned chunk analysis and manual retries before rollback.
DROP INDEX IF EXISTS recording_chunks_ai_cloud_checks;
ALTER TABLE recording_chunks
    DROP COLUMN IF EXISTS ai_check_at,
    DROP COLUMN IF EXISTS ai_next_attempt_at,
    DROP COLUMN IF EXISTS ai_attempts,
    DROP COLUMN IF EXISTS ai_dispatch_version,
    DROP COLUMN IF EXISTS ai_execution_backend,
    DROP COLUMN IF EXISTS ai_use_cloud_tasks;
