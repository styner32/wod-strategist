-- The original constraint requires cloud finalizers to drain before rollback.
ALTER TABLE recording_media_runs
    DROP COLUMN IF EXISTS finalize_check_at,
    DROP COLUMN IF EXISTS finalize_execution_backend,
    DROP CONSTRAINT recording_media_runs_state_check,
    ADD CONSTRAINT recording_media_runs_state_check CHECK (state IN (
        'LEGACY', 'RECORDING', 'WAITING_PREPARATION', 'MERGING', 'MERGED',
        'PREPARING_ANALYSIS', 'READY_FOR_ANALYSIS', 'ANALYZING', 'PASS2_BATCH',
        'PASS2_SUBMIT', 'PASS2_POLL', 'PASS2_CLOUD_SUBMIT', 'PASS2_CLOUD_POLL',
        'PASS2_SEGMENTS', 'FINALIZING',
        'COMPLETED', 'FAILED', 'CANCELLED'
    ));
