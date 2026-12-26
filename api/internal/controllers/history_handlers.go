package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/logger"
	"github.com/wod-strategist/api/internal/modules/history"
	"github.com/wod-strategist/api/internal/worker"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type historySummaryMetrics struct {
	SessionsTotal    int
	SummaryCacheHits int
	SummaryRebuilt   int
	ChunkRowsLoaded  int
	SummaryMs        int64
}

type sessionWithID struct {
	Session *db.Session
	ID      string
}

func populateHistorySummariesAndHighlights(
	ctx context.Context,
	database *gorm.DB,
	profileID uint,
	results []db.AnalysisResult,
) (historySummaryMetrics, error) {
	var metrics historySummaryMetrics
	if database == nil || len(results) == 0 {
		return metrics, nil
	}
	activeSessions := make([]sessionWithID, 0, len(results))
	seenActive := make(map[string]struct{}, len(results))
	highlightSessionIDs := make([]string, 0, len(results))
	seenHighlight := make(map[string]struct{}, len(results))

	for i := range results {
		if results[i].ArchivedAt != nil {
			continue
		}
		sessionID := results[i].TrimmedSessionID()
		if sessionID == "" {
			continue
		}
		if _, ok := seenActive[sessionID]; !ok {
			seenActive[sessionID] = struct{}{}
			activeSessions = append(activeSessions, sessionWithID{Session: results[i].Session(), ID: sessionID})
		}
		if results[i].IsCompleted() && results[i].AnalysisType == db.AnalysisTypeWOD {
			if _, ok := seenHighlight[sessionID]; !ok {
				seenHighlight[sessionID] = struct{}{}
				highlightSessionIDs = append(highlightSessionIDs, sessionID)
			}
		}
	}
	metrics.SessionsTotal = len(activeSessions)
	if len(activeSessions) == 0 {
		return metrics, nil
	}

	var summaryElapsed time.Duration
	summaryStart := time.Now()
	summaryBySession := make(map[string]activity.Summary, len(activeSessions))
	uncachedSessions := make([]sessionWithID, 0, len(activeSessions))
	for _, item := range activeSessions {
		sess := item.Session
		if sess != nil && sess.ActivitySummaryCacheVersion == activity.SummaryCacheVersion {
			if cached, valid := activity.DecodeValidCachedSummary(item.Session.ActivitySummary); valid {
				summaryBySession[item.ID] = cached
				metrics.SummaryCacheHits++
				continue
			}
		}

		uncachedSessions = append(uncachedSessions, item)
	}

	summaryElapsed += time.Since(summaryStart)

	if len(uncachedSessions) > 0 {
		uncachedSessionIDs := make([]string, 0, len(uncachedSessions))
		for _, item := range uncachedSessions {
			uncachedSessionIDs = append(uncachedSessionIDs, item.ID)
		}
		var chunkRows []db.ChunkAnalysisResult
		if err := database.WithContext(ctx).
			Select("id", "profile_id", "session_id", "file_path", "exercise_type", "status", "start_secs", "end_secs", "media_start_secs", "media_end_secs", "movement_observations").
			Where("profile_id = ? AND session_id IN ?", profileID, uncachedSessionIDs).
			Find(&chunkRows).Error; err != nil {
			return metrics, err
		}
		metrics.ChunkRowsLoaded = len(chunkRows)
		rebuildStart := time.Now()
		chunksBySession := make(map[string][]db.ChunkAnalysisResult, len(uncachedSessions))
		for _, row := range chunkRows {
			sessionID := strings.TrimSpace(row.SessionID)
			chunksBySession[sessionID] = append(chunksBySession[sessionID], row)
		}

		for _, item := range uncachedSessions {
			var stored activity.Summary
			sess := item.Session
			if sess != nil && len(sess.ActivitySummary) > 0 {
				_ = json.Unmarshal(sess.ActivitySummary, &stored)
			}

			summary := activity.Build(chunksBySession[item.ID], &stored)
			summary.Reviews = []activity.ReviewedChunk{}
			summaryBySession[item.ID] = summary
			metrics.SummaryRebuilt++
		}

		summaryElapsed += time.Since(rebuildStart)
	}

	metrics.SummaryMs = summaryElapsed.Milliseconds()

	highlightsBySession := make(map[string][]db.HighlightResult, len(highlightSessionIDs))
	if len(highlightSessionIDs) > 0 {
		var highlightRows []db.HighlightResult
		if err := database.WithContext(ctx).
			Where("profile_id = ? AND session_id IN ? AND status = ?", profileID, highlightSessionIDs, "COMPLETED").
			Order("created_at desc, id desc").
			Find(&highlightRows).Error; err != nil {
			return metrics, err
		}
		for _, row := range highlightRows {
			sid := strings.TrimSpace(row.SessionID)
			highlightsBySession[sid] = append(highlightsBySession[sid], row)
		}
	}

	for i := range results {
		if results[i].ArchivedAt != nil {
			continue
		}
		sessionID := results[i].TrimmedSessionID()
		if summary, ok := summaryBySession[sessionID]; ok {
			summaryCopy := summary
			applyWODActivityTotals(&summaryCopy, results[i].Session(), &results[i])
			results[i].ActivitySummary = &summaryCopy
		}
		if _, ok := seenHighlight[sessionID]; ok && results[i].IsCompleted() && results[i].AnalysisType == db.AnalysisTypeWOD {
			list := highlightsBySession[sessionID]
			if list == nil {
				list = []db.HighlightResult{}
			} else {
				list = append([]db.HighlightResult(nil), list...)
			}
			results[i].Highlights = &list
		}
	}
	return metrics, nil
}

// Main Handler for GetHistory
// /api/v1/history
func (ctl *Controller) GetHistory(c *gin.Context) {
	pid, ok := ctl.validateProfileID(c)
	if !ok {
		return
	}

	var err error
	archived := c.Query("archived")
	if archived != "" && archived != "true" && archived != "false" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "archived must be true or false"})
		return
	}

	missing := strings.TrimSpace(c.Query("missing"))
	switch missing {
	case "", "any", "effort", "performance":
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing must be any, effort, or performance"})
		return
	}
	if missing != "" && archived == "true" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing filter cannot be combined with archived=true"})
		return
	}

	ctx, qStats := db.WithQueryStats(c.Request.Context())
	c.Request = c.Request.WithContext(ctx)
	qBefore := qStats.Snapshot().Duration

	results := []db.AnalysisResult{}
	from, to := c.Query("from"), c.Query("to")

	filter := history.FilterActive
	if archived == "true" {
		filter = history.FilterArchived
	} else if missing != "" {
		switch missing {
		case "any":
			filter = history.FilterInputNeeded
		case "effort":
			filter = history.FilterEffortNeeded
		case "performance":
			filter = history.FilterPerformanceNeeded
		}
	}

	if from != "" && to != "" {
		start, err := time.Parse("2006-01-02", from)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid from date, expected YYYY-MM-DD"})
			return
		}

		end, err := time.Parse("2006-01-02", to)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid to date, expected YYYY-MM-DD"})
			return
		}

		results, err = history.List(ctx, ctl.db, history.HistoryListQuery{
			ProfileID: uint(pid),
			Start:     &start,
			End:       &end,
			Filter:    filter,
		})

		if err != nil {
			logger.Log.Error("failed to fetch history", zap.Error(err))
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch history"})
			return
		}
	} else {
		limit, e := strconv.Atoi(c.Query("limit"))
		if e != nil || limit <= 0 {
			limit = 20
		}
		if limit > 100 {
			limit = 100
		}
		var beforeID uint64
		if before, e := strconv.ParseUint(c.Query("before_id"), 10, 32); e == nil && before > 0 {
			beforeID = before
		}

		results, err = history.List(ctx, ctl.db, history.HistoryListQuery{
			ProfileID: uint(pid),
			Limit:     uint(limit),
			BeforeID:  uint(beforeID),
			Filter:    filter,
		})

		if err != nil {
			logger.Log.Error("failed to fetch history", zap.Error(err))
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch history"})
			return
		}
	}
	summaryMetrics, err := populateHistorySummariesAndHighlights(ctx, ctl.db, uint(pid), results)
	if err != nil {
		logger.Log.Error("failed to populate history summaries and highlights", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch history"})
		return
	}
	populateMissingWODDescriptions(ctx, ctl.db, results)
	respPayload := compactAnalysisSummaries(normalizeHighlightResultsForResponseWithSchema(results, workoutLoadSchemaVersion(c)))
	encoded, err := json.Marshal(respPayload)
	if err != nil {
		logger.Log.Error("failed to marshal history response", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch history"})
		return
	}
	dbQueryMs := (qStats.Snapshot().Duration - qBefore).Milliseconds()
	logger.Log.Info("history fetched",
		zap.Uint64("profile_id", uint64(pid)),
		zap.Int("sessions_total", summaryMetrics.SessionsTotal),
		zap.Int("summary_cache_hits", summaryMetrics.SummaryCacheHits),
		zap.Int("summary_rebuilt", summaryMetrics.SummaryRebuilt),
		zap.Int("chunk_rows_loaded", summaryMetrics.ChunkRowsLoaded),
		zap.Int64("db_query_ms", dbQueryMs),
		zap.Int64("summary_ms", summaryMetrics.SummaryMs),
		zap.Int("response_bytes", len(encoded)),
	)
	c.Data(http.StatusOK, "application/json; charset=utf-8", encoded)
}

func (ctl *Controller) validateProfileID(c *gin.Context) (uint, bool) {
	if c.Query("profile_id") == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "profile_id is required"})
		return 0, false
	}

	pid, err := strconv.ParseUint(c.Query("profile_id"), 10, 32)
	if err != nil || pid == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid profile_id"})
		return 0, false
	}

	if !ctl.assertOwnsProfile(c, uint(pid)) {
		return 0, false
	}

	return uint(pid), true
}

var errSessionProcessingActive = errors.New("session processing is active")

func (ctl *Controller) ArchiveHistory(c *gin.Context)   { ctl.setHistoryArchived(c, true) }
func (ctl *Controller) UnarchiveHistory(c *gin.Context) { ctl.setHistoryArchived(c, false) }

func (ctl *Controller) setHistoryArchived(c *gin.Context, archive bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !ctl.assertOwnsAnalysis(c, uint(id)) {
		return
	}
	ctx := c.Request.Context()
	var row db.AnalysisResult
	if err := ctl.db.WithContext(ctx).First(&row, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "analysis not found"})
		return
	}
	var revision int64
	err = ctl.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Always lock profile before analysis, including sensor calibration writes.
		var profile db.Profile
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&profile, row.ProfileID).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, id).Error; err != nil {
			return err
		}
		revision = profile.WorkoutHistoryRevision
		if (row.ArchivedAt != nil) == archive {
			return nil
		}
		now := time.Now().UTC()
		if archive {
			active, err := hasActiveSessionProcessing(tx, &row)
			if err != nil {
				return err
			}
			if active {
				return errSessionProcessingActive
			}
			updates := map[string]any{"archived_at": now, "automatic_processing_cancelled_at": gorm.Expr("COALESCE(automatic_processing_cancelled_at, ?)", now), "updated_at": now}
			if row.SensorState == db.SensorStateUploading {
				updates["sensor_state"], updates["sensor_next_attempt_at"] = db.SensorStateCancelled, nil
				updates["sensor_version"] = gorm.Expr("sensor_version + 1")
				var processing map[string]any
				_ = json.Unmarshal(row.SensorProcessing, &processing)
				if processing == nil {
					processing = map[string]any{}
				}
				processing["last_error_code"] = "SESSION_ARCHIVED"
				delete(processing, "lease_token")
				delete(processing, "lease_started_at")
				delete(processing, "retry_not_before")
				raw, _ := json.Marshal(processing)
				updates["sensor_processing"] = db.JSONDocument(raw)
			}
			updates["analysis_summary"] = interruptArchiveEnrichment(row.AnalysisSummary)
			updates["agentic_highlight_analysis"] = interruptArchiveEnrichment(row.AgenticHighlightAnalysis)
			updates["hardsub_processing"] = gorm.Expr(`
				CASE WHEN hardsub_processing->>'status' IN ('pending', 'running')
				     THEN (hardsub_processing - 'next_check_at') || '{"status":"failed","safe_error":"SESSION_ARCHIVED"}'::jsonb
				     ELSE hardsub_processing END`)
			updates["injury_processing"] = gorm.Expr(`
				CASE WHEN injury_processing->>'status' IN ('pending', 'running')
				     THEN (injury_processing - 'next_check_at') || '{"status":"failed","safe_error":"SESSION_ARCHIVED"}'::jsonb
				     ELSE injury_processing END`)
			if err := tx.Model(&db.AnalysisResult{}).Where("id = ?", id).Updates(updates).Error; err != nil {
				return err
			}
			if err := tx.Model(&db.RecordingMediaRun{}).Where("profile_id = ? AND session_id = ? AND version = ? AND state NOT IN ('COMPLETED','CANCELLED')", row.ProfileID, row.SessionID, db.RecordingMediaVersion).Updates(map[string]any{"state": "CANCELLED", "next_attempt_at": nil, "lease_token": "", "lease_expires_at": nil, "safe_error": "SESSION_ARCHIVED"}).Error; err != nil {
				return err
			}
			for _, model := range []any{&db.ChunkMediaPreparation{}, &db.AnalysisVideoPreparation{}} {
				if err := tx.Model(model).Where("run_id IN (?) AND state IN ('PENDING','RUNNING')", tx.Model(&db.RecordingMediaRun{}).Select("id").Where("profile_id = ? AND session_id = ? AND version = ?", row.ProfileID, row.SessionID, db.RecordingMediaVersion)).Updates(map[string]any{"state": "CANCELLED", "next_attempt_at": nil, "lease_token": "", "lease_expires_at": nil, "safe_error": "SESSION_ARCHIVED"}).Error; err != nil {
					return err
				}
			}
			var sess db.Session
			sessErr := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Select("id", "activity_summary", "activity_summary_cache_version").
				Where("session_id = ? AND profile_id = ?", row.SessionID, row.ProfileID).
				First(&sess).Error
			if sessErr != nil && !errors.Is(sessErr, gorm.ErrRecordNotFound) {
				return sessErr
			}
			if sessErr == nil {
				if err := tx.Exec(
					`UPDATE sessions
					 SET activity_summary = jsonb_set(activity_summary, '{review_state}', '"unavailable"'::jsonb),
					     activity_summary_cache_version = CASE WHEN activity_summary_cache_version = ? THEN ? ELSE 0 END,
					     updated_at = ?
					 WHERE id = ? AND activity_summary->>'review_state' = 'provisional'`,
					activity.SummaryCacheVersion, activity.SummaryCacheVersion, now, sess.ID,
				).Error; err != nil {
					return err
				}
			}
		} else if err := tx.Model(&db.AnalysisResult{}).Where("id = ?", id).Updates(map[string]any{"archived_at": nil, "updated_at": now}).Error; err != nil {
			return err
		}
		if err := db.RecomputeProfileENMOCalibrationTx(ctx, tx, row.ProfileID, false); err != nil {
			return err
		}
		revision++
		return tx.Table("profiles").Where("id = ?", row.ProfileID).Update("workout_history_revision", revision).Error
	})
	if errors.Is(err, errSessionProcessingActive) {
		c.JSON(http.StatusConflict, gin.H{"error": "session is still processing", "error_code": "SESSION_PROCESSING_ACTIVE"})
		return
	}
	if err != nil {
		logger.Log.Error("failed to change history archive state", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to change archive state"})
		return
	}
	message := "history unarchived"
	if archive {
		message = "history archived"
	}
	c.JSON(http.StatusOK, gin.H{"message": message, "history_revision": strconv.FormatInt(revision, 10)})
}

func isTerminalAnalysisStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "COMPLETED", "FAILED", "CANCELLED":
		return true
	default:
		return false
	}
}

func hasActiveEnrichmentWork(raw db.JSONDocument) bool {
	var value map[string]any
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return false
	}
	running := func(status any) bool {
		s, _ := status.(string)
		return s == "pending" || s == "preparing" || s == "running"
	}
	if running(value["status"]) {
		return true
	}
	if items, ok := value["items"].([]any); ok {
		for _, item := range items {
			if m, ok := item.(map[string]any); ok && running(m["status"]) {
				return true
			}
		}
	}
	return false
}

func hasActiveSessionProcessing(tx *gorm.DB, row *db.AnalysisResult) (bool, error) {
	if !isTerminalAnalysisStatus(row.Status) {
		return true, nil
	}
	if row.SensorState == db.SensorStatePending || row.SensorState == db.SensorStateRunning {
		return true, nil
	}
	if hasActiveEnrichmentWork(row.AnalysisSummary) || hasActiveEnrichmentWork(row.AgenticHighlightAnalysis) {
		return true, nil
	}
	var activeMedia int64
	// A preparation failure can leave a previously accepted AI delivery in flight.
	if err := tx.Table("recording_media_runs r").
		Where("r.profile_id = ? AND r.session_id = ? AND r.version = ?", row.ProfileID, row.SessionID, db.RecordingMediaVersion).
		Where(`r.state NOT IN ('COMPLETED','CANCELLED') AND (r.state <> 'FAILED' OR EXISTS (
			SELECT 1 FROM recording_chunks c WHERE c.run_id = r.id AND c.ai_use_cloud_tasks AND c.ai_check_at IS NOT NULL
		))`).Limit(1).Count(&activeMedia).Error; err != nil {
		return false, err
	}
	if activeMedia > 0 {
		return true, nil
	}
	for _, table := range []string{"chunk_media_preparations", "analysis_video_preparations"} {
		if err := tx.Table(table+" p").Joins("JOIN recording_media_runs r ON r.id = p.run_id").Where("r.profile_id = ? AND r.session_id = ? AND r.version = ? AND p.state IN ('PENDING','RUNNING')", row.ProfileID, row.SessionID, db.RecordingMediaVersion).Limit(1).Count(&activeMedia).Error; err != nil {
			return false, err
		}
		if activeMedia > 0 {
			return true, nil
		}
	}
	for _, table := range []string{"chunk_analysis_results", "highlight_results", "chunk_reanalysis_runs", "session_reanalysis_runs", "recognition_review_runs"} {
		var count int64
		if err := tx.Table(table).Where("session_id = ? AND profile_id = ? AND UPPER(status) IN ('QUEUED','PENDING','UPLOADED','PROCESSING','MERGING','RUNNING')", row.SessionID, row.ProfileID).Limit(1).Count(&count).Error; err != nil {
			return false, err
		}
		if count > 0 {
			return true, nil
		}
	}
	var activeReviews int64
	if err := tx.Table("sessions").Where("session_id = ? AND profile_id = ? AND activity_summary->>'review_state' IN ('queued','running')", row.SessionID, row.ProfileID).Limit(1).Count(&activeReviews).Error; err != nil {
		return false, err
	}
	return activeReviews > 0, nil
}

func interruptArchiveEnrichment(raw db.JSONDocument) db.JSONDocument {
	var value map[string]any
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return db.JSONDocument(`{}`)
	}
	active := func(status any) bool {
		s, _ := status.(string)
		return s == "pending" || s == "preparing" || s == "running" || s == "stale"
	}
	if active(value["status"]) {
		value["status"], value["error"] = "interrupted", "SESSION_ARCHIVED"
		if owned, _ := value["owned_upload"].(bool); owned {
			value["cleanup_pending"] = true
		}
	}
	if items, ok := value["items"].([]any); ok {
		for _, item := range items {
			if m, ok := item.(map[string]any); ok && active(m["status"]) {
				m["status"], m["error"] = "interrupted", "SESSION_ARCHIVED"
			}
		}
	}
	result, _ := json.Marshal(value)
	return db.JSONDocument(result)
}

// requireSessionProcessing checks entry points; worker publication transactions
// repeat the check so archive racing an enqueue cannot resurrect work.
// check session ownership before checking session processing state
func (ctl *Controller) requireSessionProcessing(c *gin.Context, sessionID string, profileID uint, automatic bool) bool {
	var row db.AnalysisResult
	err := ctl.db.WithContext(c.Request.Context()).Select("id,profile_id,archived_at,automatic_processing_cancelled_at").Where("session_id = ?", sessionID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true
	}

	if err != nil {
		logger.Log.Error("failed to check session state", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "unable to check session state"})
		return false
	}

	if profileID != 0 && row.ProfileID != profileID {
		logger.Log.Warn("not authorized for this session", zap.Uint("profile_id", profileID), zap.String("session_id", sessionID))
		c.JSON(http.StatusForbidden, gin.H{"error": "not authorized for this session"})
		return false
	}

	if row.ArchivedAt != nil {
		logger.Log.Warn("session is archived", zap.Uint("profile_id", profileID), zap.String("session_id", sessionID))
		c.JSON(http.StatusConflict, gin.H{"error": "session is archived", "error_code": "SESSION_ARCHIVED"})
		return false
	}

	if automatic && row.AutomaticProcessingCancelledAt != nil {
		logger.Log.Warn("session processing was cancelled", zap.Uint("profile_id", profileID), zap.String("session_id", sessionID))
		c.JSON(http.StatusConflict, gin.H{"error": "session processing was cancelled", "error_code": "SESSION_PROCESSING_CANCELLED"})
		return false
	}
	return true
}

func (ctl *Controller) enqueueSessionAutomaticTask(c *gin.Context, sessionID string, profileID uint, task *asynq.Task) (*asynq.TaskInfo, error) {
	return ctl.enqueueSessionAutomaticTaskWithMetadata(c, sessionID, profileID, task, nil)
}

type sessionUploadMetadata struct {
	Movements       []string
	WODDescription  string
	AppearanceHints string
}

const sessionUploadAcceptanceTimeout = 15 * time.Second

func (ctl *Controller) enqueueSessionAutomaticTaskWithMetadata(c *gin.Context, sessionID string, profileID uint, task *asynq.Task, metadata *sessionUploadMetadata) (*asynq.TaskInfo, error) {
	ctx := c.Request.Context()
	if metadata != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Once acceptance starts, a caller disconnect must not roll back source
		// metadata after Redis has accepted the task. Bound the detached work.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), sessionUploadAcceptanceTimeout)
		defer cancel()
	}
	var info *asynq.TaskInfo
	err := db.WithSessionAutomaticWork(ctx, ctl.db, profileID, sessionID, func(tx *gorm.DB) error {
		if task.Type() == worker.TypeVideoAnalysis {
			if err := markLegacyRecordingMediaTx(tx, profileID, sessionID); err != nil {
				return err
			}
		}
		// Metadata is source evidence too: serialize it with archive and roll it
		// back when this request cannot enqueue its processing task.
		if metadata != nil {
			if err := persistRecordingMediaMetadata(ctx, tx, sessionID, profileID, metadata.Movements, metadata.WODDescription, metadata.AppearanceHints); err != nil {
				return err
			}
		}
		var err error
		info, err = ctl.queueClient.Enqueue(task)
		return err
	})
	return info, err
}

func writeSessionProcessingConflict(c *gin.Context, err error) bool {
	if errors.Is(err, errRecordingMediaConflict) {
		c.JSON(http.StatusConflict, gin.H{"error": "recording media pipeline cannot change", "error_code": "RECORDING_MEDIA_CONFLICT"})
		return true
	}
	if !errors.Is(err, db.ErrSessionWorkCancelled) {
		return false
	}
	c.JSON(http.StatusConflict, gin.H{"error": "session is archived or processing was cancelled", "error_code": "SESSION_PROCESSING_CANCELLED"})
	return true
}

// canEnqueueTaskType reports whether new manual runs for taskType can be enqueued
// through either Cloud Tasks (with its dedicated queue path) or Redis fallback.
func (ctl *Controller) canEnqueueTaskType(taskType string) bool {
	if ctl.queueClient == nil {
		return false
	}
	if worker.RoutesToCloudTasks(ctl.queueClient, taskType) {
		return worker.RoutesToCloudTasksWithQueue(ctl.queueClient, taskType)
	}
	return !worker.RedisQueueDisabled(ctl.queueClient)
}

// requireTaskQueue checks Cloud Tasks readiness when taskType is enabled on Cloud Tasks,
// or delegates to requireRedisQueue (409 FEATURE_PAUSED) when falling back to Redis.
func (ctl *Controller) requireTaskQueue(c *gin.Context, taskType, pausedMsg string) bool {
	if worker.RoutesToCloudTasks(ctl.queueClient, taskType) {
		if !worker.RoutesToCloudTasksWithQueue(ctl.queueClient, taskType) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "task queue unavailable"})
			return false
		}
		return true
	}
	return ctl.requireRedisQueue(c, pausedMsg)
}

// requireRedisQueue rejects legacy Redis-only creation endpoints with a
// non-retryable 409 FEATURE_PAUSED when the API runs without Redis fallback.
// Call only after auth, ownership, and session archive/cancellation checks,
// and before creating DB run rows or issuing storage/queue requests.
func (ctl *Controller) requireRedisQueue(c *gin.Context, message string) bool {
	if worker.RedisQueueDisabled(ctl.queueClient) {
		c.JSON(http.StatusConflict, gin.H{
			"error":      message,
			"error_code": "FEATURE_PAUSED",
		})
		return false
	}
	return true
}

func lockActiveSession(tx *gorm.DB, sessionID string, profileID uint) error {
	var row db.AnalysisResult
	err := tx.Select("id,profile_id,archived_at").Clauses(clause.Locking{Strength: "UPDATE"}).Where("session_id = ?", sessionID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.ProfileID != profileID || row.ArchivedAt != nil {
		return db.ErrSessionWorkCancelled
	}
	return nil
}
