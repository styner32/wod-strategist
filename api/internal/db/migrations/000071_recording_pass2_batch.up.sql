ALTER TABLE analysis_video_preparations
    ADD COLUMN pass2_batch JSONB DEFAULT NULL
    CHECK (jsonb_typeof(pass2_batch) = 'object'),
    ADD COLUMN pass2_cleanup JSONB DEFAULT NULL
    CHECK (jsonb_typeof(pass2_cleanup) = 'array');

CREATE INDEX analysis_video_preparations_pass2_batch_idx
    ON analysis_video_preparations (run_id)
    WHERE pass2_batch IS NOT NULL OR pass2_cleanup IS NOT NULL;
