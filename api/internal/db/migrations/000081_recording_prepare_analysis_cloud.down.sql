DROP INDEX IF EXISTS recording_media_merge_job_slot;
CREATE UNIQUE INDEX recording_media_merge_job_slot
    ON recording_media_runs (merge_job_slot)
    WHERE state = 'MERGING' AND merge_job_slot > 0;

DROP INDEX IF EXISTS analysis_video_preparations_cloud_checks;

ALTER TABLE analysis_video_preparations
    DROP COLUMN IF EXISTS cloud_task_check_at,
    DROP COLUMN IF EXISTS execution_backend,
    DROP COLUMN IF EXISTS backend;
