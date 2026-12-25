package worker

import (
	"context"
	"errors"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Each window has a distinct delivery, even when several workers refill the
// same wave. Reserve its name before CreateTask and release the DB connection.
func (w *Worker) dispatchCloudSegments(ctx context.Context, run db.RecordingMediaRun, p VideoAnalysisPayload, plan *pass2BatchState, id string) error {
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	for _, index := range plan.segmentWave() {
		if _, started := plan.StartedSegments[index]; started || !plan.SegmentCheckAt[index].IsZero() {
			continue
		}
		checkAt := time.Now().UTC().Add(recordingCloudCheckDelay)
		reserved, err := w.updateSegmentCheck(ctx, run, p.AnalysisPreparationID, index, time.Time{}, checkAt)
		if err != nil {
			return err
		}
		if !reserved {
			continue
		}
		p.Pass2WindowIndex = &index
		taskID := segmentTaskID(id, index)
		_, err = router.enqueueCloudTaskContext(ctx, asynq.NewTask(TypeRecordingPass2Segment, recordingJSON(p)),
			asynq.TaskID(taskID), asynq.Timeout(recordingSegmentTimeout), asynq.MaxRetry(0))
		if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) || errors.Is(err, context.Canceled) || IsUncertainEnqueueError(err) {
			continue
		}
		w.logger.Warn("Pass 2 segment dispatch rejected", zap.String("task_id", taskID), zap.Error(err))
		saveCtx, cancel := recordingCleanupContext(ctx, 10*time.Second)
		defer cancel()
		_, err = w.updateSegmentCheck(saveCtx, run, p.AnalysisPreparationID, index, checkAt, time.Time{})
		return err
	}
	return nil
}

func (w *Worker) checkCloudSegment(ctx context.Context, run db.RecordingMediaRun, prepID uint, index int, checkAt time.Time, taskID string) error {
	router, _ := recordingBaseQueue(w.QueueClient).(*RoutingQueueClient)
	lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	exists, err := router.CloudTaskExists(lookupCtx, TypeRecordingPass2Segment, taskID)
	cancel()
	if err != nil {
		w.logger.Warn("Pass 2 segment lookup failed", zap.String("task_id", taskID), zap.Error(err))
	}
	var next time.Time
	if exists || err != nil {
		next = time.Now().UTC().Add(recordingCloudCheckDelay)
	}
	_, updateErr := w.updateSegmentCheck(ctx, run, prepID, index, checkAt, next)
	if isPermanentCloudTaskLookupError(err) {
		return errors.Join(err, updateErr)
	}
	return updateErr
}

// A zero previous time reserves a new window. A zero next time means a
// confirmed loss. Re-read the plan under the claim lock so a late response
// cannot overwrite a sibling's checkpoint or stop a newly claimed window.
func (w *Worker) updateSegmentCheck(ctx context.Context, run db.RecordingMediaRun, prepID uint, index int, previous, next time.Time) (bool, error) {
	updated := false
	err := db.WithSessionAutomaticWork(ctx, w.DB, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		var current db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, run.ID).Error; err != nil {
			return err
		}
		if current.State != recordingCloudSegmentsState || current.DispatchVersion != run.DispatchVersion {
			return nil
		}
		var prep db.AnalysisVideoPreparation
		if err := tx.Where("id = ? AND run_id = ? AND state = 'READY'", prepID, run.ID).First(&prep).Error; err != nil {
			return err
		}
		plan, err := loadRecordingPass2(prep)
		if err != nil {
			return err
		}
		if !plan.canClaimSegment(index) || !plan.SegmentCheckAt[index].Equal(previous) {
			return nil
		}
		if next.IsZero() {
			return w.stopRecordingSegmentsTx(ctx, tx, current, prep.ID, plan)
		}
		if plan.SegmentCheckAt == nil {
			plan.SegmentCheckAt = make(map[int]time.Time)
		}
		plan.SegmentCheckAt[index] = next
		updated = true
		return tx.Model(&prep).UpdateColumn("pass2_batch", recordingJSON(plan)).Error
	})
	return updated, err
}
