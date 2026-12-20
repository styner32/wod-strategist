DROP INDEX IF EXISTS idx_analysis_results_hardsub_open;
ALTER TABLE analysis_results DROP COLUMN IF EXISTS hardsub_processing;
