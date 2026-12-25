package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func segmentTaskID(analysisID string, index int) string {
	return fmt.Sprintf("%s:segment:%d", analysisID, index)
}

func (plan *pass2BatchState) segmentWave() []int {
	return plan.Sync[:min(len(plan.Sync), maxConcurrentSegmentAnalyses)]
}

func (plan *pass2BatchState) canClaimSegment(index int) bool {
	_, started := plan.StartedSegments[index]
	return !started && !plan.StopSegments && len(plan.Jobs) == 0 && slices.Contains(plan.segmentWave(), index)
}

// A failed sibling must not delete the shared upload or enable manual retry
// while another worker can still return a paid observation.
func (plan *pass2BatchState) hasLiveSegment() bool {
	for _, started := range plan.StartedSegments {
		if time.Since(started) <= recordingSegmentTimeout+time.Minute {
			return true
		}
	}
	return false
}

// The session and run are already locked. Each window has its own claim, so
// workers can do paid work in parallel without holding a DB connection.
func claimRecordingSegment(tx *gorm.DB, p VideoAnalysisPayload, run db.RecordingMediaRun, prep *db.AnalysisVideoPreparation) error {
	plan, err := loadRecordingPass2(*prep)
	if err != nil {
		return err
	}
	index := *p.Pass2WindowIndex
	if !plan.canClaimSegment(index) {
		return errRecordingMediaStale
	}
	backend := "redis"
	if run.State == recordingCloudSegmentsState {
		if plan.SegmentCheckAt[index].IsZero() {
			return errRecordingMediaStale
		}
		delete(plan.SegmentCheckAt, index)
		backend = "cloud_tasks"
	}
	if run.Pass2SegmentExecutionBackend == "" {
		if err := tx.Model(&run).UpdateColumn("pass2_segment_execution_backend", backend).Error; err != nil {
			return err
		}
	}
	if plan.StartedSegments == nil {
		plan.StartedSegments = make(map[int]time.Time)
	}
	plan.StartedSegments[index] = time.Now().UTC()
	prep.Pass2Batch = db.NullableJSONDocument(recordingJSON(plan))
	return updatePass2Preparation(tx, p, map[string]any{"pass2_batch": prep.Pass2Batch})
}

func (w *Worker) executeRecordingSegment(ctx context.Context, p VideoAnalysisPayload, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation) error {
	current := func(checkCtx context.Context) (bool, error) {
		var n int64
		err := w.DB.WithContext(checkCtx).Model(&db.RecordingMediaRun{}).
			Where("id = ? AND state = ? AND dispatch_version = ?", run.ID, run.State, run.DispatchVersion).
			Count(&n).Error
		return n == 1, err
	}
	// Claim already checked the automatic session fence. Recheck before the
	// paid call using the pool, after releasing the claim connection.
	workCtx, cancel := w.bindSessionWorkContext(ctx, &sessionWorkGuard{
		database: w.DB, sessionID: run.SessionID, profileID: run.ProfileID,
		automatic: true, stillCurrent: current,
	})
	defer cancel()
	plan, err := loadRecordingPass2(prep)
	if err != nil {
		return err
	}
	index := *p.Pass2WindowIndex
	p.WorkoutType, p.WODDescription = plan.WorkoutType, plan.WODDescription
	items, err := w.preparePass2Windows(workCtx, p, plan.Upload, plan.Windows[index:index+1], plan.NewWOD)
	if err == nil && items[0].checkpointKey != plan.Keys[index] {
		err = fmt.Errorf("Pass 2 window %d inputs changed", index)
	}
	if err == nil {
		err = checkSessionWork(workCtx)
	}
	var result gemini.BatchSegmentResult
	if err == nil {
		items[0].index = index
		result = w.observePass2Segment(workCtx, p, items[0], len(plan.Windows))
		if result.Err != nil && (workCtx.Err() != nil || errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, context.DeadlineExceeded)) {
			err = result.Err
		} else if result.Err != nil {
			// Preserve partial analysis: a failed observation becomes an explicit
			// coverage gap. A lost worker, unlike a returned error, is ambiguous.
			w.logger.Warn("Pass 2 segment failed", zap.String("session_id", run.SessionID), zap.Int("index", index), zap.Error(result.Err))
		}
	}
	return w.completeRecordingSegment(ctx, p, result, err)
}

// Reload the plan under the same lock as claim. Merge only the current
// window's result so concurrent siblings never overwrite each other's work.
func (w *Worker) completeRecordingSegment(ctx context.Context, p VideoAnalysisPayload, result gemini.BatchSegmentResult, executionErr error) error {
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	index := *p.Pass2WindowIndex
	var run db.RecordingMediaRun
	var prep db.AnalysisVideoPreparation
	dispatch := false
	err := db.WithSessionAutomaticWork(persistCtx, w.DB, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND state IN ? AND dispatch_version = ?", p.MediaRunID, []string{recordingSegmentsState, recordingCloudSegmentsState}, p.MediaDispatchVersion).
			First(&run).Error; err != nil {
			return err
		}
		if err := tx.First(&prep, p.AnalysisPreparationID).Error; err != nil {
			return err
		}
		plan, err := loadRecordingPass2(prep)
		if err != nil {
			return err
		}
		if _, started := plan.StartedSegments[index]; !started {
			return errRecordingMediaStale
		}
		delete(plan.StartedSegments, index)
		if executionErr != nil {
			plan.StopSegments = true
		}
		updates := make(map[string]any)
		if result.Err == nil && strings.TrimSpace(result.Analysis) != "" {
			texts := map[string]string{plan.Keys[index]: result.Analysis}
			updates["pass2_checkpoint"] = gorm.Expr("pass2_checkpoint || ?::jsonb", recordingJSON(texts))
		}
		plan.Sync = slices.DeleteFunc(plan.Sync, func(i int) bool { return i == index })
		prep.Pass2Batch = db.NullableJSONDocument(recordingJSON(plan))
		updates["pass2_batch"] = prep.Pass2Batch
		if err := updatePass2Preparation(tx, p, updates); err != nil {
			return err
		}
		if plan.StopSegments {
			if plan.hasLiveSegment() {
				return nil
			}
			return w.failRecordingAnalysisTx(persistCtx, tx, run, prep.ID, executionErr)
		}
		if len(plan.Sync) > 0 {
			dispatch = len(plan.Sync) >= maxConcurrentSegmentAnalyses
			return nil
		}
		dispatch = true
		run.State = w.nextRecordingStage(run, recordingFinalizeState)
		run.DispatchVersion++
		return tx.Model(&run).Updates(map[string]any{"state": run.State, "dispatch_version": run.DispatchVersion}).Error
	})
	if recordingMediaIgnored(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if executionErr != nil {
		return fmt.Errorf("execute Pass 2 window %d: %v: %w", index, executionErr, asynq.SkipRetry)
	}
	if dispatch {
		w.dispatchRecordingContinuation(ctx, p, run, prep, nil)
	}
	return nil
}

// A missing, unclaimed delivery is safe to reconstruct. Once claimed, a
// window might already have been billed. Never issue it again automatically.
func (w *Worker) recoverRecordingSegments(ctx context.Context, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation) error {
	plan, err := loadRecordingPass2(prep)
	if err != nil || len(plan.Sync) == 0 || len(plan.Jobs) != 0 || plan.StopSegments {
		if plan != nil && plan.StopSegments && plan.hasLiveSegment() {
			return nil
		}
		return w.stopRecordingSegments(ctx, run, prep, plan)
	}
	id := recordingAnalysisTaskID(run.ID, prep.ID, run.DispatchVersion)
	missing := false
	for _, index := range plan.segmentWave() {
		if started, ok := plan.StartedSegments[index]; ok {
			if time.Since(started) > recordingSegmentTimeout+time.Minute {
				return w.stopRecordingSegments(ctx, run, prep, plan)
			}
			continue
		}
		if run.State == recordingCloudSegmentsState {
			checkAt := plan.SegmentCheckAt[index]
			if checkAt.IsZero() {
				missing = true
			} else if !checkAt.After(time.Now()) {
				if err := w.checkCloudSegment(ctx, run, prep.ID, index, checkAt, segmentTaskID(id, index)); err != nil {
					return err
				}
			}
			continue
		}
		if w.QueueInspector == nil {
			return errors.New("segment recovery requires a queue inspector")
		}
		info, err := w.QueueInspector.GetTaskInfo(RecordingPass2QueueName, segmentTaskID(id, index))
		if err != nil && !errors.Is(err, asynq.ErrTaskNotFound) && !errors.Is(err, asynq.ErrQueueNotFound) {
			return err
		}
		if info == nil {
			missing = true
		} else if info.State == asynq.TaskStateArchived || info.State == asynq.TaskStateCompleted {
			return w.stopRecordingSegments(ctx, run, prep, plan)
		}
	}
	if !missing {
		return nil
	}
	var payload VideoAnalysisPayload
	if err := json.Unmarshal(run.Payload, &payload); err != nil {
		return err
	}
	return w.enqueueRecordingAnalysis(ctx, payload, run, prep, nil)
}

func (w *Worker) stopRecordingSegments(ctx context.Context, run db.RecordingMediaRun, prep db.AnalysisVideoPreparation, plan *pass2BatchState) error {
	return db.WithSessionAutomaticWork(ctx, w.DB, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
		var current db.RecordingMediaRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, run.ID).Error; err != nil {
			return err
		}
		if current.State != run.State || current.DispatchVersion != run.DispatchVersion {
			return nil
		}
		var latest db.AnalysisVideoPreparation
		if err := tx.Select("pass2_batch").First(&latest, prep.ID).Error; err != nil {
			return err
		}
		// A claim or checkpoint landed after the inspector snapshot. The
		// next sweep will evaluate the new plan.
		if !bytes.Equal(latest.Pass2Batch, prep.Pass2Batch) {
			return nil
		}
		return w.stopRecordingSegmentsTx(ctx, tx, current, prep.ID, plan)
	})
}

func (w *Worker) stopRecordingSegmentsTx(ctx context.Context, tx *gorm.DB, run db.RecordingMediaRun, prepID uint, plan *pass2BatchState) error {
	if plan != nil && plan.hasLiveSegment() {
		plan.StopSegments = true
		return tx.Model(&db.AnalysisVideoPreparation{}).Where("id = ?", prepID).
			UpdateColumn("pass2_batch", recordingJSON(plan)).Error
	}
	return w.failRecordingAnalysisTx(ctx, tx, run, prepID, nil)
}
