package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/storage"
	"github.com/wod-strategist/api/internal/wodeval"
	"github.com/wod-strategist/api/internal/workoutprogress"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	TypeSessionDebugReanalysis = "session:debug-reanalysis"

	sessionDebugPromptVersion = "session-continuous-observations-v4"
	sessionDebugSchemaVersion = "session-reanalysis-progress-v2"
	sessionDebugMaxRetries    = 2
)

type SessionDebugReanalysisPayload struct {
	RunID uint `json:"run_id"`
}

type cachedSessionDebugSegment struct {
	Start    string `json:"start"`
	End      string `json:"end"`
	Type     string `json:"type"`
	Model    string `json:"model"`
	Analysis string `json:"analysis"`
}

type sessionDebugContext struct {
	WODDescription string
	WorkoutType    string
	MovementHints  db.JSONDocument
	Injuries       []string
	Segments       []Segment
	// SkippedSegments are verified chunk media classified as non-exercise.
	SkippedSegments []Segment
	// ChunkTimelineAvailable is true when any chunk has verified media offsets.
	ChunkTimelineAvailable bool
	// TimelineRebuildFailed fingerprints the chunk rows whose legacy timeline
	// rebuild failed in this run; the run snapshot records it.
	TimelineRebuildFailed string
	Corrections           []sessionDebugCorrection
	TimelineChunks        []timelineChunk
}

type sessionDebugCorrection struct {
	FeedbackID     uint     `json:"feedback_id"`
	Revision       int      `json:"revision"`
	ChunkID        uint     `json:"chunk_id"`
	Category       string   `json:"category"`
	MovementName   string   `json:"movement_name,omitempty"`
	ActivityState  string   `json:"activity_state,omitempty"`
	FatigueState   string   `json:"fatigue_state,omitempty"`
	MediaStartSecs *float64 `json:"media_start_secs,omitempty"`
	MediaEndSecs   *float64 `json:"media_end_secs,omitempty"`
}

func NewSessionDebugReanalysisTask(runID uint) (*asynq.Task, error) {
	if runID == 0 {
		return nil, errors.New("run_id is required")
	}
	payload, err := json.Marshal(SessionDebugReanalysisPayload{RunID: runID})
	if err != nil {
		return nil, fmt.Errorf("marshal session debug re-analysis payload: %w", err)
	}
	return asynq.NewTask(TypeSessionDebugReanalysis, payload), nil
}

// HandleSessionDebugReanalysisTask creates a whole-workout debug candidate.
// It never writes analysis_results or enqueues highlights, hardsubs, injury,
// subtitle, or TTS work.
func (w *Worker) handleSessionDebugReanalysisTask(ctx context.Context, task *asynq.Task) error {
	started := time.Now()
	var payload SessionDebugReanalysisPayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil || payload.RunID == 0 {
		return fmt.Errorf("invalid session debug re-analysis payload: %w", asynq.SkipRetry)
	}
	if w.DB == nil {
		return fmt.Errorf("session debug re-analysis database is not configured: %w", asynq.SkipRetry)
	}

	retryCount, _ := asynq.GetRetryCount(ctx)
	var run db.SessionReanalysisRun
	if err := w.DB.WithContext(ctx).First(&run, payload.RunID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("session debug re-analysis run not found: %w", asynq.SkipRetry)
		}
		return fmt.Errorf("load session debug re-analysis run: %w", err)
	}
	if isSessionReanalysisTerminal(run.Status) {
		return nil
	}
	if w.StorageClient == nil || w.GeminiClient == nil {
		_ = w.completeSessionDebugRun(ctx, run.ID, db.SessionReanalysisStatusFailed, started, map[string]any{
			"safe_error": "The session re-analysis worker is not configured.",
		})
		return fmt.Errorf("session debug dependencies are not configured: %w", asynq.SkipRetry)
	}

	now := time.Now().UTC()
	claim := w.DB.WithContext(ctx).Model(&db.SessionReanalysisRun{}).Where("status IN ?", []string{"QUEUED", "RUNNING"}).
		Where("id = ? AND status = ?", run.ID, db.SessionReanalysisStatusQueued).
		Updates(map[string]any{"status": db.SessionReanalysisStatusRunning, "started_at": now, "safe_error": ""})
	if claim.Error != nil {
		return fmt.Errorf("claim session debug re-analysis: %w", claim.Error)
	}
	if claim.RowsAffected == 0 {
		return nil
	}

	if err := validateSessionDebugSource(run.SourceGCSURI, w.BucketName); err != nil {
		return w.finishSessionDebugUnavailable(ctx, run.ID, db.SessionReanalysisStatusVideoUnavailable, started,
			"The session video is unavailable.")
	}
	target, err := w.loadSessionDebugContext(ctx, run.SessionID, run.ProfileID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return w.finishSessionDebugUnavailable(ctx, run.ID, db.SessionReanalysisStatusContextUnavailable, started,
				"The workout context is unavailable.")
		}
		return w.failSessionDebugRun(ctx, run.ID, retryCount, started, "The workout context could not be loaded.", err)
	}

	if strings.TrimSpace(run.WODDescription) != "" {
		target.WODDescription = strings.TrimSpace(run.WODDescription)
	}

	file, uploadBytes, err := w.prepareSessionDebugGeminiFile(ctx, &run)
	if err != nil {
		return w.failSessionDebugRun(ctx, run.ID, retryCount, started, "The session video could not be prepared.", err)
	}
	defer file.removeLocal()
	p := VideoAnalysisPayload{
		SessionID: run.SessionID, ProfileID: run.ProfileID, WorkoutType: target.WorkoutType,
		Movements: movementHintsFromDocument(target.MovementHints), Injuries: target.Injuries,
		WODDescription: target.WODDescription,
	}
	promptCorrections := mappedSessionDebugCorrections(target.Corrections)
	correctionContext := buildSessionDebugCorrectionContext(promptCorrections)
	segments, skippedSegments := target.Segments, target.SkippedSegments
	// Stored observations are a fallback only when no chunk has a verified
	// interval; chunks excluded by classification or corrections stay excluded.
	if len(segments) == 0 && !target.ChunkTimelineAvailable {
		segments, skippedSegments = w.storedProgressSegments(ctx, run.SessionID, run.ProfileID, target.WorkoutType, file)
	}
	var aggregate gemini.TokenUsage
	var promptRecord strings.Builder
	apiCalls := 0
	model := ""
	if len(segments) == 0 {
		indexPrompt := w.buildIndexPrompt(p, file.Duration) + correctionContext
		promptRecord.WriteString(indexPrompt)
		indexOutput, usage, indexErr := w.GeminiClient.IndexVideo(ctx, file.URI, chunkDebugMIMEType(file.MIMEType), indexPrompt)
		apiCalls++
		w.saveTokenUsage(run.SessionID, run.ProfileID, "session:reanalysis", usage)
		addSessionDebugUsage(&aggregate, usage)
		if indexErr == nil {
			indexed := parseSegments(indexOutput)
			// Drop out-of-range pieces before merging so one hallucinated piece
			// cannot void a touching valid one.
			if file.Duration > 0 {
				indexed = filterSessionDebugSegments(indexed, file.Duration)
			}
			segments, skippedSegments = filterExerciseAndUnknownSegments(indexed, target.WorkoutType)
		}
		if len(segments) == 0 && file.Duration > 0 {
			segments = []Segment{{Start: "0:00", End: formatDuration(file.Duration), Type: "Full Video", Description: "Entire workout"}}
		}
		if len(segments) == 0 {
			return w.finishSessionDebugUnavailable(ctx, run.ID, db.SessionReanalysisStatusContextUnavailable, started,
				"No exact workout segments are available.")
		}
	}
	if file.Duration > 0 {
		segments = filterSessionDebugSegments(segments, file.Duration)
		if len(segments) == 0 {
			return w.finishSessionDebugUnavailable(ctx, run.ID, db.SessionReanalysisStatusContextUnavailable, started,
				"No exact workout segments are available within the session video.")
		}
	}
	var storedStart struct {
		Seconds json.RawMessage `json:"seconds"`
	}
	_ = json.Unmarshal(run.WODStartRequest, &storedStart)
	wodStartRequest := storedStart.Seconds
	observeWODUsage := func(task string, usage *gemini.TokenUsage) {
		if usage == nil {
			return
		}
		apiCalls++
		w.saveTokenUsageForRequest(p.SessionID, p.ProfileID, task, sessionReanalysisTaskRequestKey(run.ID, task), usage)
		addSessionDebugUsage(&aggregate, usage)
	}
	newWOD := NormalizeWorkoutType(p.WorkoutType) == WorkoutTypeWOD
	wodStart := wodeval.Start{}
	wodComplete := true
	if newWOD {
		if len(wodStartRequest) > 0 && string(wodStartRequest) != "null" {
			var seconds float64
			if json.Unmarshal(wodStartRequest, &seconds) != nil || seconds >= file.Duration.Seconds() {
				return w.finishSessionDebugUnavailable(ctx, run.ID, db.SessionReanalysisStatusContextUnavailable, started, "The start must be inside the original video.")
			}
		}
		wodStart = w.detectWODStart(ctx, p, &gemini.UploadResult{FileURI: file.URI, MIMEType: chunkDebugMIMEType(file.MIMEType), VideoDuration: file.Duration}, segments, wodStartRequest, observeWODUsage)
		if len(wodStartRequest) > 0 && string(wodStartRequest) != "null" && wodStart.Status != "confirmed" {
			return w.finishSessionDebugUnavailable(ctx, run.ID, db.SessionReanalysisStatusContextUnavailable, started, "The start must precede the last confirmed exercise.")
		}
		segments = trimWODSegments(segments, wodStart)
		wodComplete = w.wodCoverageComplete(ctx, p, wodStart)
	}
	evalVersion := w.wodEvaluationVersion(ctx, p)
	if newWOD {
		evalVersion = wodeval.Version
	}

	reusableSegments := w.loadReusableSessionDebugSegments(ctx, &run)
	buildContextSnapshot := func(completed map[string]cachedSessionDebugSegment) []byte {
		snapshot := map[string]any{
			"session_id": run.SessionID, "profile_id": run.ProfileID,
			"profile_context": w.lookupProfileString(run.ProfileID),
			"appearance":      w.buildTargetPersonContext(run.ProfileID, run.SessionID),
			"wod_description": target.WODDescription, "workout_type": target.WorkoutType,
			"movement_hints": movementHintsFromDocument(target.MovementHints),
			"injuries":       target.Injuries, "confirmed_corrections": target.Corrections,
			"prompt_corrections":        promptCorrections,
			"unmapped_correction_count": len(target.Corrections) - len(promptCorrections),
			"wod_start":                 wodStart, "wod_evaluation_version": evalVersion,
			"segments": segments, "source_gcs_uri": run.SourceGCSURI,
			"prompt_version": sessionDebugPromptVersion, "schema_version": sessionDebugSchemaVersion,
		}
		if len(completed) > 0 {
			snapshot["completed_segments"] = completed
		}
		if target.TimelineRebuildFailed != "" {
			snapshot["timeline_rebuild_failed"] = target.TimelineRebuildFailed
		}
		raw, _ := json.Marshal(snapshot)
		return raw
	}
	contextSnapshot := buildContextSnapshot(nil)
	if err := w.DB.WithContext(ctx).Model(&db.SessionReanalysisRun{}).Where("status IN ?", []string{"QUEUED", "RUNNING"}).Where("id = ?", run.ID).Updates(map[string]any{
		"source_context_snapshot": string(contextSnapshot), "prompt_version": sessionDebugPromptVersion,
		"schema_version": sessionDebugSchemaVersion, "workout_type": target.WorkoutType,
	}).Error; err != nil {
		return w.failSessionDebugRun(ctx, run.ID, retryCount, started, "The re-analysis state could not be saved.", err)
	}

	wodContext := buildWODContext(target.WODDescription)
	assessmentContext := buildSessionDebugAssessmentContext(target.Corrections)
	var wodEvidence []wodSegmentEvidence
	var progressIntervals []workoutprogress.Interval
	progressGaps := skippedNonExerciseGaps(skippedSegments, segments)
	defaultClientModel := ""
	if provider, ok := w.GeminiClient.(interface{ Model() string }); ok {
		defaultClientModel = provider.Model()
	}

	type sessionDebugSegmentOutcome struct {
		valid    bool
		reused   bool
		cacheKey string
		model    string
		analysis string
		usage    *gemini.TokenUsage
		err      error
		start    time.Duration
		end      time.Duration
	}
	minClipStart := 0.0
	if wodStart.Status == "confirmed" && wodStart.Seconds != nil {
		minClipStart = *wodStart.Seconds
	}
	windows := splitPass2WindowsWithNaturalBoundaries(
		segments,
		progressGaps,
		w.sessionCaptureDiscontinuities(ctx, run.SessionID, run.ProfileID),
		minClipStart,
		target.TimelineChunks,
	)
	trackingRefs := w.loadTrackingReferences(ctx, run.SessionID, run.ProfileID)
	segOutcomes := make([]sessionDebugSegmentOutcome, len(windows))
	sem := make(chan struct{}, maxConcurrentSegmentAnalyses)
	var wg sync.WaitGroup

	for i, win := range windows {
		segment := win.Seg
		start, end := convertToSeconds(segment.Start), convertToSeconds(segment.End)
		if end <= start {
			continue
		}
		segCorrections := correctionsForSegment(promptCorrections, start.Seconds(), end.Seconds())
		prompt := w.buildSegmentAnalysisPrompt(p, segment, wodContext, "", false)
		trackingPrompt, trackingImages := w.pass2TrackingInputs(ctx, trackingRefs, start.Seconds(), end.Seconds())
		prompt += trackingPrompt
		if newWOD {
			prompt += wodSegmentEvidencePrompt
		}
		prompt += buildSessionDebugCorrectionContext(segCorrections)
		prompt += ObservationOnlyOutputCheckPrompt
		plannedMode := chunkDebugAnalysisMode(file.LocalPath != "", end-start)
		promptRecord.WriteString(prompt + "\n#analysis-mode:" + plannedMode)

		selectedModel := resolveReanalysisModelWithDefault(run.Model, defaultClientModel)
		if strings.TrimSpace(run.Model) == "" && isUnknownSegment(segment) {
			selectedModel = gemini.ModelHydrogen4
		}
		cacheKey := sessionDebugSegmentCacheKey(selectedModel, plannedMode, segment.Start, segment.End, prompt)
		if cached, ok := reusableSegments[cacheKey]; ok && strings.TrimSpace(cached.Analysis) != "" {
			cachedModel := cached.Model
			if cachedModel == "" {
				cachedModel = selectedModel
			}
			segOutcomes[i] = sessionDebugSegmentOutcome{
				valid:    true,
				reused:   true,
				cacheKey: cacheKey,
				model:    cachedModel,
				analysis: cached.Analysis,
				start:    start,
				end:      end,
			}
			continue
		}

		wg.Add(1)
		go func(idx int, seg Segment, segStart, segEnd time.Duration, segPrompt, segModel, mode string, images [][]byte) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			var (
				analysis string
				sheets   []FrameGridSheet
				usage    *gemini.TokenUsage
				callErr  error
			)
			if mode == debugAnalysisModeFrameGrid {
				analysis, sheets, usage, callErr = w.AnalyzeVideoIntervalWithFrameGrids(
					ctx, file.LocalPath, segStart, segEnd, segPrompt, segModel, FrameGridOptions{ReferenceImages: images},
				)
			}
			if mode == debugAnalysisModeVideo || (callErr != nil && len(sheets) == 0) {
				mode = debugAnalysisModeVideo
				if callErr != nil {
					w.logger.Warn("frame grid extraction failed for session debug segment; falling back to video segment analysis",
						zap.Uint("run_id", run.ID),
						zap.Duration("start", segStart),
						zap.Duration("end", segEnd),
						zap.Error(callErr))
				}
				if len(images) > 0 {
					analysis, usage, callErr = w.GeminiClient.AnalyzeSegmentWithModelAndImages(
						ctx, file.URI, chunkDebugMIMEType(file.MIMEType), segStart, segEnd, segPrompt, segModel, images,
					)
				} else {
					analysis, usage, callErr = w.GeminiClient.AnalyzeSegmentWithModel(
						ctx, file.URI, chunkDebugMIMEType(file.MIMEType), segStart, segEnd, segPrompt, segModel,
					)
				}
			}
			resolvedModel := segModel
			if usage != nil && usage.Model != "" {
				resolvedModel = usage.Model
			}
			segOutcomes[idx] = sessionDebugSegmentOutcome{
				valid:    true,
				reused:   false,
				cacheKey: sessionDebugSegmentCacheKey(segModel, mode, seg.Start, seg.End, segPrompt),
				model:    resolvedModel,
				analysis: analysis,
				usage:    usage,
				err:      callErr,
				start:    segStart,
				end:      segEnd,
			}
		}(i, segment, start, end, prompt, selectedModel, plannedMode, trackingImages)
	}
	wg.Wait()

	var output strings.Builder
	var highlightCandidates []highlightCandidate
	completedSegments := make(map[string]cachedSessionDebugSegment, len(windows))
	skippedCalls := 0
	var firstErr error
	failedSegment := 0

	for i, win := range windows {
		segment := win.Seg
		res := segOutcomes[i]
		if !res.valid {
			continue
		}
		if !res.reused {
			apiCalls++
			w.saveTokenUsage(run.SessionID, run.ProfileID, "session:reanalysis", res.usage)
			addSessionDebugUsage(&aggregate, res.usage)
		} else {
			skippedCalls++
		}
		if res.err != nil || strings.TrimSpace(res.analysis) == "" {
			if firstErr == nil {
				firstErr = res.err
				if firstErr == nil {
					firstErr = errors.New("empty session debug segment result")
				}
				failedSegment = i + 1
			}
			continue
		}
		completedSegments[res.cacheKey] = cachedSessionDebugSegment{
			Start:    segment.Start,
			End:      segment.End,
			Type:     segment.Type,
			Model:    res.model,
			Analysis: res.analysis,
		}
		if res.model != "" {
			model = res.model
		}
		observedIntervals, observedGaps := parseWorkoutObservations(res.analysis, segment, i)
		observedIntervals, observedGaps = ownWindowObservations(observedIntervals, observedGaps, win)
		progressIntervals = append(progressIntervals, observedIntervals...)
		progressGaps = append(progressGaps, observedGaps...)
		if newWOD && !isFullyObservedRestWindow(win.core(), observedIntervals, observedGaps) {
			if evidence, ok := decodeWODEvidenceList(res.analysis, segment); ok {
				wodEvidence = append(wodEvidence, clipWODEvidence(evidence, win)...)
			} else if !strings.Contains(res.analysis, "```wod_evidence") {
				if fallback, ok := wodEvidenceFromObservedIntervals(observedIntervals); ok {
					wodEvidence = append(wodEvidence, fallback...)
				} else {
					wodComplete = false
				}
			} else {
				wodComplete = false
			}
		}
		highlightCandidates = append(highlightCandidates, parseHighlightCandidates(res.analysis, highlightSource{
			Index: i, Start: res.start.Seconds(), End: res.end.Seconds(), Movement: segment.Type, HasBounds: true, HardGapBoundary: !win.Split,
		})...)
		headerSeg := segment
		if !win.Split {
			headerSeg = win.core()
		}
		output.WriteString(fmt.Sprintf("\n\n---\n## 세그먼트 %d: %s (%s ~ %s)\n\n%s", i+1, headerSeg.Type, headerSeg.Start, headerSeg.End, res.analysis))
	}
	sortWODEvidence(wodEvidence)

	if firstErr != nil {
		if len(completedSegments) > 0 {
			// Checkpoint completed segments even after the task deadline cancelled
			// ctx, so a retry resumes instead of paying for every segment again.
			persistCtx, cancel := sessionDebugPersistContext(ctx)
			_ = w.DB.WithContext(persistCtx).Model(&db.SessionReanalysisRun{}).Where("status IN ?", []string{"QUEUED", "RUNNING"}).Where("id = ?", run.ID).Updates(map[string]any{
				"source_context_snapshot": string(buildContextSnapshot(completedSegments)),
			}).Error
			cancel()
		}
		w.logger.Warn("session debug segment failed", zap.Uint("run_id", run.ID), zap.Int("segment", failedSegment), zap.Error(firstErr))
		return w.failSessionDebugRun(ctx, run.ID, retryCount, started,
			"The analyzer could not complete every workout segment.", firstErr)
	}

	if strings.TrimSpace(output.String()) == "" {
		return w.failSessionDebugRun(ctx, run.ID, retryCount, started, "The analyzer could not produce a candidate.", errors.New("all session debug segments failed"))
	}
	if model == "" {
		model = defaultClientModel
	}
	analysis := output.String()
	normalizedWorkout := ""
	if NormalizeWorkoutType(p.WorkoutType) == WorkoutTypeWOD && strings.TrimSpace(p.WODDescription) != "" {
		normalizedWorkout = w.normalizeWorkout(ctx, p.SessionID, p.ProfileID, p.WODDescription, p.Movements, observeWODUsage)
	}
	progress := w.buildWorkoutProgress(ctx, p, file.URI, progressIntervals, progressGaps, file.Duration.Seconds(), normalizedWorkout)
	progressJSON, encodeErr := json.Marshal(progress)
	if encodeErr != nil {
		return w.failSessionDebugRun(ctx, run.ID, retryCount, started, "The performed observations could not be saved.", encodeErr)
	}
	var sessionScore string
	if newWOD {
		sessionScore = w.synthesizeWODWithProgress(ctx, p, wodStart, wodEvidence, wodComplete, progress, assessmentContext, observeWODUsage)
	} else {
		sessionScore = w.assessWorkoutProgress(ctx, p, progress, assessmentContext, observeWODUsage)
	}
	analysis += "\n\n```score\n" + sessionScore + "\n```"
	normalizedHighlights := consolidateHighlightCandidates(highlightCandidates, HighlightNormalizeOptions{
		VideoEndSeconds: file.Duration.Seconds(),
	})
	highlightSegments := ""
	if len(normalizedHighlights) > 0 {
		highlightSegments = MarshalHighlightSegments(normalizedHighlights)
	}
	hash := sha256.Sum256([]byte(promptRecord.String()))
	w.recordStageMetrics(run.SessionID, run.ProfileID, "session_reanalysis", "current", apiCalls, skippedCalls, uploadBytes, time.Since(started))
	return w.completeSessionDebugRun(ctx, run.ID, db.SessionReanalysisStatusCompleted, started, map[string]any{
		"source_context_snapshot": string(buildContextSnapshot(completedSegments)),
		"output":                  analysis, "highlight_segments": highlightSegments,
		"session_score": sessionScore, "workout_type": target.WorkoutType,
		"workout_progress": db.NullableJSONDocument(progressJSON),
		"model":            model, "prompt_hash": hex.EncodeToString(hash[:]),
		"prompt_tokens": aggregate.PromptTokens, "candidate_tokens": aggregate.CandidateTokens,
		"total_tokens": aggregate.TotalTokens, "safe_error": "",
	})
}

// The analysis mode is part of the key: frame-grid and video observations of
// the same prompt are not interchangeable.
func sessionDebugSegmentCacheKey(model, mode, start, end, prompt string) string {
	sum := sha256.Sum256([]byte(model + "|" + mode + "|" + start + "|" + end + "|" + prompt))
	return hex.EncodeToString(sum[:])
}

func (w *Worker) loadReusableSessionDebugSegments(ctx context.Context, run *db.SessionReanalysisRun) map[string]cachedSessionDebugSegment {
	result := make(map[string]cachedSessionDebugSegment)
	mergeFromSnapshot := func(raw []byte) {
		if len(raw) == 0 {
			return
		}
		var parsed struct {
			Completed map[string]cachedSessionDebugSegment `json:"completed_segments"`
		}
		if json.Unmarshal(raw, &parsed) != nil {
			return
		}
		for k, v := range parsed.Completed {
			if strings.TrimSpace(v.Analysis) != "" {
				result[k] = v
			}
		}
	}
	if w.DB != nil {
		var priorRuns []db.SessionReanalysisRun
		if err := w.DB.WithContext(ctx).
			Where("session_id = ? AND profile_id = ? AND source_gcs_uri = ? AND status = ? AND id <> ?",
				run.SessionID, run.ProfileID, run.SourceGCSURI, db.SessionReanalysisStatusCompleted, run.ID).
			Order("completed_at ASC, id ASC").
			Find(&priorRuns).Error; err == nil {
			for _, prior := range priorRuns {
				mergeFromSnapshot(prior.SourceContextSnapshot)
			}
		}
	}
	mergeFromSnapshot(run.SourceContextSnapshot)
	return result
}

func correctionsForSegment(corrections []sessionDebugCorrection, startSecs, endSecs float64) []sessionDebugCorrection {
	if len(corrections) == 0 {
		return nil
	}
	matched := make([]sessionDebugCorrection, 0, len(corrections))
	for _, c := range corrections {
		if c.MediaStartSecs == nil || c.MediaEndSecs == nil {
			continue
		}
		if *c.MediaStartSecs < endSecs && *c.MediaEndSecs > startSecs {
			matched = append(matched, c)
		}
	}
	return matched
}

func buildSessionDebugCorrectionContext(corrections []sessionDebugCorrection) string {
	// Only factual movement/activity labels are available to the observer.
	observational := make([]sessionDebugCorrection, 0, len(corrections))
	for _, correction := range corrections {
		if correction.MovementName == "" && correction.ActivityState == "" {
			continue
		}
		correction.FatigueState = ""
		correction.Category = "movement_activity"
		observational = append(observational, correction)
	}
	if len(observational) == 0 {
		return ""
	}
	raw, err := json.Marshal(observational)
	if err != nil {
		return ""
	}
	return fmt.Sprintf(`

## 사용자가 저장한 청크 교정 (구조화된 참고 라벨, 확정된 영상 근거 아님)
%s
- 이 목록에는 저장된 활성 교정만 포함되며 자유 텍스트 메모와 미확정 재분석 후보는 포함되지 않습니다.
- 교정은 구간을 찾는 비배타적 참고 라벨입니다. 현재 영상에서 대상 인물의 기구 접촉, 몸 위치와 동작 패턴을 다시 확인하세요.
- 영상 근거가 교정과 모순되면 영상 근거를 우선하고 Unknown 또는 실제 관찰 종목으로 판단하세요.
- 이전 평가나 피로 판단은 이 관찰 입력에 포함되지 않습니다.`, string(raw))
}

func buildSessionDebugAssessmentContext(corrections []sessionDebugCorrection) string {
	assessments := make([]sessionDebugCorrection, 0)
	for _, correction := range corrections {
		if correction.FatigueState != "" {
			assessments = append(assessments, correction)
		}
	}
	if len(assessments) == 0 {
		return ""
	}
	raw, _ := json.Marshal(assessments)
	return string(raw)
}

func mappedSessionDebugCorrections(corrections []sessionDebugCorrection) []sessionDebugCorrection {
	mapped := make([]sessionDebugCorrection, 0, len(corrections))
	for _, correction := range corrections {
		if !debugMediaIntervalValid(correction.MediaStartSecs, correction.MediaEndSecs) {
			continue
		}
		mapped = append(mapped, correction)
	}
	return mapped
}

func (w *Worker) loadSessionDebugContext(ctx context.Context, sessionID string, profileID uint) (*sessionDebugContext, error) {
	var profile db.Profile
	if err := w.DB.WithContext(ctx).Where("id = ?", profileID).First(&profile).Error; err != nil {
		return nil, err
	}
	target := &sessionDebugContext{WorkoutType: WorkoutTypeWOD, MovementHints: db.JSONDocument(`[]`)}
	var session db.Session
	if err := w.DB.WithContext(ctx).Where("session_id = ? AND profile_id = ?", sessionID, profileID).First(&session).Error; err == nil {
		target.WODDescription = session.WODDescription
		target.WorkoutType = NormalizeWorkoutType(session.WorkoutType)
		target.MovementHints = session.MovementHints
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	} else {
		// Without a sessions row the session ID prefix is the only workout type
		// source (analysis_results has none); an unprefixed ID stays a WOD.
		if fromID := workoutTypeFromSessionID(sessionID); fromID != "" {
			target.WorkoutType = fromID
		}
		var analysis db.AnalysisResult
		if analysisErr := w.DB.WithContext(ctx).Where("session_id = ? AND profile_id = ?", sessionID, profileID).
			Order("created_at DESC, id DESC").First(&analysis).Error; analysisErr == nil {
			target.WODDescription = analysis.WODDescription
		} else if !errors.Is(analysisErr, gorm.ErrRecordNotFound) {
			return nil, analysisErr
		}
	}
	if profile.Injuries != nil {
		_ = json.Unmarshal([]byte(*profile.Injuries), &target.Injuries)
	}
	corrections, err := w.loadActiveSessionDebugCorrections(ctx, sessionID, profileID)
	if err != nil {
		return nil, err
	}
	target.Corrections = corrections
	target.Segments, target.SkippedSegments, target.TimelineChunks, target.ChunkTimelineAvailable, target.TimelineRebuildFailed, err = w.buildSessionDebugSegmentsWithTimeline(ctx, sessionID, profileID, corrections, target.WorkoutType)
	if err != nil {
		return nil, err
	}
	return target, nil
}

func (w *Worker) loadActiveSessionDebugCorrections(ctx context.Context, sessionID string, profileID uint) ([]sessionDebugCorrection, error) {
	var history []db.AnalysisFeedback
	if err := w.DB.WithContext(ctx).Where("session_id = ? AND profile_id = ? AND target_type = ? AND chunk_analysis_result_id IS NOT NULL",
		sessionID, profileID, db.FeedbackTargetChunk).Order("created_at DESC, id DESC").Find(&history).Error; err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	result := make([]sessionDebugCorrection, 0)
	for _, item := range history {
		if _, ok := seen[item.FeedbackKey]; ok {
			continue
		}
		seen[item.FeedbackKey] = struct{}{}
		if item.Retracted || item.ChunkAnalysisResultID == nil {
			continue
		}
		var values struct {
			MovementName  string `json:"movement_name"`
			ActivityState string `json:"activity_state"`
			FatigueState  string `json:"fatigue_state"`
		}
		if json.Unmarshal(item.Correction, &values) != nil {
			continue
		}
		result = append(result, sessionDebugCorrection{
			FeedbackID: item.ID, Revision: item.Revision, ChunkID: *item.ChunkAnalysisResultID,
			Category: item.Category, MovementName: values.MovementName,
			ActivityState: values.ActivityState, FatigueState: values.FatigueState,
		})
	}
	return result, nil
}

// buildSessionDebugSegments returns the chunk segments to observe, the verified
// media of chunks classified as non-exercise (by chunk analysis or a saved
// correction), whether any chunk carries a verified merged-media interval, and
// the fingerprint of the chunk rows when their legacy timeline rebuild failed.
func (w *Worker) buildSessionDebugSegments(ctx context.Context, sessionID string, profileID uint, corrections []sessionDebugCorrection, workoutType string) ([]Segment, []Segment, bool, string, error) {
	segments, skipped, _, timelineAvailable, rebuildFailed, err := w.buildSessionDebugSegmentsWithTimeline(ctx, sessionID, profileID, corrections, workoutType)
	return segments, skipped, timelineAvailable, rebuildFailed, err
}

func (w *Worker) buildSessionDebugSegmentsWithTimeline(ctx context.Context, sessionID string, profileID uint, corrections []sessionDebugCorrection, workoutType string) ([]Segment, []Segment, []timelineChunk, bool, string, error) {
	var chunks []db.ChunkAnalysisResult
	if err := w.DB.WithContext(ctx).Where("session_id = ? AND profile_id = ?", sessionID, profileID).
		Order("media_start_secs ASC NULLS LAST, id ASC").Find(&chunks).Error; err != nil {
		return nil, nil, nil, false, "", err
	}
	rebuildFailed := ""
	if sessionDebugTimelineIncomplete(chunks) {
		fingerprint := sessionDebugTimelineFingerprint(chunks)
		if w.sessionDebugTimelineRebuildFailedRecently(ctx, sessionID, profileID, fingerprint) {
			// Rebuilding downloads and probes every retained chunk; repeat it
			// only after the chunk rows change or the retry window passes.
			w.logger.Info("skipping a legacy merged-media timeline rebuild that recently failed for the same chunks",
				zap.String("session_id", sessionID))
		} else if err := w.reconstructSessionDebugMediaIntervals(ctx, sessionID, profileID, chunks); err == nil {
			if err := w.DB.WithContext(ctx).Where("session_id = ? AND profile_id = ?", sessionID, profileID).
				Order("media_start_secs ASC NULLS LAST, id ASC").Find(&chunks).Error; err != nil {
				return nil, nil, nil, false, "", err
			}
		} else {
			rebuildFailed = fingerprint
			w.logger.Warn("could not rebuild the legacy merged-media timeline; unmapped chunks stay unobserved",
				zap.String("session_id", sessionID), zap.Error(err))
		}
	}
	// Duplicate rows of one retained object share its media interval. Observe
	// the object once and keep corrections saved against any of its rows.
	canonical := make(map[uint]uint, len(chunks))
	firstByPath := make(map[string]uint, len(chunks))
	for _, chunk := range chunks {
		canonical[chunk.ID] = chunk.ID
		if path := strings.TrimSpace(chunk.FilePath); path != "" {
			if first, ok := firstByPath[path]; ok {
				canonical[chunk.ID] = first
			} else {
				firstByPath[path] = chunk.ID
			}
		}
	}
	byChunk := make(map[uint][]int)
	for index := range corrections {
		owner, ok := canonical[corrections[index].ChunkID]
		if !ok {
			owner = corrections[index].ChunkID
		}
		byChunk[owner] = append(byChunk[owner], index)
	}
	recovery := IsRecoveryWorkoutType(workoutType)
	keepMovement := func(movement string) bool {
		if recovery {
			return !isWalkingActivity(movement)
		}
		return !isNonExerciseMovement(movement) || strings.EqualFold(movement, "Unknown")
	}
	timeline := make([]timelineChunk, 0, len(chunks))
	timelineAvailable := false
	for _, chunk := range chunks {
		if canonical[chunk.ID] != chunk.ID {
			continue
		}
		if !debugMediaIntervalValid(chunk.MediaStartSecs, chunk.MediaEndSecs) {
			continue
		}
		timelineAvailable = true
		tc := newTimelineChunk(chunk, workoutType)
		if !strings.EqualFold(chunk.Status, "COMPLETED") {
			// A failed chunk has no evidence; it can still be bridged when isolated.
			tc.Class, tc.Movement, tc.Candidates = chunkUnclassified, "", nil
		}
		movement := tc.Movement
		for _, correctionIndex := range byChunk[chunk.ID] {
			corrections[correctionIndex].MediaStartSecs = cloneSessionDebugFloat(chunk.MediaStartSecs)
			corrections[correctionIndex].MediaEndSecs = cloneSessionDebugFloat(chunk.MediaEndSecs)
			correction := corrections[correctionIndex]
			if correction.MovementName != "" {
				movement = strings.TrimSpace(correction.MovementName)
				tc.UserFixed = true
				tc.Class = chunkExplicitRest
				if movement != "" && keepMovement(movement) {
					tc.Class = chunkActive
				}
			}
			switch correction.ActivityState {
			case "walking", "rest_setup", "not_exercise":
				tc.Class, tc.UserFixed = chunkExplicitRest, true
			case "unknown":
				movement, tc.Class, tc.UserFixed = "Unknown", chunkActive, true
			case "exercise":
				tc.Class, tc.UserFixed = chunkActive, true
				if movement == "" {
					movement = "Unknown"
				}
			}
		}
		if tc.Class == chunkActive && movement == "" {
			movement = "Unknown"
			if recovery {
				movement = "Mobility"
			}
		}
		if tc.Class == chunkActive {
			tc.Movement, tc.Candidates = movement, addCandidate(nil, movement)
		} else {
			tc.Movement, tc.Candidates = "", nil
		}
		if len(byChunk[chunk.ID]) > 0 {
			tc.Description = "Saved user correction (non-authoritative label); revalidate from visible evidence."
		}
		timeline = append(timeline, tc)
	}
	segments, skipped := buildContinuousSegments(timeline)
	return segments, skipped, timeline, timelineAvailable, rebuildFailed, nil
}

// sessionDebugTimelineRebuildRetryAfter lets a failed legacy timeline rebuild
// be retried for unchanged chunk rows, e.g. after a missing object is restored.
const sessionDebugTimelineRebuildRetryAfter = 24 * time.Hour

// sessionDebugTimelineFingerprint identifies the chunk rows a legacy timeline
// rebuild reads.
func sessionDebugTimelineFingerprint(chunks []db.ChunkAnalysisResult) string {
	interval := func(value *float64) string {
		if value == nil {
			return "-"
		}
		return fmt.Sprintf("%.3f", *value)
	}
	hash := sha256.New()
	for _, chunk := range chunks {
		fmt.Fprintf(hash, "%d|%s|%s|%s|%s\n", chunk.ID, strings.TrimSpace(chunk.FilePath), chunk.Status,
			interval(chunk.MediaStartSecs), interval(chunk.MediaEndSecs))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// sessionDebugTimelineRebuildFailedRecently reports whether a run within the
// retry window recorded a failed rebuild of the same chunk rows.
func (w *Worker) sessionDebugTimelineRebuildFailedRecently(ctx context.Context, sessionID string, profileID uint, fingerprint string) bool {
	var count int64
	err := w.DB.WithContext(ctx).Model(&db.SessionReanalysisRun{}).
		Where("session_id = ? AND profile_id = ? AND created_at > ? AND source_context_snapshot->>'timeline_rebuild_failed' = ?",
			sessionID, profileID, time.Now().UTC().Add(-sessionDebugTimelineRebuildRetryAfter), fingerprint).
		Count(&count).Error
	return err == nil && count > 0
}

// sessionDebugTimelineIncomplete reports a completed original chunk whose
// retained object has no verified merged-media interval on any of its rows.
func sessionDebugTimelineIncomplete(chunks []db.ChunkAnalysisResult) bool {
	mapped := make(map[string]bool, len(chunks))
	for _, chunk := range chunks {
		if path := strings.TrimSpace(chunk.FilePath); path != "" && debugMediaIntervalValid(chunk.MediaStartSecs, chunk.MediaEndSecs) {
			mapped[path] = true
		}
	}
	for _, chunk := range chunks {
		path := strings.TrimSpace(chunk.FilePath)
		if strings.EqualFold(chunk.Status, "COMPLETED") && path != "" && !strings.Contains(path, "/split_chunk_") && !mapped[path] {
			return true
		}
	}
	return false
}

// reconstructSessionDebugMediaIntervals rebuilds the whole legacy concat
// timeline. It writes nothing unless every retained chunk was probed and the
// rebuilt offsets agree with already verified ones.
func (w *Worker) reconstructSessionDebugMediaIntervals(ctx context.Context, sessionID string, profileID uint, chunks []db.ChunkAnalysisResult) error {
	if w.DB == nil || w.StorageClient == nil {
		return errors.New("storage or db client unavailable")
	}
	intervals, err := w.retainedChunkTimeline(ctx, sessionID, profileID, "")
	if err != nil {
		return err
	}
	rebuilt := make(map[string]concatMediaInterval, len(intervals))
	for _, interval := range intervals {
		rebuilt[interval.FilePath] = interval
	}
	for _, chunk := range chunks {
		interval, ok := rebuilt[strings.TrimSpace(chunk.FilePath)]
		if !ok || !debugMediaIntervalValid(chunk.MediaStartSecs, chunk.MediaEndSecs) {
			continue
		}
		if math.Abs(interval.Start-*chunk.MediaStartSecs) > 0.05 || math.Abs(interval.End-*chunk.MediaEndSecs) > 0.05 {
			return fmt.Errorf("rebuilt timeline disagrees with verified offsets for chunk %d", chunk.ID)
		}
	}
	return w.persistConcatMediaIntervals(ctx, sessionID, profileID, intervals)
}

// storedProgressSegments reuses media-clock intervals of the stored
// workout_progress only when they were observed from the exact same media bytes
// or Files object. Display headers in analysis_results.output are never parsed:
// legacy headers may carry capture-clock offsets.
func (w *Worker) storedProgressSegments(ctx context.Context, sessionID string, profileID uint, workoutType string, file reusableGeminiFile) ([]Segment, []Segment) {
	var analysis db.AnalysisResult
	if err := w.DB.WithContext(ctx).Select("workout_progress").Where("session_id = ? AND profile_id = ?", sessionID, profileID).
		Order("created_at DESC, id DESC").First(&analysis).Error; err != nil {
		return nil, nil
	}
	progress, err := workoutprogress.Decode(analysis.WorkoutProgress)
	if err != nil || progress.MediaSourceID == "" || !progressSourceMatches(progress.MediaSourceID, file) {
		return nil, nil
	}
	recovery := IsRecoveryWorkoutType(workoutType)
	selected := make([]Segment, 0, len(progress.Intervals))
	skipped := make([]Segment, 0)
	for _, in := range progress.Intervals {
		seg := Segment{Start: formatSegmentTimestamp(in.Start), End: formatSegmentTimestamp(in.End), Type: "Unknown", Description: "Previously observed interval; revalidate from visible evidence."}
		switch in.Activity {
		case "exercise":
			if movement := strings.TrimSpace(in.Movement); movement != "" {
				seg.Type = movement
			}
		case "rest":
			if !recovery {
				skipped = append(skipped, Segment{Start: seg.Start, End: seg.End, Type: "Rest"})
				continue
			}
			seg.Type = "Rest"
		}
		selected = append(selected, seg)
	}
	return mergeSegmentsByMovement(selected), mergeSegmentsByMovement(skipped)
}

func progressSourceMatches(stored string, file reusableGeminiFile) bool {
	for _, path := range []string{file.URI, file.LocalPath} {
		if path == "" {
			continue
		}
		if source, err := progressMediaSource(path); err == nil && source == stored {
			return true
		}
	}
	return false
}

// filterExerciseAndUnknownSegments splits IndexVideo segments into those to
// observe and explicitly non-exercise ones. Recovery sessions keep rest/setup
// (stretch holds are routinely labelled rest) and skip only walking. An
// unlabelled segment is observed as Unknown.
func filterExerciseAndUnknownSegments(segments []Segment, workoutType string) ([]Segment, []Segment) {
	recovery := IsRecoveryWorkoutType(workoutType)
	kept := make([]Segment, 0, len(segments))
	skipped := make([]Segment, 0)
	for _, seg := range segments {
		movement := strings.TrimSpace(seg.Type)
		switch {
		case movement == "":
			seg.Type = "Unknown"
		case recovery && isWalkingActivity(movement),
			!recovery && isNonExerciseMovement(movement) && !strings.EqualFold(movement, "Unknown"):
			skipped = append(skipped, Segment{Start: seg.Start, End: seg.End, Type: "Rest"})
			continue
		}
		kept = append(kept, seg)
	}
	return mergeSegmentsByMovement(kept), mergeSegmentsByMovement(skipped)
}

func wodEvidenceFromObservedIntervals(intervals []workoutprogress.Interval) ([]wodSegmentEvidence, bool) {
	out := make([]wodSegmentEvidence, 0, len(intervals))
	for _, in := range intervals {
		if in.Activity != "exercise" || isNonExerciseMovement(in.Movement) || !activity.ValidInterval(in.Start, in.End) {
			continue
		}
		form := make([]string, 0, len(in.FormObservations)+len(in.ROMObservations))
		for _, obs := range in.FormObservations {
			if strings.TrimSpace(obs.Evidence) != "" {
				form = append(form, obs.Evidence)
			}
		}
		for _, obs := range in.ROMObservations {
			if strings.TrimSpace(obs.Evidence) != "" {
				form = append(form, obs.Evidence)
			}
		}
		pace := make([]string, 0, len(in.PaceObservations)+len(in.RepEvents))
		for _, obs := range in.PaceObservations {
			if strings.TrimSpace(obs.Evidence) != "" {
				pace = append(pace, obs.Evidence)
			}
		}
		if len(pace) == 0 {
			for _, ev := range in.RepEvents {
				if ev.Complete && strings.TrimSpace(ev.Evidence) != "" {
					pace = append(pace, ev.Evidence)
				}
			}
		}
		out = append(out, wodSegmentEvidence{
			TargetConfirmed: true,
			Movement:        in.Movement,
			StartSecs:       in.Start,
			EndSecs:         in.End,
			Form:            form,
			Pace:            pace,
		})
	}
	return out, len(out) > 0
}

// buildSessionDebugFatigueContext applies only active structured corrections
// before aggregating the original visual evidence. A saved "fatigued" value is
// never allowed to create evidence that the production chunk did not contain.
func (w *Worker) buildSessionDebugFatigueContext(ctx context.Context, sessionID string, profileID uint, corrections []sessionDebugCorrection) string {
	var chunks []db.ChunkAnalysisResult
	if err := w.DB.WithContext(ctx).Where("session_id = ? AND profile_id = ? AND status = ?", sessionID, profileID, "COMPLETED").
		Order("media_start_secs ASC NULLS LAST, id ASC").Find(&chunks).Error; err != nil {
		return ""
	}
	byChunk := make(map[uint][]sessionDebugCorrection)
	for _, correction := range corrections {
		byChunk[correction.ChunkID] = append(byChunk[correction.ChunkID], correction)
	}
	for index := range chunks {
		var signals map[string]any
		if json.Unmarshal([]byte(video_analysis.SanitizeObservedSignals(chunks[index].ObservedSignals)), &signals) != nil {
			signals = map[string]any{}
		}
		for _, correction := range byChunk[chunks[index].ID] {
			if correction.MovementName != "" {
				chunks[index].ExerciseType = correction.MovementName
				signals["movement"] = correction.MovementName
				if isNonExerciseMovement(correction.MovementName) {
					signals["fatigue_visually_established"] = false
				}
			}
			switch correction.ActivityState {
			case "walking", "rest_setup", "not_exercise":
				signals["activity_state"] = correction.ActivityState
				signals["fatigue_visually_established"] = false
			case "unknown":
				signals["activity_state"] = "unknown"
				signals["fatigue_visually_established"] = false
			case "exercise":
				signals["activity_state"] = "exercise"
			}
			switch correction.FatigueState {
			case "not_fatigued", "walking_rest", "unknown":
				signals["fatigue_visually_established"] = false
			}
		}
		if raw, err := json.Marshal(signals); err == nil {
			chunks[index].ObservedSignals = string(raw)
		}
	}
	return buildFatigueEvidenceContext(chunks)
}

func (w *Worker) prepareSessionDebugGeminiFile(ctx context.Context, run *db.SessionReanalysisRun) (reusableGeminiFile, int64, error) {
	if cached := w.findReusableSessionDebugGeminiFile(ctx, run); cached.URI != "" {
		duration, localPath, err := w.downloadAndProbeSessionDebugSource(ctx, run.SourceGCSURI)
		if err == nil {
			cached.Duration = duration
			cached.LocalPath = localPath
			return keepLocalForFrameGrids(cached), 0, nil
		}
		w.logger.Warn("could not probe cached session debug source; uploading a fresh Files object", zap.Uint("run_id", run.ID), zap.Error(err))
	}
	localPath, err := createTempFile("session-debug-reanalysis", ".mp4")
	if err != nil {
		return reusableGeminiFile{}, 0, err
	}
	if err := w.StorageClient.DownloadFile(ctx, run.SourceGCSURI, localPath); err != nil {
		_ = os.Remove(localPath)
		return reusableGeminiFile{}, 0, fmt.Errorf("download session debug source: %w", err)
	}
	var uploadBytes int64
	if info, err := os.Stat(localPath); err == nil {
		uploadBytes = info.Size()
	}
	upload, err := w.GeminiClient.UploadVideo(ctx, localPath)
	if err != nil {
		_ = os.Remove(localPath)
		if upload != nil && upload.FileName != "" {
			if deleteErr := w.GeminiClient.DeleteFile(context.Background(), upload.FileName); deleteErr != nil {
				w.logger.Warn("failed to clean up incomplete session debug upload", zap.Error(deleteErr))
			}
		}
		return reusableGeminiFile{}, uploadBytes, fmt.Errorf("upload session debug source: %w", err)
	}
	if upload.VideoDuration <= 0 {
		if seconds := w.MediaRunner.ProbeVideoDuration(ctx, localPath); seconds > 0 {
			upload.VideoDuration = secondsDuration(seconds)
		}
	}
	expires := time.Now().UTC().Add(geminiFileCacheTTL)
	_ = w.DB.WithContext(ctx).Model(&db.SessionReanalysisRun{}).Where("status IN ?", []string{"QUEUED", "RUNNING"}).Where("id = ?", run.ID).Updates(map[string]any{
		"gemini_file_uri": upload.FileURI, "gemini_file_name": upload.FileName,
		"gemini_mime_type": upload.MIMEType, "gemini_file_expires_at": expires,
	}).Error
	return keepLocalForFrameGrids(reusableGeminiFile{
		URI: upload.FileURI, Name: upload.FileName, MIMEType: upload.MIMEType,
		Expires: &expires, Duration: upload.VideoDuration, LocalPath: localPath,
	}), uploadBytes, nil
}

func (w *Worker) findReusableSessionDebugGeminiFile(ctx context.Context, run *db.SessionReanalysisRun) reusableGeminiFile {
	cutoff := time.Now().UTC().Add(time.Minute)
	if run.GeminiFileURI != "" && run.GeminiFileName != "" && run.GeminiFileExpiresAt != nil && run.GeminiFileExpiresAt.After(cutoff) && w.geminiFileStillExists(ctx, run.GeminiFileName) {
		return reusableGeminiFile{URI: run.GeminiFileURI, Name: run.GeminiFileName, MIMEType: run.GeminiMIMEType, Expires: run.GeminiFileExpiresAt}
	}
	var previous db.SessionReanalysisRun
	if err := w.DB.WithContext(ctx).Where("profile_id = ? AND session_id = ? AND source_gcs_uri = ? AND id <> ? AND gemini_file_uri <> '' AND gemini_file_name <> '' AND gemini_file_expires_at > ?",
		run.ProfileID, run.SessionID, run.SourceGCSURI, run.ID, cutoff).Order("created_at DESC").First(&previous).Error; err == nil && w.geminiFileStillExists(ctx, previous.GeminiFileName) {
		return reusableGeminiFile{URI: previous.GeminiFileURI, Name: previous.GeminiFileName, MIMEType: previous.GeminiMIMEType, Expires: previous.GeminiFileExpiresAt}
	}
	var chunk db.ChunkReanalysisRun
	if err := w.DB.WithContext(ctx).Where("profile_id = ? AND session_id = ? AND source_gcs_uri = ? AND gemini_file_uri <> '' AND gemini_file_name <> '' AND gemini_file_expires_at > ?",
		run.ProfileID, run.SessionID, run.SourceGCSURI, cutoff).Order("created_at DESC").First(&chunk).Error; err == nil && w.geminiFileStillExists(ctx, chunk.GeminiFileName) {
		return reusableGeminiFile{URI: chunk.GeminiFileURI, Name: chunk.GeminiFileName, MIMEType: chunk.GeminiMIMEType, Expires: chunk.GeminiFileExpiresAt}
	}
	return reusableGeminiFile{}
}

func (w *Worker) downloadAndProbeSessionDebugSource(ctx context.Context, sourceURI string) (time.Duration, string, error) {
	localPath, err := createTempFile("session-debug-duration", ".mp4")
	if err != nil {
		return 0, "", err
	}
	if err := w.StorageClient.DownloadFile(ctx, sourceURI, localPath); err != nil {
		_ = os.Remove(localPath)
		return 0, "", fmt.Errorf("download session debug source for duration: %w", err)
	}
	seconds := w.MediaRunner.ProbeVideoDuration(ctx, localPath)
	if seconds <= 0 {
		_ = os.Remove(localPath)
		return 0, "", errors.New("session debug source duration is unavailable")
	}
	return secondsDuration(seconds), localPath, nil
}

func validateSessionDebugSource(uri, bucketName string) error {
	bucket, object, err := storage.ParseGCSURI(uri)
	if err != nil || object == "" || (bucketName != "" && bucket != bucketName) {
		return errors.New("invalid session debug source")
	}
	return nil
}

func cloneSessionDebugFloat(value *float64) *float64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func filterSessionDebugSegments(segments []Segment, duration time.Duration) []Segment {
	filtered := make([]Segment, 0, len(segments))
	for _, segment := range segments {
		start, startOK := parseSegmentTimestamp(segment.Start)
		end, endOK := parseSegmentTimestamp(segment.End)
		if !startOK || !endOK || start < 0 || end <= start || end > duration+250*time.Millisecond {
			continue
		}
		filtered = append(filtered, segment)
	}
	return filtered
}

func addSessionDebugUsage(total *gemini.TokenUsage, usage *gemini.TokenUsage) {
	if usage == nil {
		return
	}
	total.PromptTokens += usage.PromptTokens
	total.CandidateTokens += usage.CandidateTokens
	total.TotalTokens += usage.TotalTokens
	if usage.Model != "" {
		total.Model = usage.Model
	}
}

func sessionReanalysisTaskRequestKey(runID uint, task string) string {
	return fmt.Sprintf("session-reanalysis:%d:%s", runID, strings.TrimSpace(task))
}

// sessionDebugPersistContext keeps state writes alive after the task deadline
// cancels ctx; otherwise a timed-out run stays RUNNING and is never reclaimed.
func sessionDebugPersistContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

func (w *Worker) failSessionDebugRun(ctx context.Context, runID uint, retryCount int, started time.Time, safeError string, cause error) error {
	if retryCount < sessionDebugMaxRetries {
		persistCtx, cancel := sessionDebugPersistContext(ctx)
		defer cancel()
		_ = w.DB.WithContext(persistCtx).Model(&db.SessionReanalysisRun{}).Where("status IN ?", []string{"QUEUED", "RUNNING"}).Where("id = ?", runID).Updates(map[string]any{
			"status": db.SessionReanalysisStatusQueued, "safe_error": "", "duration_ms": time.Since(started).Milliseconds(),
		}).Error
		return cause
	}
	if err := w.completeSessionDebugRun(ctx, runID, db.SessionReanalysisStatusFailed, started, map[string]any{"safe_error": safeError}); err != nil {
		return err
	}
	return fmt.Errorf("session debug re-analysis failed: %v: %w", cause, asynq.SkipRetry)
}

func (w *Worker) finishSessionDebugUnavailable(ctx context.Context, runID uint, status string, started time.Time, safeError string) error {
	return w.completeSessionDebugRun(ctx, runID, status, started, map[string]any{"safe_error": safeError})
}

func (w *Worker) completeSessionDebugRun(ctx context.Context, runID uint, status string, started time.Time, values map[string]any) error {
	now := time.Now().UTC()
	values["status"] = status
	values["duration_ms"] = time.Since(started).Milliseconds()
	values["completed_at"] = now
	persistCtx, cancel := sessionDebugPersistContext(ctx)
	defer cancel()
	if err := w.DB.WithContext(persistCtx).Model(&db.SessionReanalysisRun{}).Where("status IN ?", []string{"QUEUED", "RUNNING"}).Where("id = ?", runID).Updates(values).Error; err != nil {
		return fmt.Errorf("persist terminal session re-analysis state: %w", err)
	}
	return nil
}

func isSessionReanalysisTerminal(status string) bool {
	switch status {
	case "CANCELLED", db.SessionReanalysisStatusCompleted, db.SessionReanalysisStatusFailed,
		db.SessionReanalysisStatusVideoUnavailable, db.SessionReanalysisStatusContextUnavailable:
		return true
	default:
		return false
	}
}
