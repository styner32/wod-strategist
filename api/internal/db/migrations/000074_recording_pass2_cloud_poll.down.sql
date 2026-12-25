-- The restored constraint requires all cloud-owned poll plans to drain first.
ALTER TABLE recording_media_runs
    DROP COLUMN IF EXISTS pass2_poll_check_at,
    DROP COLUMN IF EXISTS pass2_poll_execution_backend,
    DROP CONSTRAINT recording_media_runs_state_check,
    ADD CONSTRAINT recording_media_runs_state_check CHECK (state IN (
        'LEGACY', 'RECORDING', 'WAITING_PREPARATION', 'MERGING', 'MERGED',
        'PREPARING_ANALYSIS', 'READY_FOR_ANALYSIS', 'ANALYZING', 'PASS2_BATCH',
        'PASS2_SUBMIT', 'PASS2_POLL', 'PASS2_SEGMENTS', 'FINALIZING',
        'COMPLETED', 'FAILED', 'CANCELLED'
    ));
