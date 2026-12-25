DO $$
BEGIN
    -- Keep new reservations out until the two-slot constraint is in place.
    LOCK TABLE recording_media_runs IN ACCESS EXCLUSIVE MODE;

    IF EXISTS (
        SELECT 1 FROM recording_media_runs
        WHERE state IN ('MERGING', 'PREPARING_ANALYSIS') AND merge_job_slot > 2
    ) THEN
        RAISE EXCEPTION 'Cannot roll back until active media jobs release slots 3 and 4';
    END IF;

    UPDATE recording_media_runs
        SET merge_job_slot = 0
        WHERE merge_job_slot > 2;

    ALTER TABLE recording_media_runs
        DROP CONSTRAINT IF EXISTS recording_media_runs_merge_job_slot_check,
        ADD CONSTRAINT recording_media_runs_merge_job_slot_check CHECK (merge_job_slot BETWEEN 0 AND 2);
END;
$$;
