ALTER TABLE analysis_results
    ADD COLUMN injury_processing jsonb NOT NULL DEFAULT '{}'::jsonb;

-- Limit the recovery scan to outstanding deliveries and analyses.
CREATE INDEX idx_analysis_results_injury_open
    ON analysis_results (id)
    WHERE injury_processing->>'status' IN ('pending', 'running');
