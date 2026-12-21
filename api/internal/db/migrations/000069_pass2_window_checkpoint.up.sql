ALTER TABLE analysis_video_preparations
    ADD COLUMN pass2_checkpoint JSONB NOT NULL DEFAULT '{}'::jsonb
    CHECK (jsonb_typeof(pass2_checkpoint) = 'object');
