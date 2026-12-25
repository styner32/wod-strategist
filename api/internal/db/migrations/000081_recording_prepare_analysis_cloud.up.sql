ALTER TABLE analysis_video_preparations
    ADD COLUMN backend TEXT NOT NULL DEFAULT '' CHECK (backend IN ('', 'redis', 'cloud_tasks', 'cloud_run_jobs')),
    ADD COLUMN execution_backend TEXT NOT NULL DEFAULT '' CHECK (execution_backend IN ('', 'redis', 'cloud_tasks', 'cloud_run_jobs')),
    ADD COLUMN cloud_task_check_at TIMESTAMPTZ DEFAULT NULL;

CREATE INDEX analysis_video_preparations_cloud_checks
    ON analysis_video_preparations (cloud_task_check_at, id)
    WHERE backend = 'cloud_tasks' AND state = 'PENDING' AND cloud_task_check_at IS NOT NULL;

-- Share the two-slot media Job pool across merges and large analysis video encodings.
DROP INDEX IF EXISTS recording_media_merge_job_slot;
CREATE UNIQUE INDEX recording_media_merge_job_slot
    ON recording_media_runs (merge_job_slot)
    WHERE state IN ('MERGING', 'PREPARING_ANALYSIS') AND merge_job_slot > 0;
