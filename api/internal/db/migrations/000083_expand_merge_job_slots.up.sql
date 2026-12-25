ALTER TABLE recording_media_runs
    DROP CONSTRAINT IF EXISTS recording_media_runs_merge_job_slot_check,
    ADD CONSTRAINT recording_media_runs_merge_job_slot_check CHECK (merge_job_slot BETWEEN 0 AND 4);
