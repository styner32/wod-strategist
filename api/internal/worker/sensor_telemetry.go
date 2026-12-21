package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	gcs "cloud.google.com/go/storage"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/sensor"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type SensorProcessingRecord struct {
	SchemaVersion     int       `json:"schema_version"`
	RequestID         string    `json:"request_id"`
	CloudTaskID       string    `json:"cloud_task_id,omitempty"`
	ObjectName        string    `json:"object_name"`
	TargetGeneration  string    `json:"target_generation"`
	UploadExpiresAt   time.Time `json:"upload_expires_at"`
	SizeBytes         int64     `json:"size_bytes"`
	SHA256            string    `json:"sha256"`
	ExpectedSizeBytes int64     `json:"expected_size_bytes,omitempty"`
	ExpectedSHA256    string    `json:"expected_sha256,omitempty"`
	sensorExecutionState
	CalculationInputs struct {
		CalculationVersion int      `json:"calculation_version"`
		Age                *int     `json:"age,omitempty"`
		MaxHR              *int     `json:"max_hr,omitempty"`
		MaxHRSource        *string  `json:"max_hr_source,omitempty"`
		HasHRZones         bool     `json:"has_hr_zones"`
		RestingHR          *int     `json:"resting_hr,omitempty"`
		RestingHRSource    string   `json:"resting_hr_source,omitempty"`
		ENMORestG          *float64 `json:"enmo_rest_g,omitempty"`
		ENMORefG           *float64 `json:"enmo_ref_g,omitempty"`
		CalibrationVersion string   `json:"calibration_version,omitempty"`
	} `json:"calculation_inputs"`
}

// Only these keys change while processing. Merge them into sensor_processing
// so the upload identity and frozen calculation inputs survive every attempt.
type sensorExecutionState struct {
	LeaseToken     *string    `json:"lease_token"`
	LeaseStartedAt *time.Time `json:"lease_started_at"`
	Attempts       int        `json:"attempts"`
	RetryNotBefore *time.Time `json:"retry_not_before"`
	LastErrorCode  *string    `json:"last_error_code"`
}

func (s sensorExecutionState) executionJSON() string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

var retryBackoffs = []time.Duration{
	5 * time.Second,
	15 * time.Second,
	45 * time.Second,
	120 * time.Second,
}

func (w *Worker) handleSensorTelemetryTask(ctx context.Context, t *asynq.Task, cloud bool) error {
	var payload SensorTelemetryPayload
	if t == nil || json.Unmarshal(t.Payload(), &payload) != nil || payload.AnalysisResultID == 0 {
		return asynq.SkipRetry
	}
	if cloud && payload.CloudTaskID == "" {
		return asynq.SkipRetry
	}

	w.logger.Info("received sensor telemetry task",
		zap.Uint("analysis_result_id", payload.AnalysisResultID),
		zap.Uint("profile_id", payload.ProfileID),
		zap.String("request_id", payload.RequestID),
		zap.Int64("version", payload.Version))

	// Step 1: Short transaction to check and acquire lease
	var (
		row        db.AnalysisResult
		processing SensorProcessingRecord
		leaseToken string
	)

	claim := func(tx *gorm.DB) error {
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND archived_at IS NULL AND automatic_processing_cancelled_at IS NULL", payload.AnalysisResultID).
			First(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.ProfileID != payload.ProfileID || row.SensorVersion != payload.Version {
			return nil
		}
		if err := json.Unmarshal(row.SensorProcessing, &processing); err != nil {
			return fmt.Errorf("decode sensor processing record: %w", err)
		}
		if processing.RequestID != payload.RequestID || processing.CloudTaskID != payload.CloudTaskID {
			return nil
		}

		now := time.Now().UTC()
		switch row.SensorState {
		case db.SensorStatePending:
			if processing.RetryNotBefore != nil && now.Before(*processing.RetryNotBefore) {
				return nil
			}
		case db.SensorStateRunning:
			// An expired Cloud Tasks execution needs a new, explicit manual dispatch.
			if processing.CloudTaskID != "" || row.SensorNextAttemptAt == nil || !now.After(*row.SensorNextAttemptAt) {
				return nil
			}
		default:
			return nil
		}

		if processing.Attempts >= 5 {
			errCode := "MAX_ATTEMPTS_EXCEEDED"
			processing.LastErrorCode = &errCode
			return tx.Model(&row).Updates(map[string]any{
				"sensor_state":           db.SensorStateFailed,
				"sensor_processing":      gorm.Expr("sensor_processing || ?::jsonb", processing.executionJSON()),
				"sensor_next_attempt_at": nil,
				"updated_at":             now,
			}).Error
		}

		leaseToken = uuid.New().String()
		processing.Attempts++
		processing.LeaseToken = &leaseToken
		processing.LeaseStartedAt = &now
		nextAttempt := now.Add(60 * time.Second)
		return tx.Model(&row).Updates(map[string]any{
			"sensor_state":           db.SensorStateRunning,
			"sensor_processing":      gorm.Expr("sensor_processing || ?::jsonb", processing.executionJSON()),
			"sensor_next_attempt_at": &nextAttempt,
			"updated_at":             now,
		}).Error
	}
	err := w.withTaskClaim(ctx, cloud, func(owner *Worker) error {
		var parent db.AnalysisResult
		err := owner.DB.WithContext(ctx).Select("session_id, profile_id").First(&parent, payload.AnalysisResultID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return db.WithSessionAutomaticWork(ctx, owner.DB, parent.ProfileID, parent.SessionID, claim)
	})
	if err != nil || leaseToken == "" {
		return sessionWorkResult(ctx, err)
	}

	workCtx, done := w.bindSessionWorkContext(ctx, &sessionWorkGuard{
		database: w.DB, sessionID: row.SessionID, profileID: row.ProfileID, automatic: true,
	})
	defer done()
	err = w.scopedSessionWorker(workCtx).processSensorTelemetry(workCtx, &row, processing, leaseToken)
	return sessionWorkResult(workCtx, err)
}

func (w *Worker) processSensorTelemetry(ctx context.Context, row *db.AnalysisResult, processing SensorProcessingRecord, leaseToken string) error {
	// Step 2: Set execution context (max 120s) and heartbeat
	execCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()

	heartbeatDone := make(chan struct{})
	defer close(heartbeatDone)

	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-heartbeatDone:
				return
			case <-execCtx.Done():
				return
			case <-ticker.C:
				res := w.DB.Exec(`
					UPDATE analysis_results
					SET sensor_next_attempt_at = NOW() + INTERVAL '60 seconds',
					    updated_at = NOW()
					WHERE id = ?
					  AND sensor_version = ?
					  AND sensor_state = 'RUNNING'
					  AND archived_at IS NULL
					  AND automatic_processing_cancelled_at IS NULL
					  AND sensor_processing->>'lease_token' = ?
					  AND sensor_next_attempt_at > NOW()
				`, row.ID, row.SensorVersion, leaseToken)
				if res.Error != nil || res.RowsAffected == 0 {
					w.logger.Warn("heartbeat extension failed or lease expired",
						zap.Error(res.Error),
						zap.Int64("affected", res.RowsAffected))
					return
				}
			}
		}
	}()

	// Step 3: Read fixed generation object from GCS and process
	genInt, err := strconv.ParseInt(processing.TargetGeneration, 10, 64)
	if err != nil {
		return w.recordSensorFailure(row.ID, row.ProfileID, row.SensorVersion, leaseToken, processing, "INVALID_TARGET_GENERATION", false)
	}

	reader, err := w.StorageClient.NewReaderWithGeneration(execCtx, processing.ObjectName, genInt)
	if err != nil {
		if errors.Is(err, gcs.ErrObjectNotExist) {
			return w.recordSensorFailure(row.ID, row.ProfileID, row.SensorVersion, leaseToken, processing, "TARGET_GENERATION_NOT_FOUND", false)
		}
		// Temporary GCS error
		return w.recordSensorFailure(row.ID, row.ProfileID, row.SensorVersion, leaseToken, processing, "STORAGE_READ_ERROR", true)
	}
	defer reader.Close()

	// Older stored records used the worker's size_bytes/sha256 keys.
	if processing.ExpectedSHA256 == "" {
		processing.ExpectedSHA256 = processing.SHA256
	}
	if processing.ExpectedSizeBytes == 0 {
		processing.ExpectedSizeBytes = processing.SizeBytes
	}

	opts := sensor.ParseOptions{
		CalculationVersion: processing.CalculationInputs.CalculationVersion,
		ExpectedProfileID:  row.ProfileID,
		ExpectedSessionID:  row.SessionID,
		ExpectedSHA256:     processing.ExpectedSHA256,
		ExpectedSizeBytes:  processing.ExpectedSizeBytes,
		Age:                processing.CalculationInputs.Age,
		EstimatedMaxHR:     processing.CalculationInputs.MaxHR,
		RestingHR:          processing.CalculationInputs.RestingHR,
		RestingHRSource:    processing.CalculationInputs.RestingHRSource,
		ENMORestG:          processing.CalculationInputs.ENMORestG,
		ENMORefG:           processing.CalculationInputs.ENMORefG,
		CalibrationVersion: processing.CalculationInputs.CalibrationVersion,
	}

	timelineSource := sensor.TimelineSource{
		SensorVersion:        fmt.Sprintf("%d", row.SensorVersion),
		RequestID:            processing.RequestID,
		SourceGeneration:     processing.TargetGeneration,
		HRCalculationVersion: processing.CalculationInputs.CalculationVersion,
	}

	processingResult, err := sensor.ParseAndProcessWithTimeline(reader, opts, timelineSource)
	if err != nil {
		return w.recordSensorFailure(row.ID, row.ProfileID, row.SensorVersion, leaseToken, processing, "PARSE_FATAL_ERROR", false)
	}
	summaryResult := processingResult.Summary

	if !summaryResult.Quality.IsComplete {
		errCode := "QUALITY_CHECK_FAILED"
		if summaryResult.Quality.Status == "incomplete" {
			errCode = "INCOMPLETE_SENSOR_FILE"
		}
		return w.recordSensorFailure(row.ID, row.ProfileID, row.SensorVersion, leaseToken, processing, errCode, false)
	}

	// Enrich summary result with server-side identity
	summaryResult.Version = row.SensorVersion
	summaryResult.RequestID = processing.RequestID
	summaryResult.SourceGeneration = processing.TargetGeneration

	summaryJSON, err := json.Marshal(summaryResult)
	if err != nil {
		return w.recordSensorFailure(row.ID, row.ProfileID, row.SensorVersion, leaseToken, processing, "SUMMARY_SERIALIZATION_ERROR", false)
	}

	var timelineStr string
	timelineError := processingResult.TimelineError
	if processingResult.Timeline != nil {
		timelineJSON, err := json.Marshal(processingResult.Timeline)
		if err != nil {
			w.logger.Warn("timeline serialization error; saving error status in timeline", zap.Error(err))
			timelineError = err
		} else {
			timelineStr = string(timelineJSON)
		}
	}

	if timelineError != nil {
		w.logger.Warn("sensor timeline failed; preserving sensor summary", zap.Error(timelineError))
		// Marshal the error, rather than interpolating arbitrary text into JSON.
		failedJSON, _ := json.Marshal(struct {
			SchemaVersion int                   `json:"schema_version"`
			Status        string                `json:"status"`
			Error         string                `json:"error"`
			Source        sensor.TimelineSource `json:"source"`
		}{1, "failed", timelineError.Error(), timelineSource})
		timelineStr = string(failedJSON)
	}

	processing.LeaseToken = nil

	// Step 4: Conditional single UPDATE
	res := w.DB.Exec(`
		UPDATE analysis_results
		SET sensor_summary = ?::jsonb,
		    sensor_timeline = NULLIF(?::text, '')::jsonb,
		    sensor_state = 'COMPLETED',
		    sensor_next_attempt_at = NULL,
		    sensor_processing = sensor_processing || ?::jsonb,
		    updated_at = NOW()
		WHERE id = ?
		  AND profile_id = ?
		  AND sensor_version = ?
		  AND sensor_state = 'RUNNING'
		  AND archived_at IS NULL
					  AND automatic_processing_cancelled_at IS NULL
		  AND sensor_processing->>'request_id' = ?
		  AND sensor_processing->>'target_generation' = ?
		  AND sensor_processing->>'lease_token' = ?
		  AND sensor_next_attempt_at > NOW()
	`, string(summaryJSON), timelineStr, processing.executionJSON(), row.ID, row.ProfileID, row.SensorVersion, processing.RequestID, processing.TargetGeneration, leaseToken)

	if res.Error != nil {
		w.logger.Error("failed to commit sensor summary update", zap.Error(res.Error))
		return res.Error
	}

	if res.RowsAffected == 0 {
		w.logger.Warn("sensor summary conditional update matched 0 rows; superseded or lease expired",
			zap.Uint("id", row.ID),
			zap.Int64("version", row.SensorVersion),
			zap.String("lease_token", leaseToken))
		return nil
	}

	w.logger.Info("sensor telemetry processing completed successfully",
		zap.Uint("id", row.ID),
		zap.Int64("version", row.SensorVersion),
		zap.Float64("hr_bonus", summaryResult.HRBonus))

	if summaryResult.CalculationVersion == 3 &&
		summaryResult.Metrics.Hybrid != nil &&
		summaryResult.Metrics.Hybrid.ValidACCSeconds >= 120 &&
		summaryResult.Metrics.Hybrid.ENMOP95G != nil {
		w.maybePromoteProfileENMOCalibration(execCtx, row.ProfileID)
	}

	return nil
}

// maybePromoteProfileENMOCalibration promotes a profile from bootstrap chest ENMO constants
// to a fixed personal_chest_v1 calibration once at least 3 valid completed v3 sensor sessions
// (>= 120s valid ACC) exist. Past sessions retain their frozen CalculationInputs snapshot.
func (w *Worker) maybePromoteProfileENMOCalibration(ctx context.Context, profileID uint) {
	if profileID == 0 || w.DB == nil {
		return
	}
	if err := w.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return db.RecomputeProfileENMOCalibrationTx(ctx, tx, profileID, true)
	}); err != nil {
		w.logger.Warn("failed to promote sensor calibration", zap.Error(err))
	}
}

func (w *Worker) recordSensorFailure(id, profileID uint, version int64, leaseToken string, proc SensorProcessingRecord, errCode string, retryable bool) error {
	now := time.Now().UTC()
	proc.LastErrorCode = &errCode
	proc.LeaseToken = nil

	state := db.SensorStateFailed
	var nextAttempt *time.Time
	if retryable && proc.CloudTaskID == "" && proc.Attempts < 5 {
		backoffIdx := max(0, min(proc.Attempts-1, len(retryBackoffs)-1))
		at := now.Add(retryBackoffs[backoffIdx])
		nextAttempt = &at
		state = db.SensorStatePending
	}
	proc.RetryNotBefore = nextAttempt
	err := w.DB.Exec(`
		UPDATE analysis_results
		SET sensor_state = ?,
		    sensor_processing = sensor_processing || ?::jsonb,
		    sensor_next_attempt_at = ?,
		    updated_at = NOW()
		WHERE id = ?
		  AND profile_id = ?
		  AND sensor_version = ?
		  AND sensor_state = 'RUNNING'
		  AND archived_at IS NULL
		  AND automatic_processing_cancelled_at IS NULL
		  AND sensor_processing->>'lease_token' = ?
	`, state, proc.executionJSON(), nextAttempt, id, profileID, version, leaseToken).Error
	if err != nil {
		return err
	}
	w.logger.Warn("sensor processing failed",
		zap.Uint("id", id),
		zap.String("err_code", errCode),
		zap.String("sensor_state", state))
	return nil
}
