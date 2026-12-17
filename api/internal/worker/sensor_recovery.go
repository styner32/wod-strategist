package worker

import (
	"context"
	"encoding/json"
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
		queueClient: queueClient,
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
	// 1. Expire overdue UPLOADING rows
	m.expireOverdueUploads(ctx)

	// 2. Scan and requeue overdue PENDING or expired RUNNING tasks
	m.requeueOverdueTasks(ctx)
}

func (m *SensorRecoveryManager) expireOverdueUploads(ctx context.Context) {
	now := time.Now().UTC()
	var rows []db.AnalysisResult

	err := m.db.WithContext(ctx).
		Where("sensor_state = ? AND sensor_next_attempt_at IS NOT NULL AND sensor_next_attempt_at <= ? AND archived_at IS NULL AND automatic_processing_cancelled_at IS NULL",
			db.SensorStateUploading, now).
		Limit(100).
		Find(&rows).Error
	if err != nil {
		m.logger.Error("failed to query overdue uploading rows", zap.Error(err))
		return
	}

	for _, r := range rows {
		var updated bool
		err := m.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var locked db.AnalysisResult
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
				Where("id = ? AND sensor_state = ? AND archived_at IS NULL AND automatic_processing_cancelled_at IS NULL", r.ID, db.SensorStateUploading).
				First(&locked).Error; err != nil {
				return nil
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
		if err == nil && updated {
			m.logger.Info("marked expired sensor upload", zap.Uint("id", r.ID), zap.String("session_id", r.SessionID))
		}
	}
}

type overdueSensorTask struct {
	ID            uint
	SensorState   string
	CloudTaskID   string
	SensorVersion int64
	NextAttemptAt time.Time
}

func (m *SensorRecoveryManager) requeueOverdueTasks(ctx context.Context) {
	now := time.Now().UTC()

	var overdue []overdueSensorTask
	// Find candidate IDs (PENDING overdue, or RUNNING expired)
	// Respect retry_not_before: if retry_not_before exists, it must be <= now.
	err := m.db.WithContext(ctx).Raw(`
		SELECT id, sensor_state, sensor_version, sensor_next_attempt_at AS next_attempt_at,
		       COALESCE(sensor_processing->>'cloud_task_id', '') AS cloud_task_id
		FROM analysis_results
		WHERE archived_at IS NULL AND automatic_processing_cancelled_at IS NULL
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
	`, now, now, now).Scan(&overdue).Error

	if err != nil {
		m.logger.Error("failed to query candidate recovery tasks", zap.Error(err))
		return
	}

	for _, candidate := range overdue {
		if ctx.Err() != nil {
			return
		}
		if candidate.CloudTaskID != "" {
			m.reconcileCloudSensorTask(ctx, candidate)
		} else {
			m.recoverSingleTask(ctx, candidate.ID)
		}
	}
}

// Check queue state without holding a DB connection. Re-check the observed
// dispatch and lease deadline when updating: the task may have started or a
// manual request may have superseded it during the lookup.
func (m *SensorRecoveryManager) reconcileCloudSensorTask(ctx context.Context, candidate overdueSensorTask) {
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
			if err := row.UpdateColumn("sensor_next_attempt_at", time.Now().UTC().Add(SensorCloudTaskCheckDelay)).Error; err != nil {
				m.logger.Error("could not defer sensor Cloud Task lookup", zap.Uint("id", candidate.ID), zap.Error(err))
			}
			return
		}
		errCode = "CLOUD_TASK_NOT_FOUND"
	}
	if err := row.Updates(map[string]any{
		"sensor_state":           db.SensorStateFailed,
		"sensor_processing":      gorm.Expr(`jsonb_set(sensor_processing - 'lease_token' - 'lease_started_at' - 'retry_not_before', '{last_error_code}', to_jsonb(?::text))`, errCode),
		"sensor_next_attempt_at": nil,
	}).Error; err != nil {
		m.logger.Error("could not mark overdue sensor Cloud Task failed", zap.Uint("id", candidate.ID), zap.Error(err))
	}
}

func (m *SensorRecoveryManager) recoverSingleTask(ctx context.Context, id uint) {
	now := time.Now().UTC()
	tx := m.db.WithContext(ctx).Begin()
	defer tx.Rollback()

	var row db.AnalysisResult
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
		Where("id = ? AND archived_at IS NULL AND automatic_processing_cancelled_at IS NULL", id).
		First(&row).Error; err != nil {
		return // locked by another worker or not found
	}

	if row.SensorNextAttemptAt == nil || row.SensorNextAttemptAt.After(now) || (row.SensorState != db.SensorStatePending && row.SensorState != db.SensorStateRunning) {
		return
	}

	var proc SensorProcessingRecord
	if err := json.Unmarshal([]byte(row.SensorProcessing), &proc); err != nil {
		m.logger.Error("corrupt processing record during recovery", zap.Uint("id", row.ID), zap.Error(err))
		return
	}

	if proc.CloudTaskID != "" || (proc.RetryNotBefore != nil && now.Before(*proc.RetryNotBefore)) {
		return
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
		return
	}

	if err := tx.Commit().Error; err != nil {
		return
	}

	// Enqueue to asynq sensor queue
	task, err := NewSensorTelemetryTask(row.ID, row.ProfileID, proc.RequestID, row.SensorVersion)
	if err != nil {
		m.logger.Error("failed to create sensor task during recovery", zap.Error(err))
		return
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
		m.logger.Warn("failed to enqueue sensor task during recovery (will be retried on next scan)", zap.Error(err))
		return
	}

	m.logger.Info("recovered and reenqueued sensor task",
		zap.Uint("id", row.ID),
		zap.String("session_id", row.SessionID),
		zap.Int64("version", row.SensorVersion))
}
