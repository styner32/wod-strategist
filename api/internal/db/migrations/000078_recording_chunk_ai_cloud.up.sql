-- Existing chunks stay on Redis. Only a worker claim records execution evidence.
ALTER TABLE recording_chunks
    ADD COLUMN ai_use_cloud_tasks BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN ai_execution_backend TEXT NOT NULL DEFAULT ''
        CHECK (ai_execution_backend IN ('', 'redis', 'cloud_tasks')),
    ADD COLUMN ai_dispatch_version BIGINT NOT NULL DEFAULT 1 CHECK (ai_dispatch_version > 0),
    ADD COLUMN ai_attempts INTEGER NOT NULL DEFAULT 0 CHECK (ai_attempts >= 0),
    ADD COLUMN ai_next_attempt_at TIMESTAMPTZ DEFAULT NULL,
    ADD COLUMN ai_check_at TIMESTAMPTZ DEFAULT NULL;

CREATE INDEX recording_chunks_ai_cloud_checks
    ON recording_chunks (ai_check_at, id)
    WHERE ai_use_cloud_tasks AND ai_check_at IS NOT NULL;
