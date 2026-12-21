-- The constraint intentionally rejects rollback until all active batches drain.
ALTER TABLE recording_media_runs
    DROP CONSTRAINT recording_media_runs_state_check,
    ADD CONSTRAINT recording_media_runs_state_check CHECK (state IN (
        'LEGACY', 'RECORDING', 'WAITING_PREPARATION', 'MERGING', 'MERGED',
        'PREPARING_ANALYSIS', 'READY_FOR_ANALYSIS', 'ANALYZING',
        'COMPLETED', 'FAILED', 'CANCELLED'
    ));
