ALTER TABLE analysis_results
    ADD COLUMN hardsub_processing jsonb NOT NULL DEFAULT '{}'::jsonb;

-- Limit the recovery scan to outstanding deliveries and encodes.
CREATE INDEX idx_analysis_results_hardsub_open
    ON analysis_results (id)
    WHERE hardsub_processing->>'status' IN ('pending', 'running');
