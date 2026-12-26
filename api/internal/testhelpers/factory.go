package testhelpers

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/joho/godotenv"
	g "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/wodeval"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

var loadTestEnvOnce sync.Once

func loadTestEnv() {
	loadTestEnvOnce.Do(func() {
		_ = LoadTestEnv()
	})
}

func LoadTestEnv() error {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return fmt.Errorf("failed to resolve testhelpers path")
	}
	return godotenv.Load(filepath.Join(filepath.Dir(file), "..", "..", ".env.test"))
}

func InitDB() (*gorm.DB, error) {
	loadTestEnv()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		port := os.Getenv("POSTGRES_PORT")
		if port == "" {
			port = "5432"
		}
		dsn = fmt.Sprintf("postgresql://sunjinlee@localhost:%s/wod_test?sslmode=disable", port)
	}

	gormConfig := &gorm.Config{}
	if os.Getenv("SHOW_LOG") == "true" || os.Getenv("SHOW_SQL_LOG") == "true" {
		gormConfig.Logger = gormlogger.Default.LogMode(gormlogger.Info)
	} else {
		gormConfig.Logger = gormlogger.Discard
	}

	gdb, err := gorm.Open(postgres.Open(dsn), gormConfig)
	if err != nil {
		return nil, fmt.Errorf("testDB: open: %w", err)
	}

	return gdb, nil
}

func CleanupDB(db *gorm.DB) {
	var dbName string
	if err := db.Raw("SELECT current_database()").Scan(&dbName).Error; err != nil {
		panic(fmt.Sprintf("failed to get current database name: %v", err))
	}

	// if database name is not end with _test, panic
	g.Expect(strings.HasSuffix(dbName, "_test")).To(g.BeTrue(),
		"database name '%s' does not end with _test, skipping cleanup to prevent data loss", dbName)

	var tables []string

	err := db.Raw("SELECT tablename FROM pg_tables WHERE schemaname = 'public'").Scan(&tables).Error
	g.Expect(err).NotTo(g.HaveOccurred())

	if len(tables) == 0 {
		return
	}

	for _, table := range tables {
		if table == "spatial_ref_sys" || table == "schema_migrations" {
			continue
		}

		query := fmt.Sprintf("TRUNCATE TABLE \"%s\" RESTART IDENTITY CASCADE", table)
		err := db.Exec(query).Error
		g.Expect(err).NotTo(g.HaveOccurred(), "Failed to truncate table: "+table)
	}
}

func CreateUser(dbConn *gorm.DB, userAttr *db.User) db.User {
	u := db.User{
		Username:     userAttr.Username,
		PasswordHash: userAttr.PasswordHash,
		DeletedAt:    userAttr.DeletedAt,
	}

	g.Expect(dbConn.Create(&u).Error).NotTo(g.HaveOccurred())
	return u
}

var userCounter uint64

func CreateProfile(dbConn *gorm.DB, profileAttr *db.Profile) db.Profile {
	p := db.Profile{
		UserID:       profileAttr.UserID,
		Name:         profileAttr.Name,
		BirthYear:    profileAttr.BirthYear,
		BirthMonth:   profileAttr.BirthMonth,
		BirthDay:     profileAttr.BirthDay,
		Gender:       profileAttr.Gender,
		HeightCm:     profileAttr.HeightCm,
		WeightKg:     profileAttr.WeightKg,
		RestingHRBPM: profileAttr.RestingHRBPM,
		FitnessLevel: profileAttr.FitnessLevel,
		Injuries:     profileAttr.Injuries,
		ArchivedAt:   profileAttr.ArchivedAt,
	}

	if p.UserID == 0 {
		val := atomic.AddUint64(&userCounter, 1)
		u := CreateUser(dbConn, &db.User{
			Username: "test-user-" + strconv.FormatUint(val, 10),
		})
		p.UserID = u.ID
	}

	g.Expect(dbConn.Create(&p).Error).NotTo(g.HaveOccurred())
	// wod_tracking_started_at and sensor calibration columns are read-only in gorm (`->`),
	// so requested values in tests are written explicitly.
	if !profileAttr.WODTrackingStartedAt.IsZero() {
		g.Expect(dbConn.Exec("UPDATE profiles SET wod_tracking_started_at = ? WHERE id = ?", profileAttr.WODTrackingStartedAt, p.ID).Error).NotTo(g.HaveOccurred())
		p.WODTrackingStartedAt = profileAttr.WODTrackingStartedAt
	}
	if profileAttr.SensorENMORestG != nil || profileAttr.SensorENMORefG != nil || profileAttr.SensorCalibrationVersion != nil || profileAttr.SensorCalibratedAt != nil || profileAttr.SensorCalibrationSessions > 0 {
		g.Expect(dbConn.Exec(
			`UPDATE profiles
			 SET sensor_enmo_rest_g = ?,
			     sensor_enmo_ref_g = ?,
			     sensor_calibration_version = ?,
			     sensor_calibrated_at = ?,
			     sensor_calibration_sessions = ?
			 WHERE id = ?`,
			profileAttr.SensorENMORestG,
			profileAttr.SensorENMORefG,
			profileAttr.SensorCalibrationVersion,
			profileAttr.SensorCalibratedAt,
			profileAttr.SensorCalibrationSessions,
			p.ID,
		).Error).NotTo(g.HaveOccurred())
		p.SensorENMORestG = profileAttr.SensorENMORestG
		p.SensorENMORefG = profileAttr.SensorENMORefG
		p.SensorCalibrationVersion = profileAttr.SensorCalibrationVersion
		p.SensorCalibratedAt = profileAttr.SensorCalibratedAt
		p.SensorCalibrationSessions = profileAttr.SensorCalibrationSessions
	}
	return p
}

func CreateSession(dbConn *gorm.DB, sessionAttr *db.Session) db.Session {
	s := db.Session{
		ActivitySummary:             sessionAttr.ActivitySummary,
		ActivityReviewAttempts:      sessionAttr.ActivityReviewAttempts,
		ActivitySummaryCacheVersion: sessionAttr.ActivitySummaryCacheVersion,
		WODEvaluationVersion:        sessionAttr.WODEvaluationVersion,
		Effort:                      sessionAttr.Effort,
		SessionID:                   sessionAttr.SessionID,
		ProfileID:                   sessionAttr.ProfileID,
		Status:                      sessionAttr.Status,
		IdempotencyKey:              sessionAttr.IdempotencyKey,
		WODDescription:              sessionAttr.WODDescription,
		MovementHints:               sessionAttr.MovementHints,
		WorkoutType:                 sessionAttr.WorkoutType,
	}

	if s.IdempotencyKey == "" {
		s.IdempotencyKey = uuid.NewString()
	}
	if len(s.MovementHints) == 0 {
		s.MovementHints = db.JSONDocument(`[]`)
	}

	g.Expect(dbConn.Create(&s).Error).NotTo(g.HaveOccurred())
	return s
}

func CreateAnalysisResult(dbConn *gorm.DB, resultAttr *db.AnalysisResult) db.AnalysisResult {
	result := db.AnalysisResult{
		AutomaticProcessingCancelledAt: resultAttr.AutomaticProcessingCancelledAt,
		SessionID:                      resultAttr.SessionID,
		ProfileID:                      resultAttr.ProfileID,
		AnalysisType:                   resultAttr.AnalysisType,
		Status:                         resultAttr.Status,
		Output:                         resultAttr.Output,
		GeminiFileURI:                  resultAttr.GeminiFileURI,
		GeminiFileName:                 resultAttr.GeminiFileName,
		GeminiMIMEType:                 resultAttr.GeminiMIMEType,
		GeminiFileExpiresAt:            resultAttr.GeminiFileExpiresAt,
		HighlightSegments:              resultAttr.HighlightSegments,
		WODDescription:                 resultAttr.WODDescription,
		SessionScore:                   resultAttr.SessionScore,
		NormalizedWorkout:              resultAttr.NormalizedWorkout,
		MobilityObservations:           resultAttr.MobilityObservations,
		StretchRecommendations:         resultAttr.StretchRecommendations,
		AvailableVideos:                resultAttr.AvailableVideos,
		SensorVersion:                  resultAttr.SensorVersion,
		SensorState:                    resultAttr.SensorState,
		SensorProcessing:               resultAttr.SensorProcessing,
		SensorSummary:                  resultAttr.SensorSummary,
		SensorTimeline:                 resultAttr.SensorTimeline,
		SensorNextAttemptAt:            resultAttr.SensorNextAttemptAt,
		WorkoutAt:                      resultAttr.WorkoutAt,
		WorkoutAtSource:                resultAttr.WorkoutAtSource,
		ArchivedAt:                     resultAttr.ArchivedAt,
	}
	result.AnalysisSummary = resultAttr.AnalysisSummary
	result.WorkoutProgress = resultAttr.WorkoutProgress
	result.AgenticHighlightAnalysis = resultAttr.AgenticHighlightAnalysis
	result.HardSubProcessing = resultAttr.HardSubProcessing
	result.InjuryProcessing = resultAttr.InjuryProcessing
	if len(resultAttr.AvailableVideos) > 0 {
		result.AvailableVideos = resultAttr.AvailableVideos
	} else {
		result.AvailableVideos = db.CommaStringArray{"merged"}
	}
	if result.AnalysisType == "" {
		result.AnalysisType = db.AnalysisTypeWOD
	}
	if result.MobilityObservations == "" {
		result.MobilityObservations = "[]"
	}
	if result.StretchRecommendations == "" {
		result.StretchRecommendations = "[]"
	}

	g.Expect(dbConn.Create(&result).Error).NotTo(g.HaveOccurred())

	if !resultAttr.CreatedAt.IsZero() {
		g.Expect(dbConn.Model(&result).UpdateColumn("created_at", resultAttr.CreatedAt).Error).NotTo(g.HaveOccurred())
		result.CreatedAt = resultAttr.CreatedAt
	}

	return result
}

func CreateAnalysisResultWithSession(dbConn *gorm.DB, resultAttr *db.AnalysisResult) db.AnalysisResult {
	session := db.Session{
		SessionID:            resultAttr.SessionID,
		ProfileID:            resultAttr.ProfileID,
		WorkoutType:          "wod",
		WODEvaluationVersion: wodeval.Version,
		Effort:               nil,
	}
	CreateSession(dbConn, &session)

	resultAttr.SessionID = session.SessionID
	return CreateAnalysisResult(dbConn, resultAttr)
}

func CreateChunkAnalysisResult(dbConn *gorm.DB, resultAttr *db.ChunkAnalysisResult) db.ChunkAnalysisResult {
	result := db.ChunkAnalysisResult{
		CaptureAssessment:    resultAttr.CaptureAssessment,
		ContextualCoaching:   resultAttr.ContextualCoaching,
		MovementObservations: resultAttr.MovementObservations,
		TargetConfidence:     resultAttr.TargetConfidence,
		TargetCues:           resultAttr.TargetCues,
		SessionID:            resultAttr.SessionID,
		ProfileID:            resultAttr.ProfileID,
		FilePath:             resultAttr.FilePath,
		ExerciseType:         resultAttr.ExerciseType,
		Status:               resultAttr.Status,
		Output:               resultAttr.Output,
		ObservedSignals:      resultAttr.ObservedSignals,
		HeartRateBPM:         resultAttr.HeartRateBPM,
		StartSecs:            resultAttr.StartSecs,
		EndSecs:              resultAttr.EndSecs,
		MediaStartSecs:       resultAttr.MediaStartSecs,
		MediaEndSecs:         resultAttr.MediaEndSecs,
		WorkoutConfidence:    resultAttr.WorkoutConfidence,
		MotionScore:          resultAttr.MotionScore,
		SkipReason:           resultAttr.SkipReason,
	}

	g.Expect(dbConn.Create(&result).Error).NotTo(g.HaveOccurred())
	return result
}

func CreateHighlightResult(dbConn *gorm.DB, attr *db.HighlightResult) db.HighlightResult {
	result := db.HighlightResult{
		SessionID:   attr.SessionID,
		ProfileID:   attr.ProfileID,
		Title:       attr.Title,
		Status:      attr.Status,
		GCSURI:      attr.GCSURI,
		MusicGCSURI: attr.MusicGCSURI,
		Segments:    attr.Segments,
		DurationSec: attr.DurationSec,
		Output:      attr.Output,
	}
	if result.Title == "" {
		result.Title = "Highlight Reel"
	}
	if result.Status == "" {
		result.Status = "COMPLETED"
	}
	if result.Segments == "" {
		result.Segments = "[]"
	}
	g.Expect(dbConn.Create(&result).Error).NotTo(g.HaveOccurred())
	if !attr.CreatedAt.IsZero() {
		g.Expect(dbConn.Model(&result).UpdateColumn("created_at", attr.CreatedAt).Error).NotTo(g.HaveOccurred())
		result.CreatedAt = attr.CreatedAt
	}
	return result
}

func CreateAnalysisFeedback(dbConn *gorm.DB, feedbackAttr *db.AnalysisFeedback) db.AnalysisFeedback {
	feedback := db.AnalysisFeedback{
		FeedbackKey:           feedbackAttr.FeedbackKey,
		ProfileID:             feedbackAttr.ProfileID,
		SessionID:             feedbackAttr.SessionID,
		TargetType:            feedbackAttr.TargetType,
		ChunkAnalysisResultID: feedbackAttr.ChunkAnalysisResultID,
		Category:              feedbackAttr.Category,
		OriginalPrediction:    feedbackAttr.OriginalPrediction,
		Correction:            feedbackAttr.Correction,
		Note:                  feedbackAttr.Note,
		ConsentToImprove:      feedbackAttr.ConsentToImprove,
		ClientRequestID:       feedbackAttr.ClientRequestID,
		Revision:              feedbackAttr.Revision,
		SupersedesFeedbackID:  feedbackAttr.SupersedesFeedbackID,
		Retracted:             feedbackAttr.Retracted,
		ReanalysisRunID:       feedbackAttr.ReanalysisRunID,
	}
	if feedback.FeedbackKey == "" {
		feedback.FeedbackKey = uuid.NewString()
	}
	if feedback.ClientRequestID == "" {
		feedback.ClientRequestID = uuid.NewString()
	}
	if feedback.Revision == 0 {
		feedback.Revision = 1
	}
	if len(feedback.OriginalPrediction) == 0 {
		feedback.OriginalPrediction = db.JSONDocument(`{}`)
	}
	if len(feedback.Correction) == 0 {
		feedback.Correction = db.JSONDocument(`{}`)
	}

	g.Expect(dbConn.Create(&feedback).Error).NotTo(g.HaveOccurred())
	return feedback
}

func CreateChunkReanalysisRun(dbConn *gorm.DB, runAttr *db.ChunkReanalysisRun) db.ChunkReanalysisRun {
	run := db.ChunkReanalysisRun{
		SessionID:                  runAttr.SessionID,
		ProfileID:                  runAttr.ProfileID,
		ChunkAnalysisResultID:      runAttr.ChunkAnalysisResultID,
		ClientRequestID:            runAttr.ClientRequestID,
		TaskID:                     runAttr.TaskID,
		QueueBackend:               runAttr.QueueBackend,
		ExecutionBackend:           runAttr.ExecutionBackend,
		NextCheckAt:                runAttr.NextCheckAt,
		Status:                     runAttr.Status,
		SourceKind:                 runAttr.SourceKind,
		SourceGCSURI:               runAttr.SourceGCSURI,
		SourceContextSnapshot:      runAttr.SourceContextSnapshot,
		OriginalPredictionSnapshot: runAttr.OriginalPredictionSnapshot,
		MediaStartSecs:             runAttr.MediaStartSecs,
		MediaEndSecs:               runAttr.MediaEndSecs,
		Model:                      runAttr.Model,
		PromptVersion:              runAttr.PromptVersion,
		PromptHash:                 runAttr.PromptHash,
		SchemaVersion:              runAttr.SchemaVersion,
		RawOutput:                  runAttr.RawOutput,
		StructuredCandidate:        runAttr.StructuredCandidate,
		PromptTokens:               runAttr.PromptTokens,
		CandidateTokens:            runAttr.CandidateTokens,
		TotalTokens:                runAttr.TotalTokens,
		DurationMs:                 runAttr.DurationMs,
		SafeError:                  runAttr.SafeError,
		GeminiFileURI:              runAttr.GeminiFileURI,
		GeminiFileName:             runAttr.GeminiFileName,
		GeminiMIMEType:             runAttr.GeminiMIMEType,
		GeminiFileExpiresAt:        runAttr.GeminiFileExpiresAt,
		StartedAt:                  runAttr.StartedAt,
		CompletedAt:                runAttr.CompletedAt,
		CreatedAt:                  runAttr.CreatedAt,
		UpdatedAt:                  runAttr.UpdatedAt,
	}
	if run.ClientRequestID == "" {
		run.ClientRequestID = uuid.NewString()
	}
	if run.Status == "" {
		run.Status = db.ChunkReanalysisStatusQueued
	}
	if len(run.SourceContextSnapshot) == 0 {
		run.SourceContextSnapshot = db.JSONDocument(`{}`)
	}
	if len(run.OriginalPredictionSnapshot) == 0 {
		run.OriginalPredictionSnapshot = db.JSONDocument(`{}`)
	}
	if len(run.StructuredCandidate) == 0 {
		run.StructuredCandidate = db.JSONDocument(`{}`)
	}
	if run.CreatedAt.IsZero() {
		run.CreatedAt = time.Now().UTC()
	}

	g.Expect(dbConn.Create(&run).Error).NotTo(g.HaveOccurred())
	return run
}

func CreateSessionReanalysisRun(dbConn *gorm.DB, runAttr *db.SessionReanalysisRun) db.SessionReanalysisRun {
	run := db.SessionReanalysisRun{
		WorkoutProgress:          runAttr.WorkoutProgress,
		SessionID:                runAttr.SessionID,
		WODStartRequest:          runAttr.WODStartRequest,
		ProfileID:                runAttr.ProfileID,
		ClientRequestID:          runAttr.ClientRequestID,
		TaskID:                   runAttr.TaskID,
		Status:                   runAttr.Status,
		SourceGCSURI:             runAttr.SourceGCSURI,
		SourceContextSnapshot:    runAttr.SourceContextSnapshot,
		OriginalAnalysisSnapshot: runAttr.OriginalAnalysisSnapshot,
		Output:                   runAttr.Output,
		HighlightSegments:        runAttr.HighlightSegments,
		SessionScore:             runAttr.SessionScore,
		WorkoutType:              runAttr.WorkoutType,
		WODDescription:           runAttr.WODDescription,
		Model:                    runAttr.Model,
		PromptVersion:            runAttr.PromptVersion,
		PromptHash:               runAttr.PromptHash,
		SchemaVersion:            runAttr.SchemaVersion,
		PromptTokens:             runAttr.PromptTokens,
		CandidateTokens:          runAttr.CandidateTokens,
		TotalTokens:              runAttr.TotalTokens,
		DurationMs:               runAttr.DurationMs,
		SafeError:                runAttr.SafeError,
		GeminiFileURI:            runAttr.GeminiFileURI,
		GeminiFileName:           runAttr.GeminiFileName,
		GeminiMIMEType:           runAttr.GeminiMIMEType,
		GeminiFileExpiresAt:      runAttr.GeminiFileExpiresAt,
		StartedAt:                runAttr.StartedAt,
		CompletedAt:              runAttr.CompletedAt,
		CreatedAt:                runAttr.CreatedAt,
		UpdatedAt:                runAttr.UpdatedAt,
	}
	if run.ClientRequestID == "" {
		run.ClientRequestID = uuid.NewString()
	}
	if run.Status == "" {
		run.Status = db.SessionReanalysisStatusQueued
	}
	if len(run.SourceContextSnapshot) == 0 {
		run.SourceContextSnapshot = db.JSONDocument(`{}`)
	}
	if len(run.OriginalAnalysisSnapshot) == 0 {
		run.OriginalAnalysisSnapshot = db.JSONDocument(`{}`)
	}
	if run.SessionScore == "" {
		run.SessionScore = `{}`
	}
	if run.CreatedAt.IsZero() {
		run.CreatedAt = time.Now().UTC()
	}

	g.Expect(dbConn.Create(&run).Error).NotTo(g.HaveOccurred())
	return run
}

func CreateRecognitionReviewRun(dbConn *gorm.DB, attr *db.RecognitionReviewRun) db.RecognitionReviewRun {
	run := *attr
	if run.ClientRequestID == "" {
		run.ClientRequestID = uuid.NewString()
	}
	if run.TaskID == "" {
		run.TaskID = uuid.NewString()
	}
	if run.RequestHash == "" {
		run.RequestHash = "test-request"
	}
	if run.Status == "" {
		run.Status = db.RecognitionReviewStatusQueued
	}
	if run.SourceVersion == "" {
		run.SourceVersion = "test-source"
	}
	if run.EvaluationFingerprint == "" {
		run.EvaluationFingerprint = "test-evaluation"
	}
	if run.SourceObject == "" {
		run.SourceObject = fmt.Sprintf("videos/%d/%s/merged.mp4", run.ProfileID, run.SessionID)
	}
	if run.SourceGCSURI == "" {
		run.SourceGCSURI = "gs://test-bucket/" + run.SourceObject
	}
	if run.SourceGeneration <= 0 {
		run.SourceGeneration = 1
	}
	if len(run.RecordIDs) == 0 {
		run.RecordIDs = db.JSONDocument(`[]`)
	}
	if len(run.Snapshot) == 0 {
		run.Snapshot = db.JSONDocument(`{}`)
	}
	if len(run.Batches) == 0 {
		run.Batches = db.JSONDocument(`[]`)
	}
	if run.EndSecs <= run.StartSecs {
		run.EndSecs = run.StartSecs + 1
	}
	if run.CreatedAt.IsZero() {
		run.CreatedAt = time.Now().UTC()
	}
	g.Expect(dbConn.Create(&run).Error).NotTo(g.HaveOccurred())
	return run
}

var stretchCounter uint64

func CreatePerformanceRecord(dbConn *gorm.DB, attr *db.PerformanceRecord) db.PerformanceRecord {
	record := *attr
	if record.ElapsedSeconds == 0 {
		record.ElapsedSeconds = record.EndSecs - record.StartSecs
	}
	if record.Status == "" {
		record.Status = "confirmed"
	}
	if record.Outcome == "" {
		record.Outcome = "completed"
	}
	if record.Measurement == "" {
		record.Measurement = "window"
	}
	if record.Technique == "" {
		record.Technique = "unspecified"
	}
	if record.Outcome == "completed" && record.Reps != nil && *record.Reps > 0 {
		if record.RepsPerMinute == nil && record.ElapsedSeconds > 0 {
			rpm := float64(*record.Reps) * 60 / record.ElapsedSeconds
			record.RepsPerMinute = &rpm
		}
		if record.RateBasis == nil {
			basis := "normalized_per_minute"
			record.RateBasis = &basis
		}
	}
	if len(record.OriginalCandidate) == 0 {
		record.OriginalCandidate = db.JSONDocument(`{}`)
	}
	if record.ConfirmedAt.IsZero() {
		record.ConfirmedAt = time.Now().UTC()
	}
	g.Expect(dbConn.Create(&record).Error).NotTo(g.HaveOccurred())
	return record
}

func CreateStretch(dbConn *gorm.DB, stretchAttr *db.Stretch) db.Stretch {
	val := atomic.AddUint64(&stretchCounter, 1)
	s := db.Stretch{
		Name:         stretchAttr.Name,
		TargetArea:   stretchAttr.TargetArea,
		Description:  stretchAttr.Description,
		DurationHint: stretchAttr.DurationHint,
		Caution:      stretchAttr.Caution,
		ImageObject:  stretchAttr.ImageObject,
		VideoObject:  stretchAttr.VideoObject,
	}

	if s.Name == "" {
		s.Name = fmt.Sprintf("Test Stretch %d", val)
	}
	s.NormalizedKey = db.NormalizeStretchKey(s.Name)
	if s.TargetArea == "" {
		s.TargetArea = "Hips & Glutes"
	}

	g.Expect(dbConn.Create(&s).Error).NotTo(g.HaveOccurred())
	return s
}

var stretchAliasCounter uint64

func CreateStretchAlias(dbConn *gorm.DB, aliasAttr *db.StretchAlias) db.StretchAlias {
	val := atomic.AddUint64(&stretchAliasCounter, 1)
	a := db.StretchAlias{
		StretchID: aliasAttr.StretchID,
		Alias:     aliasAttr.Alias,
	}

	g.Expect(a.StretchID).NotTo(g.BeZero(), "StretchID is required for CreateStretchAlias")
	if a.Alias == "" {
		a.Alias = fmt.Sprintf("Test Alias %d", val)
	}
	a.NormalizedKey = db.NormalizeStretchKey(a.Alias)

	g.Expect(dbConn.Create(&a).Error).NotTo(g.HaveOccurred())
	return a
}

func CreateTokenUsage(dbConn *gorm.DB, usageAttr *db.TokenUsage) db.TokenUsage {
	u := db.TokenUsage{
		UsageMetadata: usageAttr.UsageMetadata, RequestKey: usageAttr.RequestKey, UserID: usageAttr.UserID,
		SessionID:       usageAttr.SessionID,
		ProfileID:       usageAttr.ProfileID,
		TaskType:        usageAttr.TaskType,
		Model:           usageAttr.Model,
		PromptTokens:    usageAttr.PromptTokens,
		CandidateTokens: usageAttr.CandidateTokens,
		TotalTokens:     usageAttr.TotalTokens,
		CreatedAt:       usageAttr.CreatedAt,
	}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now().UTC()
	}
	if u.TotalTokens == 0 && (u.PromptTokens > 0 || u.CandidateTokens > 0) {
		u.TotalTokens = u.PromptTokens + u.CandidateTokens
	}
	g.Expect(dbConn.Create(&u).Error).NotTo(g.HaveOccurred())
	return u
}

func CreatePipelineStageMetric(dbConn *gorm.DB, metricAttr *db.PipelineStageMetric) db.PipelineStageMetric {
	m := db.PipelineStageMetric{
		SessionID:    metricAttr.SessionID,
		ProfileID:    metricAttr.ProfileID,
		Stage:        metricAttr.Stage,
		Variant:      metricAttr.Variant,
		APICalls:     metricAttr.APICalls,
		SkippedCalls: metricAttr.SkippedCalls,
		UploadBytes:  metricAttr.UploadBytes,
		DurationMs:   metricAttr.DurationMs,
		CreatedAt:    metricAttr.CreatedAt,
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	}
	g.Expect(dbConn.Create(&m).Error).NotTo(g.HaveOccurred())
	return m
}
