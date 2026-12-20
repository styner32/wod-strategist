ALTER TABLE chunk_media_preparations
    ADD COLUMN use_cloud_tasks BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN execution_backend TEXT NOT NULL DEFAULT '' CHECK (execution_backend IN ('', 'redis', 'cloud_tasks')),
    ADD COLUMN cloud_task_check_at TIMESTAMPTZ;

CREATE INDEX chunk_media_preparations_cloud_checks
    ON chunk_media_preparations (cloud_task_check_at, id)
    WHERE use_cloud_tasks AND state = 'PENDING' AND cloud_task_check_at IS NOT NULL;
