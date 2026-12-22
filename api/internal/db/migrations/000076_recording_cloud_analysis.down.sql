-- Drain cloud-origin plans first, including PASS2_POLL and PASS2_CLOUD_POLL
-- with video_analysis_execution_backend = 'cloud_tasks' awaiting later waves.
ALTER TABLE recording_media_runs
    DROP COLUMN IF EXISTS video_analysis_check_at,
    DROP COLUMN IF EXISTS video_analysis_execution_backend,
    DROP CONSTRAINT recording_media_runs_state_check,
    ADD CONSTRAINT recording_media_runs_state_check CHECK (state IN (
        'LEGACY', 'RECORDING', 'WAITING_PREPARATION', 'MERGING', 'MERGED',
        'PREPARING_ANALYSIS', 'READY_FOR_ANALYSIS', 'ANALYZING', 'PASS2_BATCH',
        'PASS2_SUBMIT', 'PASS2_POLL', 'PASS2_CLOUD_SUBMIT', 'PASS2_CLOUD_POLL',
        'PASS2_SEGMENTS', 'FINALIZING', 'CLOUD_FINALIZING',
        'COMPLETED', 'FAILED', 'CANCELLED'
    ));
