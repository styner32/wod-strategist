ALTER TABLE recording_chunks
    DROP COLUMN IF EXISTS ai_next_attempt_at,
    DROP COLUMN IF EXISTS ai_attempts;
