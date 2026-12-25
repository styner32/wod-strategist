-- Keep cloud admissions and subsequent submissions separate from legacy Redis
-- deliveries. Each submission remembers the poll route of the original plan.
ALTER TABLE recording_media_runs
    ADD COLUMN video_analysis_check_at TIMESTAMPTZ DEFAULT NULL,
    ADD COLUMN video_analysis_execution_backend TEXT NOT NULL DEFAULT ''
        CHECK (video_analysis_execution_backend IN ('', 'redis', 'cloud_tasks')),
    DROP CONSTRAINT recording_media_runs_state_check,
    ADD CONSTRAINT recording_media_runs_state_check CHECK (state IN (
        'LEGACY', 'RECORDING', 'WAITING_PREPARATION', 'MERGING', 'MERGED',
        'PREPARING_ANALYSIS', 'READY_FOR_ANALYSIS', 'ANALYZING', 'PASS2_BATCH',
        'CLOUD_ANALYZING', 'CLOUD_SUBMIT_REDIS_POLL', 'CLOUD_SUBMIT_CLOUD_POLL',
        'PASS2_SUBMIT', 'PASS2_POLL', 'PASS2_CLOUD_SUBMIT', 'PASS2_CLOUD_POLL',
        'PASS2_SEGMENTS', 'FINALIZING', 'CLOUD_FINALIZING',
        'COMPLETED', 'FAILED', 'CANCELLED'
    ));
