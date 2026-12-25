-- Add Cloud Tasks chunk analysis retry tracking columns separately because
-- migration 000078 was already applied to dev before these columns were added.
ALTER TABLE recording_chunks
    ADD COLUMN IF NOT EXISTS ai_attempts INTEGER NOT NULL DEFAULT 0 CHECK (ai_attempts >= 0),
    ADD COLUMN IF NOT EXISTS ai_next_attempt_at TIMESTAMPTZ DEFAULT NULL;
