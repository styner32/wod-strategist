-- Pin one delivery backend for all pending windows. Their individual
-- reservations and claims live in analysis_video_preparations.pass2_batch.
ALTER TABLE recording_media_runs
    ADD COLUMN pass2_segment_execution_backend TEXT NOT NULL DEFAULT ''
        CHECK (pass2_segment_execution_backend IN ('', 'redis', 'cloud_tasks')),
    DROP CONSTRAINT recording_media_runs_state_check,
    ADD CONSTRAINT recording_media_runs_state_check CHECK (state IN (
        'LEGACY', 'RECORDING', 'WAITING_PREPARATION', 'MERGING', 'MERGED',
        'PREPARING_ANALYSIS', 'READY_FOR_ANALYSIS', 'ANALYZING', 'PASS2_BATCH',
        'CLOUD_ANALYZING', 'CLOUD_SUBMIT_REDIS_POLL', 'CLOUD_SUBMIT_CLOUD_POLL',
        'PASS2_SUBMIT', 'PASS2_POLL', 'PASS2_CLOUD_SUBMIT', 'PASS2_CLOUD_POLL',
        'PASS2_SEGMENTS', 'PASS2_CLOUD_SEGMENTS', 'FINALIZING', 'CLOUD_FINALIZING',
        'COMPLETED', 'FAILED', 'CANCELLED'
    ));
