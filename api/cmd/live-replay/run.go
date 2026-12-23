package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/oklog/ulid/v2"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/cost"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/sensor"
)

type RunOptions struct {
	APIBase, Token, Username, Password, WebURL   string
	ExpectedLightModel                           string
	ExpectedPrepareChunkBackend                  string
	ExpectedChunkAnalysisBackend                 string
	ExpectedCoordinateBackend                    string
	ExpectedMergeBackend                         string
	ExpectedPrepareAnalysisBackend               string
	ExpectedVideoAnalysisBackend                 string
	ExpectedPass2PollBackend                     string
	ExpectedPass2SegmentBackend                  string
	ExpectedFinalizeBackend                      string
	ExpectedSummaryBackend                       string
	ExpectedEnrichmentBackend                    string
	ExpectedHardSubBackend                       string
	ExpectedInjuryBackend                        string
	Injuries                                     []string
	FixtureDir, OutputDir                        string
	PollInterval, SensorTimeout, AnalysisTimeout time.Duration
	// Concrete clock functions keep scheduling specs fast without changing run speed.
	Now          func() time.Time
	Wait         func(context.Context, time.Duration) error
	NewSessionID func(time.Time) string
	NewRequestID func() string
}

type StageResult struct {
	Name      string    `json:"name"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at"`
	Status    string    `json:"status"`
	Error     string    `json:"error,omitempty"`
}

type ChunkProgress struct {
	File              string     `json:"file"`
	ScheduledAt       time.Time  `json:"scheduled_at"`
	SubmittedAt       time.Time  `json:"submitted_at,omitempty"`
	CompletedAt       *time.Time `json:"completed_at,omitempty"`
	SubmissionDelayMs int64      `json:"submission_delay_ms"`
	HeartRateBPM      int        `json:"heart_rate_bpm"`
}

type ChunkPreparationProgress struct {
	Total                         int    `json:"total"`
	NativeReady                   int    `json:"native_ready"`
	CloudTasksReady               int    `json:"cloud_tasks_ready"`
	RedisReady                    int    `json:"redis_ready"`
	AICloudTasks                  int    `json:"ai_cloud_tasks"`
	AIRedis                       int    `json:"ai_redis"`
	CoordinateExecutionBackend          string `json:"coordinate_execution_backend,omitempty"`
	MergeExecutionBackend               string `json:"merge_execution_backend,omitempty"`
	AnalysisPreparationExecutionBackend string `json:"analysis_preparation_execution_backend,omitempty"`
	VideoAnalysisExecutionBackend       string `json:"video_analysis_execution_backend,omitempty"`
	Pass2PollExecutionBackend     string `json:"pass2_poll_execution_backend,omitempty"`
	Pass2SegmentExecutionBackend  string `json:"pass2_segment_execution_backend,omitempty"`
	FinalizeExecutionBackend      string `json:"finalize_execution_backend,omitempty"`
}

type SensorUploadIdentity struct {
	RequestID string `json:"request_id"`
	Version   string `json:"version"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

// Keep structured diagnostics only. Worker errors and raw responses may include private data.
type EnrichmentProgress struct {
	Model            string `json:"model,omitempty"`
	Thinking         string `json:"thinking,omitempty"`
	Resolution       string `json:"resolution,omitempty"`
	Status           string `json:"status"`
	RunID            string `json:"run_id"`
	ExecutionBackend string `json:"execution_backend"`
	CleanupPending   bool   `json:"cleanup_pending"`
	CleanupFailed    bool   `json:"cleanup_failed"`
	Items            []struct {
		Status         string `json:"status"`
		ValidationCode string `json:"validation_code,omitempty"`
		Highlight      *struct {
			Start string `json:"start,omitempty"`
			End   string `json:"end,omitempty"`
		} `json:"highlight,omitempty"`
		Metrics *struct {
			Mode            string `json:"mode"`
			AgenticObserved bool   `json:"agentic_observed"`
		} `json:"metrics,omitempty"`
	} `json:"items"`
}

// Exclude free-form worker errors, which can contain signed media URLs.
type HardSubProgress struct {
	Status           string `json:"status"`
	RunID            string `json:"run_id"`
	ExecutionBackend string `json:"execution_backend"`
	Available        bool   `json:"available"`
	EnableTTS        bool   `json:"enable_tts"`
}

// Exclude free-form worker errors, which can contain signed media URLs.
type InjuryProgress struct {
	Status           string   `json:"status"`
	RunID            string   `json:"run_id"`
	ExecutionBackend string   `json:"execution_backend"`
	Available        bool     `json:"available"`
	Injuries         []string `json:"injuries,omitempty"`
}

type RunReport struct {
	Version             int                         `json:"version"`
	Status              string                      `json:"status"`
	Error               string                      `json:"error,omitempty"`
	SessionID           string                      `json:"session_id"`
	ProfileID           uint                        `json:"profile_id"`
	APIBase             string                      `json:"api_base"`
	APICommit           string                      `json:"api_commit"`
	SessionURL          string                      `json:"session_url"`
	StartedAt           time.Time                   `json:"started_at"`
	EndedAt             time.Time                   `json:"ended_at"`
	FixtureSHA256       string                      `json:"fixture_sha256"`
	Fixture             FixtureManifest             `json:"fixture"`
	Stages              []StageResult               `json:"stages"`
	Chunks              []ChunkProgress             `json:"chunks"`
	ChunkPreparation    *ChunkPreparationProgress   `json:"chunk_preparation,omitempty"`
	ProfileBefore       json.RawMessage             `json:"profile_before,omitempty"`
	ProfileAfter        json.RawMessage             `json:"profile_after,omitempty"`
	SensorUpload        SensorUploadIdentity        `json:"sensor_upload"`
	SensorSummary       *sensor.SensorSummaryResult `json:"sensor_summary,omitempty"`
	SensorTimeline      *sensor.SensorTimelineData  `json:"sensor_timeline,omitempty"`
	Activity            *activity.Summary           `json:"activity,omitempty"`
	Analysis            *db.AnalysisResult          `json:"analysis,omitempty"`
	ModelTokens         map[string]map[string]int64 `json:"model_tokens,omitempty"`
	Enrichment          *EnrichmentProgress         `json:"enrichment,omitempty"`
	HardSub             *HardSubProgress            `json:"hardsub,omitempty"`
	Injury              *InjuryProgress             `json:"injury,omitempty"`
	ChunkResults        []db.ChunkAnalysisResult    `json:"chunk_results,omitempty"`
	MergedDurationSecs  float64                     `json:"merged_duration_secs,omitempty"`
	HardSubDurationSecs float64                     `json:"hardsub_duration_secs,omitempty"`
	QualityReview       string                      `json:"quality_review"`
}

type timelineResponse struct {
	Status       string                     `json:"status"`
	Reason       string                     `json:"reason"`
	Timeline     *sensor.SensorTimelineData `json:"timeline"`
	VideoMapping struct {
		Segments []MappingSegment `json:"segments"`
	} `json:"video_mapping"`
}

type chunkReceipt struct {
	ChunkID          string `json:"chunk_id"`
	SourceGeneration string `json:"source_generation"`
}

type replayRun struct {
	opts     RunOptions
	client   *replayClient
	report   *RunReport
	receipts []chunkReceipt
	uploaded map[string]int // exact GCS URI to report chunk index
	dir      string
	out      io.Writer
}

func waitContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func runReplay(ctx context.Context, opts RunOptions, client *http.Client, out io.Writer) (runErr error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Wait == nil {
		opts.Wait = waitContext
	}
	if opts.PollInterval <= 0 || opts.SensorTimeout <= 0 || opts.AnalysisTimeout <= 0 {
		return fmt.Errorf("poll and processing timeouts must be positive")
	}
	if want := opts.ExpectedLightModel; want != "" && want != gemini.DefaultLightModel {
		return fmt.Errorf("LIVE_TEST_LIGHT_MODEL must match the compiled lightweight model %s when set", gemini.DefaultLightModel)
	}
	if want := opts.ExpectedPrepareChunkBackend; want != "" && want != "cloud_tasks" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_PREPARE_CHUNK_BACKEND must be cloud_tasks or redis when set")
	}
	if want := opts.ExpectedChunkAnalysisBackend; want != "" && want != "cloud_tasks" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_CHUNK_ANALYSIS_BACKEND must be cloud_tasks or redis when set")
	}
	if want := opts.ExpectedCoordinateBackend; want != "" && want != "cloud_tasks" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_COORDINATE_BACKEND must be cloud_tasks or redis when set")
	}
	if want := opts.ExpectedMergeBackend; want != "" && want != "cloud_run_jobs" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_MERGE_BACKEND must be cloud_run_jobs or redis when set")
	}
	if want := opts.ExpectedPrepareAnalysisBackend; want != "" && want != "cloud_tasks" && want != "cloud_run_jobs" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_PREPARE_ANALYSIS_BACKEND must be cloud_tasks, cloud_run_jobs, or redis when set")
	}
	if want := opts.ExpectedVideoAnalysisBackend; want != "" && want != "cloud_tasks" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_VIDEO_ANALYSIS_BACKEND must be cloud_tasks or redis when set")
	}
	if want := opts.ExpectedPass2PollBackend; want != "" && want != "cloud_tasks" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_PASS2_POLL_BACKEND must be cloud_tasks or redis when set")
	}
	if want := opts.ExpectedPass2SegmentBackend; want != "" && want != "cloud_tasks" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_PASS2_SEGMENT_BACKEND must be cloud_tasks or redis when set")
	}
	if want := opts.ExpectedFinalizeBackend; want != "" && want != "cloud_tasks" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_FINALIZE_BACKEND must be cloud_tasks or redis when set")
	}
	if opts.ExpectedSummaryBackend != "" && opts.ExpectedSummaryBackend != "cloud_tasks" && opts.ExpectedSummaryBackend != "redis" {
		return fmt.Errorf("LIVE_TEST_SUMMARY_BACKEND must be cloud_tasks or redis when set")
	}
	if want := opts.ExpectedEnrichmentBackend; want != "" && want != "cloud_tasks" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_ENRICHMENT_BACKEND must be cloud_tasks or redis when set")
	}
	if want := opts.ExpectedHardSubBackend; want != "" && want != "cloud_tasks" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_HARDSUB_BACKEND must be cloud_tasks or redis when set")
	}
	if want := opts.ExpectedInjuryBackend; want != "" && want != "cloud_tasks" && want != "redis" {
		return fmt.Errorf("LIVE_TEST_INJURY_BACKEND must be cloud_tasks or redis when set")
	}
	if opts.ExpectedInjuryBackend != "" && len(opts.Injuries) == 0 {
		return fmt.Errorf("LIVE_TEST_INJURIES is required when LIVE_TEST_INJURY_BACKEND is set")
	}
	api, err := newReplayClient(opts.APIBase, opts.Token, client)
	if err != nil {
		return err
	}
	if out == nil {
		out = io.Discard
	}
	now := opts.Now()
	location, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		return err
	}
	sid := "WOD-" + now.In(location).Format("20060102") + "-" + ulid.Make().String()
	if opts.NewSessionID != nil {
		sid = opts.NewSessionID(now)
	}
	dir := filepath.Join(opts.OutputDir, sid)
	if err = os.MkdirAll(opts.OutputDir, 0700); err != nil {
		return err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	report := &RunReport{Version: 1, Status: "running", SessionID: sid, ProfileID: targetProfileID, APIBase: api.base, StartedAt: now, Stages: []StageResult{}, Chunks: []ChunkProgress{}, QualityReview: "Manual review required: workout, repetitions and AI content are not automatically graded."}
	report.SessionURL = api.base + "/sessions/" + sid + "/analysis"
	if opts.WebURL != "" {
		u, parseErr := url.Parse(opts.WebURL)
		if parseErr != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("LIVE_TEST_WEB_URL must be an HTTPS web origin")
		}
		report.SessionURL = strings.TrimRight(opts.WebURL, "/") + "/sessions/" + sid + "?profile_id=10"
	}
	r := &replayRun{opts: opts, client: api, report: report, dir: dir, out: out}
	defer func() {
		report.EndedAt = opts.Now()
		report.Status = "passed"
		if runErr != nil {
			report.Status = "failed"
			report.Error = r.safeError(runErr)
		}
		if err := writeJSON(filepath.Join(dir, "report.json"), report); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("save report: %w", err))
		}
		fmt.Fprintf(out, "%s — %s\nReport: %s\nSession: %s\n", strings.ToUpper(report.Status), sid, filepath.Join(dir, "report.json"), report.SessionURL)
	}()
	fmt.Fprintf(out, "Live replay: profile 10, new session %s\nResults are retained. Input replay follows recorded capture timing; analysis continues afterwards.\n", sid)
	var raw []byte
	if err = r.stage("fixture", func() error {
		if _, err := exec.LookPath("ffprobe"); err != nil {
			return fmt.Errorf("ffprobe is required to verify the merged video")
		}
		data, err := os.ReadFile(filepath.Join(opts.FixtureDir, "manifest.json"))
		if err != nil {
			return fmt.Errorf("load fixture; run make live-test-prepare first: %w", err)
		}
		report.FixtureSHA256 = digest(data)
		if err = json.Unmarshal(data, &report.Fixture); err != nil {
			return err
		}
		raw, err = validateFixture(opts.FixtureDir, report.Fixture)
		return err
	}); err != nil {
		return err
	}
	fmt.Fprintf(out, "Fixture: %s (%.1fs media / %.1fs capture, %d chunks)\n", report.Fixture.SourceSessionID, report.Fixture.MediaEndSecs-report.Fixture.MediaStartSecs, report.Fixture.Stats.DurationMs/1000, len(report.Fixture.Chunks))
	if err = r.stage("authenticate", func() error {
		if api.token == "" {
			if opts.Username == "" || opts.Password == "" {
				return fmt.Errorf("set LIVE_TEST_JWT or LIVE_TEST_USERNAME and LIVE_TEST_PASSWORD in .env.live.local")
			}
			var login struct {
				Token string `json:"token"`
			}
			if err := api.json(ctx, http.MethodPost, "/auth/login", map[string]string{"username": opts.Username, "password": opts.Password}, &login); err != nil {
				return err
			}
			if login.Token == "" {
				return fmt.Errorf("login returned no token")
			}
			api.token = login.Token
		}
		if err := api.json(ctx, http.MethodGet, "/profiles/10", nil, &report.ProfileBefore); err != nil {
			return err
		}
		var p struct {
			ID         uint       `json:"id"`
			ArchivedAt *time.Time `json:"archived_at"`
		}
		if err := json.Unmarshal(report.ProfileBefore, &p); err != nil {
			return err
		}
		if p.ID != targetProfileID || p.ArchivedAt != nil {
			return fmt.Errorf("profile 10 missing or archived")
		}
		var health struct {
			Commit string `json:"commit"`
		}
		// /health is outside the API prefix.
		healthClient := *api
		healthClient.base = strings.TrimSuffix(api.base, "/api/v1")
		if err := healthClient.json(ctx, http.MethodGet, "/health", nil, &health); err != nil {
			return err
		}
		report.APICommit = health.Commit
		return nil
	}); err != nil {
		return err
	}
	if err = r.stage("create_session", func() error {
		m := r.report.Fixture
		var resp struct {
			SessionID string `json:"session_id"`
		}
		if err := api.json(ctx, http.MethodPost, "/sessions", map[string]any{
			"session_id":      sid,
			"profile_id":      targetProfileID,
			"idempotency_key": sid,
			"workout_type":    "wod",
			"movements":       m.Movements,
			"wod_description": m.WODDescription,
		}, &resp); err != nil {
			return err
		}
		if resp.SessionID != "" && resp.SessionID != sid {
			return fmt.Errorf("create session returned unexpected session_id %q", resp.SessionID)
		}
		return nil
	}); err != nil {
		return err
	}
	baseEpoch := opts.Now().UnixMilli()
	raw, err = reidentifyTelemetry(raw, sid, targetProfileID, baseEpoch)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(dir, "sensor.ndjson"), raw, 0600); err != nil {
		return err
	}
	if err = r.stage("replay_chunks", func() error { return r.uploadChunks(ctx, opts.Now()) }); err != nil {
		return err
	}
	if err = r.stage("sensor", func() error { return r.uploadAndWaitSensor(ctx, raw) }); err != nil {
		return err
	}
	if err = r.stage("merge", func() error {
		mergeBody := r.workoutBody()
		mergeBody["expected_chunk_count"] = len(r.receipts)
		mergeBody["chunks"] = r.receipts
		return api.json(ctx, http.MethodPost, "/merge-chunks", mergeBody, nil)
	}); err != nil {
		return err
	}
	analysisDeadline := opts.Now().Add(opts.AnalysisTimeout)
	if err = r.stage("analysis", func() error { return r.waitAnalysis(ctx, raw) }); err != nil {
		return err
	}
	if opts.ExpectedPrepareChunkBackend != "" || opts.ExpectedChunkAnalysisBackend != "" || opts.ExpectedCoordinateBackend != "" || opts.ExpectedMergeBackend != "" ||
		opts.ExpectedPrepareAnalysisBackend != "" ||
		opts.ExpectedVideoAnalysisBackend != "" || opts.ExpectedPass2PollBackend != "" ||
		opts.ExpectedPass2SegmentBackend != "" || opts.ExpectedFinalizeBackend != "" {
		if err = r.stage("chunk_preparation", func() error {
			checkCtx, cancel := context.WithTimeout(ctx, analysisDeadline.Sub(opts.Now()))
			defer cancel()
			return r.checkChunkPreparation(checkCtx)
		}); err != nil {
			return err
		}
	}
	if err = r.stage("analysis_summary", func() error {
		return r.waitAnalysisSummary(ctx, analysisDeadline.Sub(opts.Now()))
	}); err != nil {
		return err
	}
	if opts.ExpectedInjuryBackend != "" {
		if err = r.stage("injury_analysis", func() error {
			return r.waitInjuryAnalysis(ctx, analysisDeadline.Sub(opts.Now()))
		}); err != nil {
			return err
		}
	}
	if err = r.stage("merged_video", func() error { return r.checkVideo(ctx, "merged") }); err != nil {
		return err
	}
	if opts.ExpectedHardSubBackend != "" {
		if err = r.stage("hardsub", func() error {
			return r.waitHardSub(ctx, analysisDeadline.Sub(opts.Now()))
		}); err != nil {
			return err
		}
		if err = r.stage("hardsub_video", func() error { return r.checkVideo(ctx, "hardsubbed") }); err != nil {
			return err
		}
	}
	if opts.ExpectedLightModel != "" {
		if err = r.stage("model_usage", func() error { return r.checkModelUsage(ctx) }); err != nil {
			return err
		}
	}
	if err = r.stage("profile_after", func() error { return api.json(ctx, http.MethodGet, "/profiles/10", nil, &report.ProfileAfter) }); err != nil {
		return err
	}
	return nil
}

func (r *replayRun) safeError(err error) string {
	msg := redact(err.Error())
	for _, secret := range []string{r.opts.Token, r.opts.Password, r.client.token} {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "[REDACTED]")
		}
	}
	return msg
}

func (r *replayRun) stage(name string, work func() error) error {
	entry := StageResult{Name: name, StartedAt: r.opts.Now(), Status: "running"}
	r.report.Stages = append(r.report.Stages, entry)
	i := len(r.report.Stages) - 1
	if err := writeJSON(filepath.Join(r.dir, "report.json"), r.report); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "[%s] started\n", name)
	err := work()
	r.report.Stages[i].EndedAt = r.opts.Now()
	r.report.Stages[i].Status = "passed"
	if err != nil {
		r.report.Stages[i].Status = "failed"
		r.report.Stages[i].Error = r.safeError(err)
	}
	fmt.Fprintf(r.out, "[%s] %s\n", name, r.report.Stages[i].Status)
	return err
}

func (r *replayRun) workoutBody() map[string]any {
	m := r.report.Fixture
	injuries := r.opts.Injuries
	if injuries == nil {
		injuries = []string{}
	}
	return map[string]any{"session_id": r.report.SessionID, "profile_id": targetProfileID, "workout_type": "wod", "movements": m.Movements, "injuries": injuries, "wod_description": m.WODDescription, "appearance_hints": m.AppearanceHints}
}

func (r *replayRun) uploadChunks(ctx context.Context, start time.Time) error {
	r.uploaded = make(map[string]int, len(r.report.Fixture.Chunks))
	for _, chunk := range r.report.Fixture.Chunks {
		due := start.Add(time.Duration(chunk.CaptureEndSecs * float64(time.Second)))
		for r.opts.Now().Before(due) {
			delay := due.Sub(r.opts.Now())
			if delay > r.opts.PollInterval {
				delay = r.opts.PollInterval
			}
			if err := r.opts.Wait(ctx, delay); err != nil {
				return err
			}
			if len(r.report.Chunks) > 0 {
				if err := r.observeChunks(ctx, false); err != nil {
					return err
				}
			}
		}
		progress := ChunkProgress{File: chunk.File, ScheduledAt: due, HeartRateBPM: chunk.HeartRateBPM}
		r.report.Chunks = append(r.report.Chunks, progress)
		i := len(r.report.Chunks) - 1
		var upload struct {
			URL    string `json:"upload_url"`
			GCSURI string `json:"gcs_uri"`
		}
		name := filepath.Base(chunk.File)
		if err := r.client.json(ctx, http.MethodPost, "/upload-url", map[string]any{"session_id": r.report.SessionID, "profile_id": targetProfileID, "filename": name}, &upload); err != nil {
			return err
		}
		if !validReplayChunkURI(upload.GCSURI, r.report.Fixture.Bucket, r.report.SessionID, name) {
			return fmt.Errorf("upload URL returned unexpected object path")
		}
		data, err := checkedFile(r.opts.FixtureDir, chunk.File, chunk.SHA256, chunk.SizeBytes)
		if err != nil {
			return err
		}
		if err = r.client.put(ctx, upload.URL, data, map[string]string{"Content-Type": "video/mp4"}); err != nil {
			return err
		}
		body := r.workoutBody()
		body["client_chunk_id"] = fmt.Sprintf("chunk_%03d", i+1)
		body["capture_order"] = i + 1
		body["gcs_uri"] = upload.GCSURI
		body["start_secs"], body["end_secs"] = chunk.CaptureStartSecs, chunk.CaptureEndSecs
		body["heart_rate_bpm"] = chunk.HeartRateBPM
		var receipt chunkReceipt
		if err = r.client.json(ctx, http.MethodPost, "/chunk-complete", body, &receipt); err != nil {
			return err
		}
		if receipt.ChunkID == "" || receipt.SourceGeneration == "" {
			return fmt.Errorf("chunk-complete returned incomplete receipt for chunk %d", i+1)
		}
		r.receipts = append(r.receipts, receipt)
		r.uploaded[upload.GCSURI] = i
		r.report.Chunks[i].SubmittedAt = r.opts.Now()
		r.report.Chunks[i].SubmissionDelayMs = r.opts.Now().Sub(due).Milliseconds()
		fmt.Fprintf(r.out, "  chunk %d/%d submitted, peak HR %d, delay %dms\n", i+1, len(r.report.Fixture.Chunks), chunk.HeartRateBPM, r.report.Chunks[i].SubmissionDelayMs)
		if err = writeJSON(filepath.Join(r.dir, "report.json"), r.report); err != nil {
			return err
		}
	}
	return nil
}

func (r *replayRun) observeChunks(ctx context.Context, requireMedia bool) error {
	var rows []db.ChunkAnalysisResult
	if err := r.client.json(ctx, http.MethodGet, "/chunk-analysis/"+r.report.SessionID, nil, &rows); err != nil {
		return err
	}
	r.report.ChunkResults = rows
	if _, err := validateChunkResults(r.report.Fixture, rows, r.report.SessionID, requireMedia); err != nil {
		return err
	}
	for _, row := range rows {
		i, ok := r.uploaded[row.FilePath]
		if !ok {
			return fmt.Errorf("chunk result does not match an uploaded object: %s", filepath.Base(row.FilePath))
		}
		if row.Status == "COMPLETED" && r.report.Chunks[i].CompletedAt == nil {
			t := r.opts.Now()
			r.report.Chunks[i].CompletedAt = &t
		}
	}
	return nil
}

func (r *replayRun) uploadAndWaitSensor(ctx context.Context, raw []byte) error {
	identity := SensorUploadIdentity{RequestID: uuid.NewString(), SHA256: digest(raw), SizeBytes: int64(len(raw))}
	if r.opts.NewRequestID != nil {
		identity.RequestID = r.opts.NewRequestID()
	}
	r.report.SensorUpload = identity
	var prepared struct {
		RequestID  string            `json:"request_id"`
		Version    string            `json:"version"`
		State      string            `json:"state"`
		ObjectName string            `json:"object_name"`
		URL        string            `json:"upload_url"`
		Headers    map[string]string `json:"required_headers"`
	}
	sessionPath := "/sessions/" + r.report.SessionID
	if err := r.client.json(ctx, http.MethodPost, sessionPath+"/sensor-upload", map[string]any{"profile_id": targetProfileID, "calculation_version": 3, "request_id": identity.RequestID, "expected_version": "0", "size_bytes": identity.SizeBytes, "sha256": identity.SHA256}, &prepared); err != nil {
		return err
	}
	if prepared.RequestID != identity.RequestID || prepared.Version != "1" || prepared.URL == "" || !strings.HasPrefix(prepared.ObjectName, "videos/10/"+r.report.SessionID+"/sensor_telemetry_v") {
		return fmt.Errorf("unexpected sensor upload identity")
	}
	r.report.SensorUpload.Version = prepared.Version
	if err := r.client.put(ctx, prepared.URL, raw, prepared.Headers); err != nil {
		return err
	}
	var completed struct {
		Accepted  bool   `json:"accepted"`
		RequestID string `json:"request_id"`
		Version   string `json:"version"`
		State     string `json:"state"`
	}
	if err := r.client.json(ctx, http.MethodPost, sessionPath+"/sensor-complete", map[string]any{"profile_id": targetProfileID, "request_id": identity.RequestID, "version": prepared.Version}, &completed); err != nil {
		return err
	}
	if !completed.Accepted || completed.RequestID != identity.RequestID || completed.Version != prepared.Version {
		return fmt.Errorf("sensor completion was not accepted for this upload")
	}
	return r.poll(ctx, r.opts.SensorTimeout, "sensor processing", func(ctx context.Context) (bool, error) {
		if err := r.observeChunks(ctx, false); err != nil {
			return false, err
		}
		var status struct {
			State         string  `json:"state"`
			RequestID     string  `json:"request_id"`
			Version       string  `json:"version"`
			LastErrorCode *string `json:"last_error_code"`
		}
		if err := r.client.json(ctx, http.MethodGet, sessionPath+"/sensor-status?profile_id=10", nil, &status); err != nil {
			return false, err
		}
		if status.RequestID != identity.RequestID || status.Version != prepared.Version {
			return false, fmt.Errorf("sensor processing identity changed")
		}
		if status.State == "FAILED" || status.State == "EXPIRED" {
			code := "unspecified"
			if status.LastErrorCode != nil {
				code = *status.LastErrorCode
			}
			return false, fmt.Errorf("sensor state %s (code %s)", status.State, code)
		}
		if status.State != "COMPLETED" {
			return false, nil
		}
		var tl timelineResponse
		if err := r.client.json(ctx, http.MethodGet, sessionPath+"/sensor-timeline?profile_id=10", nil, &tl); err != nil {
			return false, err
		}
		if tl.Status != "completed" && tl.Status != "limited" {
			return false, fmt.Errorf("sensor completed without usable timeline: %s %s", tl.Status, tl.Reason)
		}
		var results []db.AnalysisResult
		if err := r.client.json(ctx, http.MethodGet, "/analysis/"+r.report.SessionID, nil, &results); err != nil {
			return false, err
		}
		analysis, err := mainAnalysis(results, r.report.SessionID)
		if err != nil {
			return false, err
		}
		if analysis == nil {
			return false, nil
		}
		var summary sensor.SensorSummaryResult
		if err = json.Unmarshal(analysis.SensorSummary, &summary); err != nil {
			return false, err
		}
		if err = validateSensorResult(r.report.Fixture, raw, summary, tl.Timeline, identity.RequestID, prepared.Version); err != nil {
			return false, err
		}
		r.report.SensorSummary = &summary
		r.report.SensorTimeline = tl.Timeline
		return true, nil
	})
}

func mainAnalysis(results []db.AnalysisResult, sid string) (*db.AnalysisResult, error) {
	var found *db.AnalysisResult
	for i := range results {
		a := &results[i]
		if a.SessionID != sid || a.ProfileID != targetProfileID {
			return nil, fmt.Errorf("analysis returned different profile/session")
		}
		if a.AnalysisType != "wod" {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("multiple WOD analysis rows")
		}
		found = a
	}
	return found, nil
}

func (r *replayRun) waitAnalysis(ctx context.Context, raw []byte) error {
	return r.poll(ctx, r.opts.AnalysisTimeout, "final analysis", func(ctx context.Context) (bool, error) {
		if err := r.observeChunks(ctx, true); err != nil {
			return false, err
		}
		chunksReady, err := validateChunkResults(r.report.Fixture, r.report.ChunkResults, r.report.SessionID, true)
		if err != nil {
			return false, err
		}
		var results []db.AnalysisResult
		if err = r.client.json(ctx, http.MethodGet, "/analysis/"+r.report.SessionID, nil, &results); err != nil {
			return false, err
		}
		a, err := mainAnalysis(results, r.report.SessionID)
		if err != nil {
			return false, err
		}
		if a == nil {
			return false, nil
		}
		r.report.Analysis = a
		if a.Status == "FAILED" {
			return false, fmt.Errorf("final video analysis failed")
		}
		if a.Status != "COMPLETED" || !chunksReady {
			return false, nil
		}
		if strings.TrimSpace(a.Output) == "" {
			return false, fmt.Errorf("final analysis output is empty")
		}
		var summary activity.Summary
		if err = r.client.json(ctx, http.MethodGet, "/sessions/"+r.report.SessionID+"/activity-summary?profile_id=10", nil, &summary); err != nil {
			return false, err
		}
		r.report.Activity = &summary
		ready, err := validateActivityResult(r.report.ChunkResults, summary)
		if err != nil || !ready {
			return false, err
		}
		var tl timelineResponse
		if err = r.client.json(ctx, http.MethodGet, "/sessions/"+r.report.SessionID+"/sensor-timeline?profile_id=10", nil, &tl); err != nil {
			return false, err
		}
		if tl.Status != "completed" && tl.Status != "limited" {
			return false, fmt.Errorf("sensor timeline lost after merge")
		}
		var sensorSummary sensor.SensorSummaryResult
		if err = json.Unmarshal(a.SensorSummary, &sensorSummary); err != nil {
			return false, err
		}
		if err = validateSensorResult(r.report.Fixture, raw, sensorSummary, tl.Timeline, r.report.SensorUpload.RequestID, r.report.SensorUpload.Version); err != nil {
			return false, err
		}
		if err = validateTimelineMapping(r.report.ChunkResults, tl.VideoMapping.Segments); err != nil {
			return false, err
		}
		r.report.SensorSummary = &sensorSummary
		r.report.SensorTimeline = tl.Timeline
		return true, nil
	})
}

func (r *replayRun) checkChunkPreparation(ctx context.Context) error {
	var response struct {
		SessionID        string                    `json:"session_id"`
		ChunkPreparation *ChunkPreparationProgress `json:"chunk_preparation"`
	}
	if err := r.client.json(ctx, http.MethodGet, "/sessions/"+r.report.SessionID+"/analysis", nil, &response); err != nil {
		return err
	}
	if response.SessionID != r.report.SessionID {
		return fmt.Errorf("chunk preparation returned a different session")
	}
	progress := response.ChunkPreparation
	if progress == nil {
		return fmt.Errorf("session analysis is missing chunk_preparation")
	}
	r.report.ChunkPreparation = progress
	if want := r.opts.ExpectedChunkAnalysisBackend; want != "" {
		claimed, other := progress.AICloudTasks, progress.AIRedis
		if want == "redis" {
			claimed, other = progress.AIRedis, progress.AICloudTasks
		}
		if claimed == 0 || claimed != len(r.receipts) || other != 0 {
			return fmt.Errorf("expected all %d chunk analyses claimed on %q, got cloud_tasks=%d redis=%d",
				len(r.receipts), want, progress.AICloudTasks, progress.AIRedis)
		}
		fmt.Fprintf(r.out, "[chunk:analysis-with-session] claimed=%d execution_backend=%q\n", claimed, want)
	}
	if want := r.opts.ExpectedCoordinateBackend; want != "" {
		if progress.CoordinateExecutionBackend != want {
			return fmt.Errorf("expected coordinate execution backend %q, got %q", want, progress.CoordinateExecutionBackend)
		}
		fmt.Fprintf(r.out, "[media:coordinate] execution_backend=%q\n", progress.CoordinateExecutionBackend)
	}
	if want := r.opts.ExpectedMergeBackend; want != "" {
		if progress.MergeExecutionBackend != want {
			return fmt.Errorf("expected merge execution backend %q, got %q", want, progress.MergeExecutionBackend)
		}
		fmt.Fprintf(r.out, "[merge] execution_backend=%q\n", progress.MergeExecutionBackend)
	}
	if want := r.opts.ExpectedPrepareAnalysisBackend; want != "" {
		if progress.AnalysisPreparationExecutionBackend != want {
			return fmt.Errorf("expected prepare analysis execution backend %q, got %q", want, progress.AnalysisPreparationExecutionBackend)
		}
		fmt.Fprintf(r.out, "[media:prepare_analysis] execution_backend=%q\n", progress.AnalysisPreparationExecutionBackend)
	}
	if want := r.opts.ExpectedVideoAnalysisBackend; want != "" {
		if progress.VideoAnalysisExecutionBackend != want {
			return fmt.Errorf("expected video analysis execution backend %q, got %q", want, progress.VideoAnalysisExecutionBackend)
		}
		fmt.Fprintf(r.out, "[video:analysis] execution_backend=%q\n", progress.VideoAnalysisExecutionBackend)
	}
	if want := r.opts.ExpectedPass2PollBackend; want != "" {
		if progress.Pass2PollExecutionBackend != want {
			return fmt.Errorf("expected Pass 2 poll execution backend %q, got %q", want, progress.Pass2PollExecutionBackend)
		}
		fmt.Fprintf(r.out, "[video:pass2_poll] execution_backend=%q\n", progress.Pass2PollExecutionBackend)
	}
	if want := r.opts.ExpectedPass2SegmentBackend; want != "" {
		if progress.Pass2SegmentExecutionBackend != want {
			return fmt.Errorf("expected Pass 2 segment execution backend %q, got %q", want, progress.Pass2SegmentExecutionBackend)
		}
		fmt.Fprintf(r.out, "[video:pass2_segment] execution_backend=%q\n", progress.Pass2SegmentExecutionBackend)
	}
	if want := r.opts.ExpectedFinalizeBackend; want != "" {
		if progress.FinalizeExecutionBackend != want {
			return fmt.Errorf("expected finalize execution backend %q, got %q", want, progress.FinalizeExecutionBackend)
		}
		fmt.Fprintf(r.out, "[video:finalize] execution_backend=%q\n", progress.FinalizeExecutionBackend)
	}
	want := r.opts.ExpectedPrepareChunkBackend
	if want == "" {
		return nil
	}
	// Every receipt requires one native output. Merge can also require normalized copies.
	if progress.NativeReady <= 0 || progress.NativeReady != len(r.receipts) || progress.Total < progress.NativeReady {
		return fmt.Errorf("chunk preparation has %d native ready for %d receipts, %d total", progress.NativeReady, len(r.receipts), progress.Total)
	}
	ready, other := progress.CloudTasksReady, progress.RedisReady
	if want == "redis" {
		ready, other = progress.RedisReady, progress.CloudTasksReady
	}
	if ready != progress.Total || other != 0 {
		return fmt.Errorf("expected all %d chunk preparations ready on %q, got cloud_tasks=%d redis=%d",
			progress.Total, want, progress.CloudTasksReady, progress.RedisReady)
	}
	fmt.Fprintf(r.out, "[chunk_preparation] native_ready=%d total=%d execution_backend=%q\n", progress.NativeReady, progress.Total, want)
	return nil
}

func (r *replayRun) waitAnalysisSummary(ctx context.Context, remaining time.Duration) error {
	if remaining <= 0 {
		return fmt.Errorf("analysis deadline expired before summary verification")
	}
	path := "/sessions/" + r.report.SessionID + "/agentic-highlights?profile_id=10"
	return r.poll(ctx, remaining, "analysis summary", func(ctx context.Context) (bool, error) {
		var response struct {
			Enabled  bool               `json:"enabled"`
			Analysis EnrichmentProgress `json:"analysis"`
			Summary  db.JSONDocument    `json:"summary"`
		}
		if err := r.client.json(ctx, http.MethodGet, path, nil, &response); err != nil {
			return false, err
		}
		// The original /analysis snapshot can still contain the running base summary.
		r.report.Analysis.AnalysisSummary = response.Summary
		if r.opts.ExpectedEnrichmentBackend != "" || r.opts.ExpectedLightModel != "" {
			r.report.Enrichment = &response.Analysis
		}
		var summary struct {
			Status           string `json:"status"`
			RunID            string `json:"run_id"`
			Stage            string `json:"stage"`
			AgenticRunID     string `json:"agentic_run_id"`
			ExecutionBackend string `json:"execution_backend"`
			Result           struct {
				Overview string `json:"overview"`
			} `json:"result"`
		}
		if err := json.Unmarshal(response.Summary, &summary); err != nil {
			return false, fmt.Errorf("decode analysis summary: %w", err)
		}
		ready, err := validateEnrichmentProgress(response.Enabled, response.Analysis, summary.AgenticRunID, r.opts.ExpectedEnrichmentBackend, r.opts.ExpectedLightModel)
		if err != nil {
			return false, err
		}
		switch summary.Status {
		case "", "pending", "running", "stale":
			return false, nil
		case "completed":
		default:
			return false, fmt.Errorf("analysis summary %s: %s", summary.RunID, summary.Status)
		}
		if strings.TrimSpace(summary.RunID) == "" || strings.TrimSpace(summary.Result.Overview) == "" {
			return false, fmt.Errorf("completed analysis summary requires run_id and result.overview")
		}
		if want := r.opts.ExpectedSummaryBackend; want != "" && summary.ExecutionBackend != want {
			return false, fmt.Errorf("analysis summary %s used backend %q, expected %q", summary.RunID, summary.ExecutionBackend, want)
		}
		if !ready {
			return false, nil
		}
		if r.opts.ExpectedEnrichmentBackend != "" || r.opts.ExpectedLightModel != "" {
			if summary.Stage != "agentic" {
				return false, fmt.Errorf("analysis summary %s did not include agentic observations", summary.RunID)
			}
			fmt.Fprintf(r.out, "[enrichment] run_id=%s highlights=%d execution_backend=%q\n",
				response.Analysis.RunID, len(response.Analysis.Items), response.Analysis.ExecutionBackend)
		}
		fmt.Fprintf(r.out, "[analysis_summary] status=%s run_id=%s stage=%s execution_backend=%q\n",
			summary.Status, summary.RunID, summary.Stage, summary.ExecutionBackend)
		return true, nil
	})
}

// Use the ledger for both stages. An Agentic call alone must not count as
// evidence that an ordinary lightweight call reached the selected model.
func (r *replayRun) checkModelUsage(ctx context.Context) error {
	var usage cost.SessionCostResponse
	path := "/sessions/" + r.report.SessionID + "/cost?profile_id=10"
	if err := r.client.json(ctx, http.MethodGet, path, nil, &usage); err != nil {
		return err
	}
	if usage.SessionID != r.report.SessionID {
		return fmt.Errorf("model usage session_id mismatch")
	}
	r.report.ModelTokens = make(map[string]map[string]int64)
	for _, task := range usage.ByTaskType {
		r.report.ModelTokens[task.Key] = task.ModelTokens
		fmt.Fprintf(r.out, "[model_usage] task=%s tokens=%v\n", task.Key, task.ModelTokens)
	}
	return validateModelUsage(r.report.ModelTokens, r.opts.ExpectedLightModel)
}

func (r *replayRun) waitHardSub(ctx context.Context, remaining time.Duration) error {
	if remaining <= 0 {
		return fmt.Errorf("analysis deadline expired before hardsub verification")
	}
	var requested struct {
		TaskID string `json:"task_id"`
	}
	reqBody := map[string]any{
		"session_id": r.report.SessionID,
		"profile_id": targetProfileID,
		"enable_tts": false,
	}
	if err := r.client.json(ctx, http.MethodPost, "/generate-hardsub", reqBody, &requested); err != nil {
		return fmt.Errorf("request manual hardsub: %w", err)
	}
	expectedRunID := strings.TrimSpace(requested.TaskID)
	if expectedRunID == "" {
		return fmt.Errorf("manual hardsub returned empty task_id")
	}
	path := "/sessions/" + r.report.SessionID + "/hardsub-status?profile_id=10"
	return r.poll(ctx, remaining, "hardsub", func(ctx context.Context) (bool, error) {
		var progress HardSubProgress
		if err := r.client.json(ctx, http.MethodGet, path, nil, &progress); err != nil {
			return false, err
		}
		if progress.RunID != "" && progress.RunID != expectedRunID {
			return false, fmt.Errorf("hardsub run_id changed during verification")
		}
		if previous := r.report.HardSub; previous != nil && previous.RunID != "" && progress.RunID != previous.RunID {
			return false, fmt.Errorf("hardsub run_id changed during verification")
		}
		r.report.HardSub = &progress
		switch progress.Status {
		case "none", "pending", "running":
			return false, nil
		case "completed":
		case "failed", "skipped":
			return false, fmt.Errorf("hardsub %s: %s", progress.RunID, progress.Status)
		default:
			return false, fmt.Errorf("unknown hardsub status")
		}
		if strings.TrimSpace(progress.RunID) == "" || !progress.Available {
			return false, fmt.Errorf("completed hardsub requires run_id and available video")
		}
		if want := r.opts.ExpectedHardSubBackend; progress.ExecutionBackend != want {
			return false, fmt.Errorf("hardsub %s used backend %q, expected %q", progress.RunID, progress.ExecutionBackend, want)
		}
		if progress.EnableTTS {
			return false, fmt.Errorf("hardsub unexpectedly enabled TTS")
		}
		fmt.Fprintf(r.out, "[hardsub] run_id=%s execution_backend=%q\n", progress.RunID, progress.ExecutionBackend)
		return true, nil
	})
}

func (r *replayRun) waitInjuryAnalysis(ctx context.Context, remaining time.Duration) error {
	if remaining <= 0 {
		return fmt.Errorf("analysis deadline expired before injury analysis verification")
	}
	path := "/sessions/" + r.report.SessionID + "/injury-status?profile_id=10"
	return r.poll(ctx, remaining, "injury analysis", func(ctx context.Context) (bool, error) {
		var progress InjuryProgress
		if err := r.client.json(ctx, http.MethodGet, path, nil, &progress); err != nil {
			return false, err
		}
		r.report.Injury = &progress
		switch progress.Status {
		case "none", "pending", "running":
			return false, nil
		case "completed":
		case "failed":
			return false, fmt.Errorf("injury analysis %s: %s", progress.RunID, progress.Status)
		default:
			return false, fmt.Errorf("unknown injury analysis status")
		}
		if strings.TrimSpace(progress.RunID) == "" || !progress.Available {
			return false, fmt.Errorf("completed injury analysis requires run_id and available output")
		}
		if want := r.opts.ExpectedInjuryBackend; progress.ExecutionBackend != want {
			return false, fmt.Errorf("injury analysis %s used backend %q, expected %q", progress.RunID, progress.ExecutionBackend, want)
		}
		fmt.Fprintf(r.out, "[injury_analysis] run_id=%s execution_backend=%q\n", progress.RunID, progress.ExecutionBackend)
		return true, nil
	})
}

func (r *replayRun) poll(ctx context.Context, timeout time.Duration, description string, check func(context.Context) (bool, error)) error {
	stageCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	deadline := r.opts.Now().Add(timeout)
	timedOut := func() error { return fmt.Errorf("%s timed out after %s", description, timeout) }
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !r.opts.Now().Before(deadline) || stageCtx.Err() != nil {
			return timedOut()
		}
		ready, err := check(stageCtx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !r.opts.Now().Before(deadline) || stageCtx.Err() != nil {
			return timedOut()
		}
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		if err = writeJSON(filepath.Join(r.dir, "report.json"), r.report); err != nil {
			return err
		}
		delay := deadline.Sub(r.opts.Now())
		if delay > r.opts.PollInterval {
			delay = r.opts.PollInterval
		}
		if err = r.opts.Wait(stageCtx, delay); err != nil {
			if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				return timedOut()
			}
			return err
		}
	}
}

func (r *replayRun) checkVideo(ctx context.Context, kind string) error {
	var download struct {
		URL       string `json:"download_url"`
		SessionID string `json:"session_id"`
		Kind      string `json:"kind"`
	}
	path := "/video-download/" + r.report.SessionID + "?profile_id=10&kind=" + kind
	if err := r.client.json(ctx, http.MethodGet, path, nil, &download); err != nil {
		return err
	}
	if download.SessionID != r.report.SessionID || download.Kind != kind {
		return fmt.Errorf("%s video identity mismatch", kind)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, download.URL, nil)
	if err != nil || req.URL.Host == "" || (req.URL.Scheme != "https" && req.URL.Scheme != "http") || req.URL.User != nil {
		return fmt.Errorf("invalid %s download URL", kind)
	}
	resp, err := r.client.http.Do(req)
	if err != nil {
		return fmt.Errorf("download %s video failed", kind)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s download returned HTTP %d", kind, resp.StatusCode)
	}
	filename := filepath.Join(r.dir, kind+".mp4")
	f, err := os.OpenFile(filename, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	const maxBytes = 1 << 30
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, maxBytes+1))
	closeErr := f.Close()
	if err = errors.Join(copyErr, closeErr); err != nil {
		return err
	}
	if n > maxBytes {
		return fmt.Errorf("%s video exceeds 1 GiB download limit", kind)
	}
	duration, _, err := probeVideo(ctx, filename)
	if err != nil {
		return err
	}
	want := expectedMergedMediaDuration(r.report.Fixture, r.report.ChunkResults)
	if kind == "hardsubbed" {
		r.report.HardSubDurationSecs = duration
		want = r.report.MergedDurationSecs
	} else {
		r.report.MergedDurationSecs = duration
	}
	if !near(duration, want, 1/r.report.Fixture.FPS+0.001) {
		return fmt.Errorf("%s duration %.6fs differs from verified media %.6fs", kind, duration, want)
	}
	return nil
}
