-- Existing runs stay on Redis coordination. New sealed runs pin Cloud Tasks
-- coordination at seal time and distinguish run epochs from coordinate sequences.
ALTER TABLE recording_media_runs
    ADD COLUMN coordinate_use_cloud_tasks BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN coordinate_execution_backend TEXT NOT NULL DEFAULT ''
        CHECK (coordinate_execution_backend IN ('', 'redis', 'cloud_tasks')),
    ADD COLUMN coordinate_seq BIGINT NOT NULL DEFAULT 0 CHECK (coordinate_seq >= 0),
    ADD COLUMN coordinate_dirty BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN coordinate_lease_token TEXT NOT NULL DEFAULT '',
    ADD COLUMN coordinate_check_at TIMESTAMPTZ DEFAULT NULL;

CREATE INDEX recording_media_runs_coordinate_cloud_checks
    ON recording_media_runs (coordinate_check_at, id)
    WHERE coordinate_use_cloud_tasks AND coordinate_check_at IS NOT NULL;
