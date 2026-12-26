package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/run/v2"
	"gorm.io/gorm"
)

const (
	mergeJobStartTimeout = 5 * time.Minute
	maxMergeJobSlots     = 4
)

// RunMergeJob is the single-execution entry point. A delayed container can
// never take over a newer manual retry with the same recording ID.
func (w *Worker) RunMergeJob(ctx context.Context, runID uint, dispatchVersion int64) error {
	if runID == 0 || dispatchVersion <= 0 {
		return errors.New("missing merge job reservation")
	}
	p := recordingMediaTask{RunID: runID, DispatchVersion: dispatchVersion}
	return w.executeRecordingMerge(ctx, p)
}

// jobs.run has no caller-assigned execution ID. Commit the slot before the RPC
// and never repeat an uncertain launch. The Job must claim it before the deadline.
func (w *Worker) dispatchMergeJob(ctx context.Context, recording db.RecordingMediaRun) error {
	if recording.MergeJobSlot > 0 {
		if recording.NextAttemptAt != nil && time.Now().Before(*recording.NextAttemptAt) {
			return nil
		}
		return w.failPendingMergeJob(ctx, recording, "영상 병합 작업이 시작되지 않았습니다.")
	}
	if w.MergeJobClient == nil || w.MergeJobName == "" {
		w.logger.Error("Missing Cloud Run merge job configuration", zap.Uint("run_id", recording.ID))
		return w.failPendingMergeJob(ctx, recording, "영상 병합 작업을 시작하지 못했습니다.")
	}

	var reserved bool
	err := w.withSessionPublication(ctx, recording.ProfileID, recording.SessionID, func(tx *gorm.DB) error {
		slot, err := availableMediaJobSlot(tx)
		if err != nil || slot == 0 {
			return err
		}
		now := time.Now().UTC()
		result := pendingMergeJob(tx, recording).
			Where("next_attempt_at IS NULL OR next_attempt_at <= ?", now).
			Updates(map[string]any{"merge_job_slot": slot, "next_attempt_at": now.Add(mergeJobStartTimeout)})
		reserved = result.RowsAffected == 1
		recording.MergeJobSlot = slot
		return result.Error
	})
	if err != nil || !reserved {
		return err
	}

	override := &run.GoogleCloudRunV2ContainerOverride{
		Name: "merge",
		Env: []*run.GoogleCloudRunV2EnvVar{
			{Name: "MERGE_RUN_ID", Value: strconv.FormatUint(uint64(recording.ID), 10)},
			{Name: "MERGE_DISPATCH_VERSION", Value: strconv.FormatInt(recording.DispatchVersion, 10)},
		},
	}
	log := w.logger.With(zap.Uint("run_id", recording.ID), zap.String("session_id", recording.SessionID),
		zap.Int64("dispatch_version", recording.DispatchVersion), zap.Int("merge_job_slot", recording.MergeJobSlot))
	if err := w.launchMediaJob(ctx, w.MergeJobName, override, log); err != nil {
		return w.failPendingMergeJob(ctx, recording, "영상 병합 작업을 시작하지 못했습니다.")
	}
	return nil
}

func pendingMergeJob(tx *gorm.DB, recording db.RecordingMediaRun) *gorm.DB {
	return tx.Model(&db.RecordingMediaRun{}).
		Where("id = ? AND version = ? AND dispatch_version = ?", recording.ID, db.RecordingMediaVersion, recording.DispatchVersion).
		Where("state = 'MERGING' AND merge_backend = ? AND merge_job_slot = ? AND lease_token = ''",
			db.MergeBackendCloudRunJobs, recording.MergeJobSlot)
}

func (w *Worker) failPendingMergeJob(ctx context.Context, recording db.RecordingMediaRun, message string) error {
	saveCtx, cancel := recordingCleanupContext(ctx, 10*time.Second)
	defer cancel()
	var failed bool
	err := db.WithSessionAutomaticWork(saveCtx, w.DB, recording.ProfileID, recording.SessionID, func(tx *gorm.DB) error {
		result := pendingMergeJob(tx, recording).Updates(map[string]any{
			"state": "FAILED", "failed_stage": "merge", "safe_error": message,
			"merge_job_slot": 0, "next_attempt_at": nil, "dispatch_version": gorm.Expr("dispatch_version + 1"),
			"coordinate_dirty": false,
		})
		failed = result.RowsAffected == 1
		return result.Error
	})
	if err != nil || !failed {
		return err
	}
	return w.persistRecordingMediaFailure(saveCtx, recording.ID)
}

// Both media Jobs share the same connection budget. Keep the transaction lock
// until the caller persists its slot. A zero slot means all slots are busy.
func availableMediaJobSlot(tx *gorm.DB) (int, error) {
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('media:merge:slots', 0))").Error; err != nil {
		return 0, err
	}
	var slot int
	err := tx.Raw(`
		SELECT candidate FROM generate_series(1, ?) AS candidate
		WHERE NOT EXISTS (
			SELECT 1 FROM recording_media_runs
			WHERE state IN ('MERGING', 'PREPARING_ANALYSIS') AND merge_job_slot = candidate
		)
		ORDER BY candidate LIMIT 1`, maxMergeJobSlots).Scan(&slot).Error
	return slot, err
}

// Only a definite rejection can release the reservation immediately.
// An ambiguous launch must wait for the container to claim it or time out.
func (w *Worker) launchMediaJob(ctx context.Context, name string, override *run.GoogleCloudRunV2ContainerOverride, log *zap.Logger) error {
	request := &run.GoogleCloudRunV2RunJobRequest{
		Overrides: &run.GoogleCloudRunV2Overrides{
			ContainerOverrides: []*run.GoogleCloudRunV2ContainerOverride{override},
		},
	}
	launchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	op, err := w.MergeJobClient.Projects.Locations.Jobs.Run(name, request).Context(launchCtx).Do()
	log = log.With(zap.String("job", name))
	if err != nil {
		var apiErr *googleapi.Error
		if !errors.As(err, &apiErr) || apiErr.Code >= 500 || apiErr.Code == http.StatusRequestTimeout {
			log.Warn("Media job launch uncertain, awaiting claim", zap.Error(err))
			return nil
		}
	} else if op.Error != nil {
		err = fmt.Errorf("media job operation failed with code %d: %s", op.Error.Code, op.Error.Message)
	} else {
		log.Info("Media job dispatched", zap.String("operation", op.Name))
		return nil
	}
	log.Error("Media job rejected", zap.Error(err))
	return err
}
