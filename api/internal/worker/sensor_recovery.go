package worker

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type SensorRecoveryManager struct {
	db          *gorm.DB
	queueClient QueueClient
	logger      *zap.Logger
}

func NewSensorRecoveryManager(db *gorm.DB, queueClient QueueClient, logger *zap.Logger) *SensorRecoveryManager {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &SensorRecoveryManager{
		db:          db,
		queueClient: recordingBaseQueue(queueClient),
		logger:      logger,
	}
}

// Start runs the recovery loop every interval (e.g. 10s), running once immediately on start.
func (m *SensorRecoveryManager) Start(ctx context.Context, interval time.Duration) {
	m.RunRecovery(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.RunRecovery(ctx)
		}
	}
}

// RunRecovery executes one pass of scanning and recovering pending/running/expired sensor tasks.
func (m *SensorRecoveryManager) RunRecovery(ctx context.Context) {
	if err := m.runRecovery(ctx); err != nil && ctx.Err() == nil {
		m.logger.Warn("Sensor recovery failed", zap.Error(err))
	}
}

func (m *SensorRecoveryManager) runRecovery(ctx context.Context) error {
	// 1. Expire overdue UPLOADING rows
	err1 := m.expireOverdueUploads(ctx)
	if ctx.Err() != nil {
		return errors.Join(err1, ctx.Err())
	}

	// Keep Redis retirement separate from the Cloud lookup budget and batch.
	var retireErr error
	if RedisQueueDisabled(m.queueClient) {
		retireErr = m.failRedisTasks(ctx)
	}
	return errors.Join(err1, retireErr, m.requeueOverdueTasks(ctx))
}

func (m *SensorRecoveryManager) failRedisTasks(ctx context.Context) error {
	// Lock and retire in one statement so a concurrent manual Cloud reservation
	// always wins. Preserve the upload metadata needed by sensor-reprocess.
	conn := m.db.WithContext(ctx)
	legacy := conn.Model(&db.AnalysisResult{}).Select("id").
		Where("archived_at IS NULL AND automatic_processing_cancelled_at IS NULL").
		Where("sensor_state IN ('PENDING', 'RUNNING') AND COALESCE(sensor_processing->>'cloud_task_id', '') = ''").
		Order("id").Limit(100).Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
	return conn.Model(&db.AnalysisResult{}).Where("id IN (?)", legacy).UpdateColumns(map[string]any{
		"sensor_state":           db.SensorStateFailed,
		"sensor_processing":      gorm.Expr(`jsonb_set(sensor_processing - 'lease_token' - 'lease_started_at' - 'retry_not_before' - 'last_error_msg', '{last_error_code}', to_jsonb(?::text))`, RedisQueueDisabledCode),
		"sensor_next_attempt_at": nil,
	}).Error
}

func (m *SensorRecoveryManager) expireOverdueUploads(ctx context.Context) error {
	now := time.Now().UTC()
	var rows []db.AnalysisResult

	err := m.db.WithContext(ctx).Select("id, session_id, sensor_version, sensor_next_attempt_at").
		Where("sensor_state = ? AND sensor_next_attempt_at IS NOT NULL AND sensor_next_attempt_at <= ? AND archived_at IS NULL AND automatic_processing_cancelled_at IS NULL",
			db.SensorStateUploading, now).
		Order("sensor_next_attempt_at, id").
		Limit(100).
		Find(&rows).Error
	if err != nil {
		m.logger.Error("failed to query overdue uploading rows", zap.Error(err))
		return err
	}

	var errs []error
	for _, r := range rows {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		var updated bool
		err := m.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// A new upload can reuse the same analysis row between the scan and lock.
			var locked db.AnalysisResult
			err := tx.Select("id").Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
				Where("id = ? AND sensor_state = ? AND archived_at IS NULL AND automatic_processing_cancelled_at IS NULL", r.ID, db.SensorStateUploading).
				Where("sensor_version = ? AND sensor_next_attempt_at = ?", r.SensorVersion, r.SensorNextAttemptAt).
				First(&locked).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := tx.Model(&locked).Updates(map[string]any{
				"sensor_state":           db.SensorStateExpired,
				"sensor_next_attempt_at": nil,
				"updated_at":             now,
			}).Error; err != nil {
				return err
			}
			updated = true
			return nil
		})
		if err != nil {
			m.logger.Error("failed to expire sensor upload", zap.Uint("id", r.ID), zap.Error(err))
			errs = append(errs, err)
		} else if updated {
			m.logger.Info("marked expired sensor upload", zap.Uint("id", r.ID), zap.String("session_id", r.SessionID))
		}
	}
	return errors.Join(errs...)
}

type overdueSensorTask struct {
	ID            uint
	SensorState   string
	CloudTaskID   string
	SensorVersion int64
	NextAttemptAt time.Time
}

func (m *SensorRecoveryManager) requeueOverdueTasks(ctx context.Context) error {
	now := time.Now().UTC()
	// Exclude undeliverable legacy rows before they consume the entire batch.
	includeRedis := m.queueClient != nil && !RedisQueueDisabled(m.queueClient)

	var overdue []overdueSensorTask
	// Find candidate IDs (PENDING overdue, or RUNNING expired)
	// Respect retry_not_before: if retry_not_before exists, it must be <= now.
	err := m.db.WithContext(ctx).Raw(`
		SELECT id, sensor_state, sensor_version, sensor_next_attempt_at AS next_attempt_at,
		       COALESCE(sensor_processing->>'cloud_task_id', '') AS cloud_task_id
		FROM analysis_results
		WHERE archived_at IS NULL AND automatic_processing_cancelled_at IS NULL
		  AND (? OR COALESCE(sensor_processing->>'cloud_task_id', '') <> '')
		  AND (
		    (sensor_state = 'PENDING'
		     AND sensor_next_attempt_at IS NOT NULL
		     AND sensor_next_attempt_at <= ?
		     AND (sensor_processing->>'retry_not_before' IS NULL
		          OR (sensor_processing->>'retry_not_before')::timestamptz <= ?))
		    OR
		    (sensor_state = 'RUNNING'
		     AND sensor_next_attempt_at IS NOT NULL
		     AND sensor_next_attempt_at <= ?)
		  )
		ORDER BY sensor_next_attempt_at, id
		LIMIT 100
	`, includeRedis, now, now, now).Scan(&overdue).Error

	if err != nil {
		m.logger.Error("failed to query candidate recovery tasks", zap.Error(err))
		return err
	}

	var errs []error
	for _, candidate := range overdue {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if candidate.CloudTaskID != "" {
			err = m.reconcileCloudSensorTask(ctx, candidate)
		} else {
			err = m.recoverSingleTask(ctx, candidate.ID)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Check queue state without holding a DB connection. Re-check the observed
// dispatch and lease deadline when updating: the task may have started or a
// manual request may have superseded it during the lookup.
func (m *SensorRecoveryManager) reconcileCloudSensorTask(ctx context.Context, candidate overdueSensorTask) error {
	row := m.db.WithContext(ctx).Model(&db.AnalysisResult{}).
		Where("id = ? AND sensor_version = ? AND sensor_state = ? AND sensor_next_attempt_at = ?",
			candidate.ID, candidate.SensorVersion, candidate.SensorState, candidate.NextAttemptAt).
		Where("sensor_processing->>'cloud_task_id' = ? AND archived_at IS NULL AND automatic_processing_cancelled_at IS NULL", candidate.CloudTaskID)

	errCode := "CLOUD_TASK_LEASE_EXPIRED"
	if candidate.SensorState == db.SensorStatePending {
		router, _ := m.queueClient.(*RoutingQueueClient)
		lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		exists, lookupErr := router.CloudTaskExists(lookupCtx, TypeSensorTelemetry, candidate.CloudTaskID)
		cancel()
		if exists || lookupErr != nil {
			if lookupErr != nil {
				m.logger.Warn("cannot verify pending sensor Cloud Task", zap.String("task_id", candidate.CloudTaskID), zap.Error(lookupErr))
			}
			err := row.UpdateColumn("sensor_next_attempt_at", time.Now().UTC().Add(SensorCloudTaskCheckDelay)).Error
			if err != nil {
				m.logger.Error("could not defer sensor Cloud Task lookup", zap.Uint("id", candidate.ID), zap.Error(err))
			}
			return errors.Join(lookupErr, err)
		}
		errCode = "CLOUD_TASK_NOT_FOUND"
	}
	if err := row.Updates(map[string]any{
		"sensor_state":           db.SensorStateFailed,
		"sensor_processing":      gorm.Expr(`jsonb_set(sensor_processing - 'lease_token' - 'lease_started_at' - 'retry_not_before', '{last_error_code}', to_jsonb(?::text))`, errCode),
		"sensor_next_attempt_at": nil,
	}).Error; err != nil {
		m.logger.Error("could not mark overdue sensor Cloud Task failed", zap.Uint("id", candidate.ID), zap.Error(err))
		return err
	}
	return nil
}

func (m *SensorRecoveryManager) recoverSingleTask(ctx context.Context, id uint) error {
	now := time.Now().UTC()
	tx := m.db.WithContext(ctx).Begin()
	defer tx.Rollback()

	var row db.AnalysisResult
	err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
		Where("id = ? AND archived_at IS NULL AND automatic_processing_cancelled_at IS NULL", id).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil // locked by another worker or not found
	}
	if err != nil {
		return err
	}

	if row.SensorNextAttemptAt == nil || row.SensorNextAttemptAt.After(now) || (row.SensorState != db.SensorStatePending && row.SensorState != db.SensorStateRunning) {
		return nil
	}

	var proc SensorProcessingRecord
	if err := json.Unmarshal([]byte(row.SensorProcessing), &proc); err != nil {
		m.logger.Error("corrupt processing record during recovery", zap.Uint("id", row.ID), zap.Error(err))
		return err
	}

	if proc.CloudTaskID != "" || (proc.RetryNotBefore != nil && now.Before(*proc.RetryNotBefore)) {
		return nil
	}

	// Invalidate any stale lease token
	proc.LeaseToken = nil
	nextAttempt := now.Add(60 * time.Second)

	if err := tx.Model(&row).Updates(map[string]any{
		"sensor_state":           db.SensorStatePending,
		"sensor_processing":      gorm.Expr("sensor_processing || ?::jsonb", proc.executionJSON()),
		"sensor_next_attempt_at": &nextAttempt,
		"updated_at":             now,
	}).Error; err != nil {
		return err
	}

	if err := tx.Commit().Error; err != nil {
		return err
	}

	// Enqueue to asynq sensor queue
	task, err := NewSensorTelemetryTask(row.ID, row.ProfileID, proc.RequestID, row.SensorVersion)
	if err != nil {
		m.logger.Error("failed to create sensor task during recovery", zap.Error(err))
		return err
	}

	if err := db.WithSessionAutomaticWork(ctx, m.db, row.ProfileID, row.SessionID, func(tx *gorm.DB) error {
		enqueue := m.queueClient.Enqueue
		if router, ok := m.queueClient.(*RoutingQueueClient); ok {
			// This dispatch was admitted before sensor routing switched to Cloud Tasks.
			enqueue = router.enqueueFallback
		}
		_, err := enqueue(task, asynq.Queue(SensorQueueName), asynq.MaxRetry(0))
		return err
	}); err != nil {
		if errors.Is(err, db.ErrSessionWorkCancelled) {
			return nil
		}
		m.logger.Warn("failed to enqueue sensor task during recovery (will be retried on next scan)", zap.Error(err))
		return err
	}

	m.logger.Info("recovered and reenqueued sensor task",
		zap.Uint("id", row.ID),
		zap.String("session_id", row.SessionID),
		zap.Int64("version", row.SensorVersion))
	return nil
}
