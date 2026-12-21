-- Existing PASS2_BATCH deliveries can finish on the previous worker revision.
ALTER TABLE recording_media_runs
    DROP CONSTRAINT recording_media_runs_state_check,
    ADD CONSTRAINT recording_media_runs_state_check CHECK (state IN (
        'LEGACY', 'RECORDING', 'WAITING_PREPARATION', 'MERGING', 'MERGED',
        'PREPARING_ANALYSIS', 'READY_FOR_ANALYSIS', 'ANALYZING', 'PASS2_BATCH',
        'PASS2_SUBMIT', 'PASS2_POLL', 'PASS2_SEGMENTS', 'FINALIZING',
        'COMPLETED', 'FAILED', 'CANCELLED'
    ));
