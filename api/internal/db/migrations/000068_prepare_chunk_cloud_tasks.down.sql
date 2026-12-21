DROP INDEX IF EXISTS chunk_media_preparations_cloud_checks;

ALTER TABLE chunk_media_preparations
    DROP COLUMN IF EXISTS cloud_task_check_at,
    DROP COLUMN IF EXISTS execution_backend,
    DROP COLUMN IF EXISTS use_cloud_tasks;
