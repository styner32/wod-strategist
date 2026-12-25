DROP INDEX IF EXISTS idx_analysis_results_injury_open;
ALTER TABLE analysis_results DROP COLUMN IF EXISTS injury_processing;
