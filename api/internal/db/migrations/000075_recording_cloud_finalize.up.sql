-- Pin ownership before dispatch so a rollback can drain outstanding finalizers.
ALTER TABLE recording_media_runs
    ADD COLUMN finalize_check_at TIMESTAMPTZ DEFAULT NULL,
    ADD COLUMN finalize_execution_backend TEXT NOT NULL DEFAULT ''
        CHECK (finalize_execution_backend IN ('', 'redis', 'cloud_tasks')),
    DROP CONSTRAINT recording_media_runs_state_check,
    ADD CONSTRAINT recording_media_runs_state_check CHECK (state IN (
        'LEGACY', 'RECORDING', 'WAITING_PREPARATION', 'MERGING', 'MERGED',
        'PREPARING_ANALYSIS', 'READY_FOR_ANALYSIS', 'ANALYZING', 'PASS2_BATCH',
        'PASS2_SUBMIT', 'PASS2_POLL', 'PASS2_CLOUD_SUBMIT', 'PASS2_CLOUD_POLL',
        'PASS2_SEGMENTS', 'FINALIZING', 'CLOUD_FINALIZING',
        'COMPLETED', 'FAILED', 'CANCELLED'
    ));
