-- Older analysis handlers and their recovery sweeps only claim ANALYZING
-- and READY_FOR_ANALYSIS. Keep remote batches out of both states.
ALTER TABLE recording_media_runs
    DROP CONSTRAINT recording_media_runs_state_check,
    ADD CONSTRAINT recording_media_runs_state_check CHECK (state IN (
        'LEGACY', 'RECORDING', 'WAITING_PREPARATION', 'MERGING', 'MERGED',
        'PREPARING_ANALYSIS', 'READY_FOR_ANALYSIS', 'ANALYZING', 'PASS2_BATCH',
        'COMPLETED', 'FAILED', 'CANCELLED'
    ));

-- A poll from the initial rollout may still be on the default queue.
-- Fence that delivery and let the new sweep restore it on the poll queue.
UPDATE recording_media_runs r
   SET state = 'PASS2_BATCH', dispatch_version = dispatch_version + 1
 WHERE r.version = 1 AND r.state IN ('ANALYZING', 'READY_FOR_ANALYSIS')
   AND EXISTS (
       SELECT 1 FROM analysis_video_preparations p
        WHERE p.run_id = r.id AND p.source_generation = r.merged_generation
          AND p.state = 'READY' AND p.pass2_batch IS NOT NULL
   );
