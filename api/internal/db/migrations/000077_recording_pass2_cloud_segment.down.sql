-- Disable new segment admissions and drain PASS2_CLOUD_SEGMENTS before rollback.
ALTER TABLE recording_media_runs
    DROP COLUMN IF EXISTS pass2_segment_execution_backend,
    DROP CONSTRAINT recording_media_runs_state_check,
    ADD CONSTRAINT recording_media_runs_state_check CHECK (state IN (
        'LEGACY', 'RECORDING', 'WAITING_PREPARATION', 'MERGING', 'MERGED',
        'PREPARING_ANALYSIS', 'READY_FOR_ANALYSIS', 'ANALYZING', 'PASS2_BATCH',
        'CLOUD_ANALYZING', 'CLOUD_SUBMIT_REDIS_POLL', 'CLOUD_SUBMIT_CLOUD_POLL',
        'PASS2_SUBMIT', 'PASS2_POLL', 'PASS2_CLOUD_SUBMIT', 'PASS2_CLOUD_POLL',
        'PASS2_SEGMENTS', 'FINALIZING', 'CLOUD_FINALIZING',
        'COMPLETED', 'FAILED', 'CANCELLED'
    ));
