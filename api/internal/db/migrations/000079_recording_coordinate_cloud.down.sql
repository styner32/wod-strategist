-- Drain cloud-owned recording coordination runs before rollback.
DROP INDEX IF EXISTS recording_media_runs_coordinate_cloud_checks;
ALTER TABLE recording_media_runs
    DROP COLUMN IF EXISTS coordinate_check_at,
    DROP COLUMN IF EXISTS coordinate_lease_token,
    DROP COLUMN IF EXISTS coordinate_dirty,
    DROP COLUMN IF EXISTS coordinate_seq,
    DROP COLUMN IF EXISTS coordinate_execution_backend,
    DROP COLUMN IF EXISTS coordinate_use_cloud_tasks;
