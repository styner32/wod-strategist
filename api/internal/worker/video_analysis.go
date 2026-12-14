package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	promptpkg "github.com/wod-strategist/api/internal/modules/prompt"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/movement"
	"github.com/wod-strategist/api/internal/timeline"
	"github.com/wod-strategist/api/internal/wodeval"
	"github.com/wod-strategist/api/internal/workoutprogress"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// maxAnalysisFileSizeBytes is the hard limit for video files sent to Gemini.
	// Files larger than this are rejected immediately with a FAILED analysis result.
	// The Gemini Files API struggles with very large uploads (timeouts, OOM).
	maxAnalysisFileSizeBytes = 1 << 30 // 1 GB

	videoTooLongUserMessage = "동영상 길이가 너무 깁니다 (90분 초과). 더 짧은 영상으로 시도해주세요."

	// videoAnalysisTaskTimeout is the explicit Asynq execution timeout for full
	// two-pass video analysis tasks (overrides Asynq's 30-minute default).
	videoAnalysisTaskTimeout = time.Hour

	// maxConcurrentSegmentAnalyses bounds parallel Pass 2 segment calls against
	// the already-uploaded full video file URI.
	maxConcurrentSegmentAnalyses = 5

	defaultWarmupPass2FPS = 2.0

	PersonalProfilePrompt = `
## 개인 프로필
분석의 정확도를 높이기 위해 개인 정보를 참고해주세요.`

	KnownInjuriesPrompt = `
## 알려진 부상 사항
분석의 정확도를 높이기 위해 아래 부상 사항을 참고해주세요.`

	AnalysisPrompt = `
# 운동 영상 분석 요청

## 언어 규칙
- 모든 분석 결과는 **존댓말** (~요, ~세요, ~습니다)로 작성하세요. 반말(~해, ~다, ~함)을 절대 사용하지 마세요.

## 분석 요청 사항
당신은 운동 영상 관찰자입니다. 위 컨텍스트는 참고 정보이며 실제 수행 사실은 대상 인물의 현재 영상에서 직접 확인하세요.

1. **동작·정렬·가동범위 관찰 (Movement & Posture Observations)**:
   - 현재 구간에서 직접 보이는 자세, 좌우 위치와 가동범위를 시점과 함께 기록하세요. 촬영 각도로 확인되지 않으면 확인 불가로 남기세요.
   - 현재 자세에서 평소 체형, 증상 또는 내부 상태를 추론하지 마세요.
   - 영상에서 대상 인물에게 직접 확인되고 재검증된 종목의 표준 기술(Standard)과 비교해 주세요.

2. **유지되는 동작과 위치 변화 (Maintained Motion & Position Changes)**:
   - 반복 중 유지되는 바벨 궤적, 캐치 위치, 발 간격과 정렬을 기록하세요.
   - 같은 현재 구간에서 직접 확인되는 위치 변화만 기술하고 근력·힘의 분담이나 변화 원인을 설명하지 마세요.

3. **반복 시각과 정지 시간 (Repetition Timing & Pauses)**:
   - 완료된 반복의 시작·완료 시각, 반복 사이 정지와 가동범위·정렬의 변화를 현재 구간의 **정확한 시점(분:초)**과 함께 기록하세요.
   - 변화가 보이면 현상만 기술하세요. 피로 판정, 원인 설명 또는 수행 강도 평가는 하지 마세요.

4. **개선 솔루션 (Actionable Feedback)**:
   - 직접 보인 정렬·캐치·기구 위치에 대한 짧은 동작 큐를 제시하세요. 근거가 없으면 억지로 팁을 만들지 마세요.
   - 운동 목표를 수행 사실이나 내부 상태의 근거로 사용하지 마세요.`

	HighlightSelectionPrompt = `

5. **하이라이트 시각 근거 (Highlight Evidence)**:
   - 이 응답이 분석하는 구간 안에서 대상 인물에게 직접 보이는 근거만 추출하세요.
   - 사용자 입력에만 있고 영상에서 보이지 않는 계획 종목은 포함하지 마세요. 힌트에 없는 실제 관찰 종목은 포함하세요.
   - 걷기, 휴식, 회복, 준비, 장비 세팅, Unknown은 하이라이트나 fatigue_point가 아닙니다.
   - 구간당 최대 3개만 출력하고, 근거가 없으면 빈 배열을 출력하세요. 카테고리별 개수 할당량은 없습니다.
   - 현재 구간에 여러 세트가 보이면 서로 다른 시점의 좋은 기술과 직접 보이는 정렬·동작 전환 근거를 선택하세요. 이전 구간이나 후반부의 상태를 추측하지 마세요.
   - type: positive_form(직접 보이는 좋은 기술), form_issue(직접 보이는 정렬·가동범위 교정점), technique_event(정지·템포 변화 또는 구체적인 기술·전환 장면)
	   - 동일한 연속 동작과 같은 type을 여러 조각으로 나누지 마세요. 각 start/end는 현상이 실제로 보이는 정확한 시각이어야 합니다.
	   - confidence는 해당 시각 근거가 영상에서 직접 확인된 확신도이며 0.0~1.0 숫자로 출력하세요.
   - 중요한 장면이면 tags에 key_moment를 추가하세요. 기존 항목과 겹치는 key_moment를 별도 항목으로 중복 출력하지 마세요.
   - fatigue_onset와 fatigue_point는 관찰 단계에서 출력하지 마세요. 속도·정지 변화는 technique_event, 보이는 정렬 변화는 form_issue로 기록하고 reason에 원인 해석을 넣지 마세요.
   - movement 필드에는 실제로 관찰된 운동 종목의 공식 표준 영어 명칭(예: "Power Clean", "Dumbbell Squat Snatch", "V-up")만 기입하세요. 한글이나 음차를 사용하지 마세요.
   - 반드시 아래 형식의 **highlights** JSON 코드 블록으로 출력하세요 (json이 아닌 highlights 태그 사용):
` + "```highlights\n" + `[{"start":"0:15","end":"0:18.5","type":"positive_form","movement":"Snatch","reason":"수직에 가까운 풀 익스텐션","confidence":0.94,"tags":["key_moment"]},{"start":"0:22","end":"0:24","type":"form_issue","movement":"Snatch","reason":"캐치 순간 무릎 내전","confidence":0.86}]` + "\n```"

	InjuryTimestampPrompt = `

6. **부상 관련 타임스탬프 (Injury-Relevant Timestamps)**:
   - 아래 부상 부위가 활발히 사용되거나 위험에 노출되는 구간을 JSON 배열로 출력하세요.
   - 반드시 아래 형식의 **injury_timestamps** JSON 코드 블록으로 출력하세요 (json이 아닌 injury_timestamps 태그 사용):
` + "```injury_timestamps\n" + `[{"start": "0:32", "end": "0:45", "reason": "무릎 내전 관찰"}]` + "\n```"
)

// maxAnalysisVideoDuration is the hard duration limit for full-session AI video
// analysis and post-merge activity review. Videos longer than 90 minutes remain
// playable via merged.mp4, while expensive FFmpeg re-encodes and Gemini calls
// are skipped immediately with a terminal FAILED analysis result.
var maxAnalysisVideoDuration = 90 * time.Minute // 5400s

var errVideoTooLong = errors.New("video duration exceeds maximum analysis limit")

// highlightBlockRegex matches fenced ```highlights ... ``` or <highlights> ... </highlights> blocks in Gemini output.
var highlightBlockRegex = regexp.MustCompile("(?is)(?:```highlights\\s*(\\[.*?\\])\\s*```|<highlights>\\s*(\\[.*?\\])\\s*</highlights>)")

// injuryTimestampBlockRegex matches fenced ```injury_timestamps ... ```, ```json ... ```, or <injury_timestamps> ... </injury_timestamps> blocks in Gemini output.
var injuryTimestampBlockRegex = regexp.MustCompile("(?is)(?:```(?:injury_timestamps|json)\\s*(\\[.*?\\])\\s*```|<injury_timestamps>\\s*(\\[.*?\\])\\s*</injury_timestamps>)")

func NewVideoAnalysisTask(sessionID, filePath, workoutType string, movements []string, injuries []string, profileID uint, enableTTS bool, wodDescription string) (*asynq.Task, error) {
	payload := VideoAnalysisPayload{
		SessionID:      sessionID,
		FilePath:       filePath,
		WorkoutType:    NormalizeWorkoutType(workoutType),
		Movements:      movements,
		Injuries:       injuries,
		ProfileID:      profileID,
		EnableTTS:      enableTTS,
		WODDescription: wodDescription,
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return asynq.NewTask(TypeVideoAnalysis, data, asynq.Timeout(videoAnalysisTaskTimeout), asynq.Unique(videoAnalysisTaskTimeout)), nil
}

func (w *Worker) handleVideoAnalysisTask(ctx context.Context, t *asynq.Task) error {
	var p VideoAnalysisPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("json.Unmarshal failed: %v: %w", err, asynq.SkipRetry)
	}

	retryCount := getRetryCount(ctx)

	w.logger.Info("Processing video analysis",
		zap.String("session_id", p.SessionID),
		zap.String("file_path", p.FilePath),
		zap.String("workout_type", NormalizeWorkoutType(p.WorkoutType)),
		zap.Strings("movements", p.Movements),
		zap.Strings("injuries", p.Injuries),
		zap.Int("retry_count", int(retryCount)))

	if retryCount >= 3 {
		w.logger.Error("Max retries reached for video analysis. Marking analysis as FAILED.",
			zap.String("session_id", p.SessionID),
			zap.String("file_path", p.FilePath))
		profileID, err := w.resolveVideoAnalysisProfile(ctx, p.SessionID, p.ProfileID)
		if err != nil {
			return err
		}
		if profileID != 0 {
			p.ProfileID = profileID
		}
		failedResult := &db.AnalysisResult{
			SessionID:    p.SessionID,
			ProfileID:    p.ProfileID,
			Status:       "FAILED",
			Output:       "동영상 분석 중 오류가 발생했습니다. 다시 시도해주세요.",
			AnalysisType: db.AnalysisTypeWOD,
		}
		if dbErr := w.persistVideoAnalysisFailed(ctx, p, failedResult); dbErr != nil {
			return fmt.Errorf("failed to persist FAILED analysis result on max retries: %w", dbErr)
		}
		return asynq.SkipRetry
	}

	if !strings.HasPrefix(p.FilePath, "gs://") {
		w.logger.Error("Invalid file path: must be a GCS URI", zap.String("file_path", p.FilePath))
		return fmt.Errorf("invalid file path: %w", asynq.SkipRetry)
	}

	profileID, err := w.resolveVideoAnalysisProfile(ctx, p.SessionID, p.ProfileID)
	if err != nil {
		w.logger.Error("Invalid video analysis profile",
			zap.String("session_id", p.SessionID),
			zap.Uint("profile_id", p.ProfileID),
			zap.Error(err))
		return err
	}
	p.ProfileID = profileID
	p.WorkoutType = w.resolveSessionWorkoutType(ctx, p.SessionID, p.WorkoutType)
	p.WODDescription = w.resolveSessionWODDescription(ctx, p.SessionID, p.ProfileID, p.WODDescription)
	if err := w.ensureWODEvaluationSession(ctx, p); err != nil {
		return err
	}

	pMode := p.PipelineMode
	if pMode == "" {
		pMode = string(w.PipelineMode)
	}
	if pMode == "" && w.UseCache {
		pMode = string(PipelineModeOptimized)
	}

	// New analyses need independent observations before final assessment. This
	// does not opt historical WODs into version-1 onset/score eligibility.
	if p.WorkoutType == WorkoutTypeWOD || p.WorkoutType == WorkoutTypeWarmup {
		pMode = string(PipelineModeOptimized)
	}
	if pMode == string(PipelineModeOptimized) || pMode == string(PipelineModeCompare) {
		w.logger.Info("Using two-pass analysis for video (optimized)", zap.String("session_id", p.SessionID), zap.String("mode", pMode))
		return w.handleVideoAnalysisTwoPass(ctx, p)
	}

	w.logger.Info("Using legacy analysis for video", zap.String("session_id", p.SessionID), zap.String("mode", pMode))
	return w.handleVideoAnalysisLegacy(ctx, p)
}

var legacySessionProfilePattern = regexp.MustCompile(`^P([1-9][0-9]*)-WOD-\d{4}-\d{2}-\d{2}-\d{2}-\d{2}$`)

// resolveVideoAnalysisProfile prevents an analysis row from being written for
// a missing profile, while still recovering legacy queued tasks that carried
// profile_id=0. Current session IDs never encode a profile ID; only the old
// P{id}-... format is parsed as a final compatibility fallback.
func (w *Worker) resolveVideoAnalysisProfile(ctx context.Context, sessionID string, payloadProfileID uint) (uint, error) {
	if w.DB == nil {
		return 0, fmt.Errorf("database is not configured")
	}

	var session db.Session
	sessionErr := w.DB.WithContext(ctx).
		Select("session_id", "profile_id").
		Where("session_id = ?", sessionID).
		First(&session).Error
	if sessionErr != nil && !errors.Is(sessionErr, gorm.ErrRecordNotFound) {
		return 0, fmt.Errorf("failed to resolve session profile: %w", sessionErr)
	}

	profileID := payloadProfileID
	if sessionErr == nil {
		if profileID == 0 {
			profileID = session.ProfileID
		} else if session.ProfileID != profileID {
			return 0, fmt.Errorf("session profile does not match task profile: %w", asynq.SkipRetry)
		}
	}

	var analysis db.AnalysisResult
	analysisErr := w.DB.WithContext(ctx).
		Select("session_id", "profile_id").
		Where("session_id = ?", sessionID).
		First(&analysis).Error
	if analysisErr != nil && !errors.Is(analysisErr, gorm.ErrRecordNotFound) {
		return 0, fmt.Errorf("failed to check existing analysis ownership: %w", analysisErr)
	}
	if analysisErr == nil && analysis.ProfileID != 0 {
		if profileID == 0 {
			profileID = analysis.ProfileID
		} else if analysis.ProfileID != profileID {
			return 0, fmt.Errorf("analysis result profile %d does not match task profile %d: %w", analysis.ProfileID, profileID, asynq.SkipRetry)
		}
	}

	if profileID == 0 {
		match := legacySessionProfilePattern.FindStringSubmatch(sessionID)
		if len(match) == 2 {
			parsed, parseErr := strconv.ParseUint(match[1], 10, 32)
			if parseErr == nil {
				profileID = uint(parsed)
			}
		}
	}

	if profileID == 0 {
		return 0, fmt.Errorf("profile_id is required for video analysis: %w", asynq.SkipRetry)
	}

	var profile db.Profile
	if err := w.DB.WithContext(ctx).Select("id").First(&profile, profileID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, fmt.Errorf("profile %d no longer exists: %w", profileID, asynq.SkipRetry)
		}
		return 0, fmt.Errorf("failed to validate analysis profile: %w", err)
	}

	return profileID, nil
}

func (w *Worker) persistVideoAnalysisCompleted(ctx context.Context, p VideoAnalysisPayload, result *db.AnalysisResult) error {
	err := w.withSessionPublication(ctx, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		if w.stretchHistoryRevision != nil {
			var profile db.Profile
			if err := tx.Select("workout_history_revision").First(&profile, p.ProfileID).Error; err != nil {
				return err
			}
			if profile.WorkoutHistoryRevision != *w.stretchHistoryRevision {
				result.StretchRecommendations = "[]"
			}
		}
		var session db.Session
		var sessionCreatedAt *time.Time
		if err := tx.Select("created_at", "wod_description").Where("session_id = ?", p.SessionID).First(&session).Error; err == nil {
			sessionCreatedAt = &session.CreatedAt
		}

		var existing db.AnalysisResult
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("session_id = ?", p.SessionID).
			First(&existing).Error

		if strings.TrimSpace(result.WODDescription) == "" {
			if trimmed := strings.TrimSpace(p.WODDescription); trimmed != "" {
				result.WODDescription = trimmed
			} else if err == nil && strings.TrimSpace(existing.WODDescription) != "" {
				result.WODDescription = strings.TrimSpace(existing.WODDescription)
			} else if trimmed := strings.TrimSpace(session.WODDescription); trimmed != "" {
				result.WODDescription = trimmed
			}
		}

		if errors.Is(err, gorm.ErrRecordNotFound) {
			result.ProfileID = p.ProfileID
			if result.WorkoutAt == nil {
				workoutAt, source, _ := timeline.ResolveWorkoutAt(p.SessionID, sessionCreatedAt, nil)
				if !workoutAt.IsZero() {
					result.WorkoutAt = &workoutAt
					result.WorkoutAtSource = &source
				}
			}
			if err := tx.Create(result).Error; err != nil {
				return err
			}
			w.PrepareEnrichmentOutbox(ctx, tx, p.SessionID)
			return nil
		}
		if err != nil {
			return err
		}

		if existing.ProfileID != 0 && existing.ProfileID != p.ProfileID {
			return fmt.Errorf("ownership conflict: existing profile %d != task profile %d: %w", existing.ProfileID, p.ProfileID, asynq.SkipRetry)
		}

		updates := map[string]any{
			"status":                  result.Status,
			"output":                  result.Output,
			"analysis_type":           result.AnalysisType,
			"highlight_segments":      result.HighlightSegments,
			"wod_description":         result.WODDescription,
			"session_score":           result.SessionScore,
			"workout_progress":        result.WorkoutProgress,
			"normalized_workout":      result.NormalizedWorkout,
			"mobility_observations":   result.MobilityObservations,
			"stretch_recommendations": result.StretchRecommendations,
			"available_videos":        result.AvailableVideos,
			"gemini_file_uri":         result.GeminiFileURI,
			"gemini_file_name":        result.GeminiFileName,
			"gemini_mime_type":        result.GeminiMIMEType,
			"gemini_file_expires_at":  result.GeminiFileExpiresAt,
			"updated_at":              time.Now(),
		}

		if existing.WorkoutAt == nil {
			workoutAt, source, _ := timeline.ResolveWorkoutAt(p.SessionID, sessionCreatedAt, &existing.CreatedAt)
			if !workoutAt.IsZero() {
				updates["workout_at"] = workoutAt
				updates["workout_at_source"] = source
			}
		}

		if err := tx.Model(&existing).Updates(updates).Error; err != nil {
			return err
		}
		progress, _ := workoutprogress.Decode(result.WorkoutProgress)
		if err := db.InvalidatePerformanceRecords(tx, p.ProfileID, p.SessionID, progress.SourceVersion); err != nil {
			return err
		}
		w.PrepareEnrichmentOutbox(ctx, tx, p.SessionID)
		return nil
	})

	if err == nil {
		w.PublishEnrichmentOutbox(ctx, p.SessionID)
	}
	return err
}

func (w *Worker) persistVideoAnalysisFailed(ctx context.Context, p VideoAnalysisPayload, failedResult *db.AnalysisResult) error {
	return w.withSessionPublication(ctx, p.ProfileID, p.SessionID, func(tx *gorm.DB) error {
		var session db.Session
		var sessionCreatedAt *time.Time
		if err := tx.Select("created_at").Where("session_id = ?", p.SessionID).First(&session).Error; err == nil {
			sessionCreatedAt = &session.CreatedAt
		}

		var existing db.AnalysisResult
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("session_id = ?", p.SessionID).
			First(&existing).Error

		if errors.Is(err, gorm.ErrRecordNotFound) {
			failedResult.ProfileID = p.ProfileID
			if failedResult.WorkoutAt == nil {
				workoutAt, source, _ := timeline.ResolveWorkoutAt(p.SessionID, sessionCreatedAt, nil)
				if !workoutAt.IsZero() {
					failedResult.WorkoutAt = &workoutAt
					failedResult.WorkoutAtSource = &source
				}
			}
			return tx.Create(failedResult).Error
		}
		if err != nil {
			return err
		}

		if existing.ProfileID != 0 && existing.ProfileID != p.ProfileID {
			return fmt.Errorf("ownership conflict: existing profile %d != task profile %d: %w", existing.ProfileID, p.ProfileID, asynq.SkipRetry)
		}

		updates := map[string]any{
			"status":        failedResult.Status,
			"output":        failedResult.Output,
			"analysis_type": failedResult.AnalysisType,
			"updated_at":    time.Now(),
		}
		if len(failedResult.AvailableVideos) > 0 {
			updates["available_videos"] = failedResult.AvailableVideos
		}

		if existing.WorkoutAt == nil {
			workoutAt, source, _ := timeline.ResolveWorkoutAt(p.SessionID, sessionCreatedAt, &existing.CreatedAt)
			if !workoutAt.IsZero() {
				updates["workout_at"] = workoutAt
				updates["workout_at_source"] = source
			}
		}

		return tx.Model(&existing).Updates(updates).Error
	})
}

// Segment represents an identified exercise set within a larger video.
type Segment struct {
	Start       string `json:"start"`       // Format: "MM:SS"
	End         string `json:"end"`         // Format: "MM:SS"
	Type        string `json:"type"`        // e.g., "Snatch", "Burpee"
	Description string `json:"description"` // Context from the model

	hasUnknownMovement bool // Pass 1 uncertainty omitted from the concrete candidate list
}

// buildIndexPrompt creates the prompt for Pass 1 (Flash model indexing).
// Includes profile context so the model can identify the correct person
// in a multi-person gym environment, and video duration as a hard constraint.
func (w *Worker) buildIndexPrompt(p VideoAnalysisPayload, videoDuration time.Duration) string {
	personalProfile := w.lookupProfileString(p.ProfileID)

	durationStr := formatDuration(videoDuration)

	prompt := fmt.Sprintf(`## Task
Watch this workout video and identify all active exercise sets performed by the target person.

## CRITICAL: Video Duration
This video is exactly %s long. 
Do NOT generate any timestamps beyond %s.
Any timestamp exceeding this duration means you are hallucinating — discard it.

## Target Person
The person to track has the following profile:
- %s
Focus ONLY on this person's movements. Ignore other people in the background.
If visual appearance cues are provided in the Target Person Confirmation section below, use persistent features (shoes, hair, build) as primary identification and session outfit as secondary identification. Removable gear (knee sleeves, belts) may be taken off during workout — do not re-assign identity just because removable gear is absent.
`, durationStr, durationStr, personalProfile)

	if len(p.Movements) > 0 {
		prompt += fmt.Sprintf(`
## Non-exclusive Movement Hints
The user supplied these possible movements: %s
They are suggestions, not confirmation and not a closed list. Omit any hint not visibly performed by the target person, and preserve any different movement that is visibly supported.
`, strings.Join(p.Movements, ", "))
	}
	prompt += w.buildTargetPersonContext(p.ProfileID, p.SessionID)

	prompt += `
## Instructions
1. First, scrub through the entire video frame by frame and create a brief text timeline.
2. For EACH segment, require target-person evidence for apparatus contact (when applicable), body position, and the continuous motion pattern.
3. Nearby equipment is not evidence. A rope beside a pull-up bar does not make a target person's pull-up a rope climb.
4. Background athletes and their equipment are not target-person evidence.`

	if IsRecoveryWorkoutType(p.WorkoutType) {
		prompt += `
5. Static stretch holds and slow mobility movements ARE active exercise segments — label with the pose or stretch name (e.g., "Pigeon Pose", "Cossack Squat Hold", "Mobility"). Do NOT discard slow stretching or static holds as rest.`
	} else {
		prompt += `
5. Active barbell/dumbbell sets include intervals where the target person maintains their grip between reps, whether holding the equipment at the hang position or pausing with it resting on the floor. Floor contact or a brief grip release alone does not establish rest. Distinguish ongoing sets from non-exercise walking, clear rest, and equipment setup/cleanup; touching equipment for setup/cleanup alone is not exercise. If hands are occluded, do not assume the equipment was released; use visible body position and equipment motion, and preserve uncertainty when exercise cannot be confirmed.
6. Use specific standard CrossFit exercise names: 'Hang Power Clean', 'Hang Squat Clean', 'Power Clean', 'Squat Clean', 'Hang Power Snatch', 'Hang Squat Snatch', 'Power Snatch', 'Squat Snatch', 'Push Jerk', 'Split Jerk', 'Push Press', 'Strict Press', 'Deadlift'. Avoid ambiguous names like 'Clean', 'Hang Clean', 'Snatch', or 'Hang Snatch'. If exercise is visible but exact movement is unclear, use type "Unknown"; do not force a hint.`
	}

	prompt += `
7. Only report exercises you can visually confirm — do NOT guess or infer exercises from context.
8. Output a strictly formatted JSON array of the segments.
9. Use "MM:SS" format for timestamps.
10. Each segment should be at least 10 seconds long.

## Output JSON Schema
` + "```json\n[\n  {\n    \"start\": \"MM:SS\",\n    \"end\": \"MM:SS\",\n    \"type\": \"Exercise Name\",\n    \"description\": \"What you visually observe the target person doing — describe the equipment, stance, and movement.\"\n  }\n]\n```"

	return prompt
}

// formatDuration formats a duration as "MM:SS".
func formatDuration(d time.Duration) string {
	totalSecs := int(d.Seconds())
	mins := totalSecs / 60
	secs := totalSecs % 60
	return fmt.Sprintf("%d:%02d", mins, secs)
}

func (w *Worker) ensureMergedPlaybackVideo(ctx context.Context, p VideoAnalysisPayload, localFilePath string) bool {
	if p.ProfileID == 0 {
		return false
	}
	mergedObjectName := fmt.Sprintf("videos/%d/%s/merged.mp4", p.ProfileID, p.SessionID)
	existing, listErr := w.StorageClient.ListObjects(ctx, mergedObjectName)
	if listErr != nil {
		w.logger.Warn("Failed to check for existing merged.mp4, skipping copy",
			zap.String("session_id", p.SessionID),
			zap.Error(listErr))
		return strings.HasSuffix(p.FilePath, "/"+mergedObjectName)
	}
	if len(existing) == 0 {
		w.logger.Info("No merged.mp4 found, uploading original as merged.mp4 for playback",
			zap.String("session_id", p.SessionID),
			zap.String("object_name", mergedObjectName))
		mergedURI, uploadErr := w.StorageClient.UploadFromFile(ctx, localFilePath, mergedObjectName)
		if uploadErr != nil {
			w.logger.Warn("Failed to upload merged.mp4 for playback, continuing with analysis",
				zap.String("session_id", p.SessionID),
				zap.Error(uploadErr))
			return false
		}
		w.logger.Info("Uploaded merged.mp4 for playback",
			zap.String("session_id", p.SessionID),
			zap.String("gcs_uri", mergedURI))
		return true
	}
	w.logger.Info("merged.mp4 already exists, skipping upload",
		zap.String("session_id", p.SessionID))
	return true
}

// handleVideoAnalysisTwoPass uses a two-pass approach:
//  1. Upload video to Gemini Files API
//  2. Index video with Flash model → find exercise segments
//  3. Analyze each segment with Pro model + VideoMetadata → deep analysis
func (w *Worker) handleVideoAnalysisTwoPass(ctx context.Context, p VideoAnalysisPayload) (retErr error) {
	started := time.Now()
	apiCalls := 0
	mergedAvailable := false
	// Deferred error handler: write FAILED analysis result to DB on any error
	// so the user always sees something in history instead of silent nothingness.
	defer func() {
		if retErr != nil {
			w.logger.Error("Video analysis failed",
				zap.String("session_id", p.SessionID),
				zap.Error(retErr))

			userMsg := "동영상 분석 중 오류가 발생했습니다. 다시 시도해주세요."
			if errors.Is(retErr, errVideoTooLong) {
				userMsg = videoTooLongUserMessage
			} else if strings.Contains(retErr.Error(), "file too large") {
				userMsg = "동영상 파일이 너무 큽니다 (1GB 초과). 더 짧은 영상으로 시도해주세요."
			}

			failedResult := &db.AnalysisResult{
				SessionID:    p.SessionID,
				Status:       "FAILED",
				Output:       userMsg,
				AnalysisType: db.AnalysisTypeWOD,
			}
			if mergedAvailable {
				failedResult.AvailableVideos = db.CommaStringArray{"merged"}
			}
			failedResult.ProfileID = p.ProfileID
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if dbErr := w.persistVideoAnalysisFailed(persistCtx, p, failedResult); dbErr != nil {
				w.logger.Error("Failed to write FAILED analysis result",
					zap.String("session_id", p.SessionID),
					zap.Error(dbErr))
				if errors.Is(retErr, asynq.SkipRetry) {
					retErr = fmt.Errorf("failed to write FAILED analysis result (%v): %w", retErr, dbErr)
				}
			}
		}
	}()

	localFilePath, err := createTempFile("analysis", ".mp4")
	if err != nil {
		return err
	}

	w.logger.Info("Downloading file from GCS for two-pass analysis",
		zap.String("uri", p.FilePath),
		zap.String("dest", localFilePath))
	if err := w.downloadAnalysisInput(ctx, p, localFilePath); err != nil {
		_ = os.Remove(localFilePath)
		return fmt.Errorf("failed to download file from GCS: %w", err)
	}
	defer func() {
		if err := os.Remove(localFilePath); err != nil {
			w.logger.Error("Failed to remove temp file", zap.Error(err))
		}
	}()

	// ── File size guard + conditional re-encode ──
	// If the uploaded video exceeds 500MB, create an analysis-grade re-encode
	// (CRF 28, 720p) before sending to Gemini. This mirrors the merge-chunks
	// path behavior. Only reject if the re-encoded file still exceeds 1GB.
	fi, err := os.Stat(localFilePath)
	if err != nil {
		return fmt.Errorf("failed to stat downloaded file: %w", err)
	}
	fileSizeBytes := fi.Size()
	w.logger.Info("Downloaded video file",
		zap.String("session_id", p.SessionID),
		zap.Int64("file_size_bytes", fileSizeBytes),
		zap.String("file_size_human", formatFileSizeWorker(fileSizeBytes)))

	// ── Ensure merged.mp4 exists for playback ──
	// When a video is uploaded directly (via upload-complete, not merge-chunks),
	// no merged.mp4 is created. The frontend requires merged.mp4 to show the
	// "Watch" button and enable video downloads. Upload the original file as
	// merged.mp4 if it doesn't already exist.
	mergedAvailable = w.ensureMergedPlaybackVideo(ctx, p, localFilePath)

	// ── Hard duration guardrail (before FFmpeg re-encode & Gemini upload) ──
	if probedDurationSecs := w.MediaRunner.ProbeVideoDuration(ctx, localFilePath); probedDurationSecs > maxAnalysisVideoDuration.Seconds() {
		w.logger.Error("Video duration exceeds maximum analysis limit",
			zap.String("session_id", p.SessionID),
			zap.Float64("duration_secs", probedDurationSecs),
			zap.Float64("max_duration_secs", maxAnalysisVideoDuration.Seconds()))
		return fmt.Errorf("%w (%.1fs, max %s): %w",
			errVideoTooLong, probedDurationSecs, maxAnalysisVideoDuration, asynq.SkipRetry)
	}

	// Path used for Gemini upload — may be replaced by re-encoded copy below
	geminiInputPath := localFilePath

	if p.AnalysisPreparationID == 0 && fileSizeBytes > maxAnalysisVideoSizeBytes {
		w.logger.Info("Video exceeds analysis threshold, creating analysis-grade re-encode",
			zap.String("session_id", p.SessionID),
			zap.Int64("file_size_bytes", fileSizeBytes),
			zap.String("file_size_human", formatFileSizeWorker(fileSizeBytes)),
			zap.Int64("threshold_bytes", maxAnalysisVideoSizeBytes))

		analysisPath, encErr := createTempFile("analysis-reencode", ".mp4")
		if encErr != nil {
			return fmt.Errorf("failed to create temp file for re-encode: %w", encErr)
		}
		defer os.Remove(analysisPath)

		if err := runFFmpegAnalysisEncode(ctx, w.logger, localFilePath, analysisPath); err != nil {
			w.logger.Warn("Analysis re-encode failed, checking if original is within hard limit",
				zap.String("session_id", p.SessionID),
				zap.Error(err))

			// Fall through — original file will be checked against the 1GB hard limit below
		} else {
			// Re-encode succeeded — check the new file size
			if reencFI, statErr := os.Stat(analysisPath); statErr == nil {
				analysisSizeBytes := reencFI.Size()
				w.logger.Info("Analysis re-encode completed",
					zap.String("session_id", p.SessionID),
					zap.Int64("original_size_bytes", fileSizeBytes),
					zap.String("original_size_human", formatFileSizeWorker(fileSizeBytes)),
					zap.Int64("analysis_size_bytes", analysisSizeBytes),
					zap.String("analysis_size_human", formatFileSizeWorker(analysisSizeBytes)),
					zap.Float64("compression_ratio", float64(fileSizeBytes)/float64(max(analysisSizeBytes, 1))))

				geminiInputPath = analysisPath
				fileSizeBytes = analysisSizeBytes
			}
		}
	}

	if fileSizeBytes > maxAnalysisFileSizeBytes {
		w.logger.Error("Video file too large for analysis (even after re-encode attempt)",
			zap.String("session_id", p.SessionID),
			zap.Int64("file_size_bytes", fileSizeBytes),
			zap.String("file_size_human", formatFileSizeWorker(fileSizeBytes)),
			zap.Int64("max_bytes", maxAnalysisFileSizeBytes))
		return fmt.Errorf("file too large for analysis (%s, max 1GB): %w",
			formatFileSizeWorker(fileSizeBytes), asynq.SkipRetry)
	}

	// Upload to Gemini Files API (uses re-encoded path if available)
	uploadTime := time.Now()
	upload, err := w.GeminiClient.UploadVideo(ctx, geminiInputPath)
	if err != nil {
		return fmt.Errorf("failed to upload video: %w", err)
	}

	success := false
	defer func() {
		if !success {
			w.logger.Info("Deleting Gemini file after two-pass analysis failure to prevent leak",
				zap.String("session_id", p.SessionID),
				zap.String("file_name", upload.FileName))
			if delErr := w.GeminiClient.DeleteFile(context.Background(), upload.FileName); delErr != nil {
				w.logger.Error("Failed to delete Gemini file after failure", zap.Error(delErr))
			}
		}
	}()

	if upload.VideoDuration > maxAnalysisVideoDuration {
		w.logger.Error("Uploaded video duration exceeds maximum analysis limit",
			zap.String("session_id", p.SessionID),
			zap.Duration("video_duration", upload.VideoDuration),
			zap.Duration("max_duration", maxAnalysisVideoDuration))
		return fmt.Errorf("%w (%s, max %s): %w",
			errVideoTooLong, upload.VideoDuration, maxAnalysisVideoDuration, asynq.SkipRetry)
	}
	hasInjuries := len(p.Injuries) > 0

	// ── Pass 1: Build segment index ──
	// Prefer chunk analysis data from DB (app-recorded, accurate timestamps).
	// For uploaded videos (no chunks), split into ~10s segments first to simulate
	// the real-time recording flow and provide accurate segment data.
	// Fall back to Flash model indexing only when splitting also fails.
	segments, skippedSegments := w.buildChunkSegments(p.SessionID, p.WorkoutType)

	// Determine if we need to (re-)split the video.
	// If existing chunks don't cover the full video duration on the merged media
	// clock (e.g. worker restarted mid-split), we re-run the split so the
	// remaining segments get analyzed. Verified non-exercise chunks (skippedSegments)
	// also count as indexed chunk data so rest-only mobile sessions do not re-split.
	hasIndexedChunks := len(segments) > 0 || len(skippedSegments) > 0
	var videoDuration, maxEndSecs float64
	if hasIndexedChunks {
		videoDuration = w.MediaRunner.ProbeVideoDuration(ctx, geminiInputPath)
		if videoDuration > 0 {
			maxEndSecs = w.queryMaxChunkEndSecs(p.SessionID)
		}
	}
	needsSplit := shouldSplitVideoForPass1(segments, skippedSegments, videoDuration, maxEndSecs)
	if needsSplit && hasIndexedChunks {
		w.logger.Warn("Pass 1: Existing chunks appear incomplete, will re-split",
			zap.String("session_id", p.SessionID),
			zap.Float64("max_chunk_end_secs", maxEndSecs),
			zap.Float64("video_duration_secs", videoDuration),
			zap.Float64("gap_secs", videoDuration-maxEndSecs),
			zap.Int("existing_segments", len(segments)),
			zap.Int("skipped_segments", len(skippedSegments)))
	}

	if needsSplit {
		// No chunks from recording or incomplete — try splitting the uploaded video into chunks
		w.logger.Info("Pass 1: Splitting uploaded video into 10s chunks",
			zap.String("session_id", p.SessionID),
			zap.Bool("had_partial_chunks", hasIndexedChunks))

		if splitErr := w.splitAndAnalyzeChunks(ctx, geminiInputPath, p); splitErr != nil {
			// The existing index was already found incomplete; do not reuse it
			// when rebuilding fails. Index the full source instead.
			segments, skippedSegments = nil, nil
			w.logger.Warn("Chunk splitting failed, will fall back to model indexing",
				zap.String("session_id", p.SessionID),
				zap.Error(splitErr))
		} else {
			// Re-query chunks after splitting
			segments, skippedSegments = w.buildChunkSegments(p.SessionID, p.WorkoutType)
		}
	}

	if len(segments) > 0 {
		w.logger.Info("Pass 1: Segments built from chunk analysis data",
			zap.String("session_id", p.SessionID),
			zap.Int("count", len(segments)))
	} else {
		// Fallback: use Flash model to index the video
		w.logger.Info("Pass 1: No chunks found after split attempt, indexing video with model",
			zap.String("session_id", p.SessionID),
			zap.String("file_uri", upload.FileURI))

		apiCalls++
		indexOutput, indexUsage, indexErr := w.GeminiClient.IndexVideo(ctx, upload.FileURI, upload.MIMEType, w.buildIndexPrompt(p, upload.VideoDuration))
		w.saveTokenUsage(p.SessionID, p.ProfileID, "video:index", indexUsage)
		if indexErr != nil {
			return fmt.Errorf("failed to index video: %w", indexErr)
		}

		segments = parseSegments(indexOutput)

		// Post-filter: discard segments with timestamps beyond the actual video duration
		if upload.VideoDuration > 0 {
			segments = filterSegments(segments, upload.VideoDuration)
		}
	}

	if len(segments) == 0 {
		w.logger.Warn("No valid segments found, falling back to full video analysis",
			zap.String("session_id", p.SessionID))
		endStr := formatDuration(upload.VideoDuration)
		if upload.VideoDuration == 0 {
			endStr = "99:99"
		}
		segments = []Segment{{Start: "0:00", End: endStr, Type: "Full Video", Description: "Entire workout"}}
	}

	w.logger.Info("Segments identified",
		zap.String("session_id", p.SessionID),
		zap.Int("count", len(segments)),
		zap.Any("segments", segments))

	// ── Pass 1.5: Triage segments ──
	// If there are more segments than the budget allows, use Flash model to
	// rank them by coaching value and pick the top N.
	observeWODUsage := func(task string, usage *gemini.TokenUsage) {
		apiCalls++
		w.saveTokenUsage(p.SessionID, p.ProfileID, task, usage)
	}
	newWOD := w.wodEvaluationVersion(ctx, p) == 1
	wodStart := wodeval.Start{}
	wodComplete := true
	if newWOD {
		wodStart = w.detectWODStart(ctx, p, upload, segments, nil, observeWODUsage)
		segments = trimWODSegments(segments, wodStart)
		wodComplete = w.wodCoverageComplete(ctx, p, wodStart)
	}
	indexedSegments := segments
	maxSegs := maxSegmentsForDuration(upload.VideoDuration)
	if len(segments) > maxSegs && !newWOD {
		allSegments := append([]Segment(nil), segments...)
		w.logger.Info("Pass 1.5: Triaging segments",
			zap.Int("total_segments", len(segments)),
			zap.Int("max_segments", maxSegs))

		apiCalls++
		triagedSegments, triageUsage, triageErr := w.triageSegments(ctx, upload, segments, maxSegs, p.WorkoutType)
		w.saveTokenUsage(p.SessionID, p.ProfileID, "video:triage", triageUsage)
		if triageErr != nil {
			w.logger.Warn("Segment triage failed, using first N segments",
				zap.Error(triageErr),
				zap.Int("fallback_count", maxSegs))
			segments = segments[:maxSegs]
		} else {
			segments = triagedSegments
		}
		if p.WorkoutType == WorkoutTypeWarmup {
			segments = preserveWarmupTrajectories(allSegments, segments, maxSegs)
		}

		w.logger.Info("Segments after triage",
			zap.Int("count", len(segments)),
			zap.Any("segments", segments))
	}
	// Omitted indexed segments remain explicitly unassessed in workout_progress.
	omittedSegments := omittedIndexedSegments(indexedSegments, segments)

	// ── Pass 2: Observe each segment independently ──
	wodContext := promptpkg.BuildWODContext(p.WODDescription)

	var wodEvidence []wodSegmentEvidence
	var progressIntervals []workoutprogress.Interval
	var progressGaps []workoutprogress.Gap
	for _, seg := range omittedSegments {
		progressGaps = append(progressGaps, workoutprogress.Gap{Start: convertToSeconds(seg.Start).Seconds(), End: convertToSeconds(seg.End).Seconds(), Clock: "media", Reason: "segment_budget_omitted"})
	}
	progressGaps = append(progressGaps, skippedNonExerciseGaps(skippedSegments, indexedSegments)...)
	var allAnalysis strings.Builder
	var highlightCandidates []highlightCandidate
	type segmentAnalysisResult struct {
		analysis string
		err      error
	}

	// Continuous bouts are observed whole; only bouts longer than
	// maxPass2WindowSecs are split, with overlap, and stitched back later.
	minClipStart := 0.0
	if wodStart.Status == "confirmed" && wodStart.Seconds != nil {
		minClipStart = *wodStart.Seconds
	}
	windows := splitPass2WindowsWithNaturalBoundaries(
		segments,
		progressGaps,
		w.sessionCaptureDiscontinuities(ctx, p.SessionID, p.ProfileID),
		minClipStart,
		w.loadSessionTimelineChunks(p.SessionID, p.WorkoutType),
	)
	trackingRefs := w.loadTrackingReferences(ctx, p.SessionID, p.ProfileID)
	segResults := make([]segmentAnalysisResult, len(windows))

	type preparedPass2Window struct {
		idx    int
		seg    Segment
		start  time.Duration
		end    time.Duration
		prompt string
		model  string
		fps    float64
		images [][]byte
	}
	preparedWindows := make([]preparedPass2Window, len(windows))
	for i, win := range windows {
		seg := win.Seg
		start := convertToSeconds(seg.Start)
		end := convertToSeconds(seg.End)

		segPrompt := w.buildSegmentAnalysisPrompt(p, seg, wodContext, "", false)
		trackingPrompt, trackingImages := w.pass2TrackingInputs(ctx, trackingRefs, start.Seconds(), end.Seconds())
		segPrompt += trackingPrompt
		if newWOD {
			segPrompt += wodSegmentEvidencePrompt
			segPrompt += promptpkg.ObservationOnlyOutputCheckPrompt
		} else if trackingPrompt != "" {
			segPrompt += promptpkg.ObservationOnlyOutputCheckPrompt
		}
		segModel, segFPS := w.resolvePass2SegmentOptions(p.WorkoutType, seg)
		preparedWindows[i] = preparedPass2Window{
			idx:    i,
			seg:    seg,
			start:  start,
			end:    end,
			prompt: segPrompt,
			model:  segModel,
			fps:    segFPS,
			images: trackingImages,
		}
	}

	defaultClientModel := strings.TrimSpace(w.GeminiClient.Model())

	runPass2Sync := func(items []preparedPass2Window) {
		sem := make(chan struct{}, maxConcurrentSegmentAnalyses)
		var segWG sync.WaitGroup
		for _, item := range items {
			segWG.Add(1)
			go func(pw preparedPass2Window) {
				defer segWG.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				effectiveFPS := 5.0
				if pw.fps > 0 {
					effectiveFPS = pw.fps
				}
				loggedModel := pw.model
				if loggedModel == "" {
					loggedModel = defaultClientModel
				}

				w.logger.Info("Pass 2: Analyzing segment",
					zap.Int("segment", pw.idx+1),
					zap.Int("total", len(windows)),
					zap.String("type", pw.seg.Type),
					zap.Duration("start", pw.start),
					zap.Duration("end", pw.end),
					zap.String("model", loggedModel),
					zap.Float64("fps", effectiveFPS),
					zap.Bool("score_prompt", false),
					zap.Bool("flash_model", pw.model == gemini.ModelHydrogen4),
					zap.Int("tracking_references", len(pw.images)))

				segCtx := ctx
				if pw.fps > 0 {
					segCtx = gemini.WithSegmentFPS(segCtx, pw.fps)
				}

				var (
					segAnalysis string
					segUsage    *gemini.TokenUsage
					err         error
				)
				switch {
				case len(pw.images) > 0:
					segAnalysis, segUsage, err = w.GeminiClient.AnalyzeSegmentWithModelAndImages(
						segCtx, upload.FileURI, upload.MIMEType, pw.start, pw.end, pw.prompt, pw.model, pw.images,
					)
				case pw.model != "":
					segAnalysis, segUsage, err = w.GeminiClient.AnalyzeSegmentWithModel(
						segCtx, upload.FileURI, upload.MIMEType, pw.start, pw.end, pw.prompt, pw.model,
					)
				default:
					segAnalysis, segUsage, err = w.GeminiClient.AnalyzeSegment(
						segCtx, upload.FileURI, upload.MIMEType, pw.start, pw.end, pw.prompt,
					)
				}
				w.saveTokenUsage(p.SessionID, p.ProfileID, "video:segment", segUsage)
				segResults[pw.idx] = segmentAnalysisResult{
					analysis: segAnalysis,
					err:      err,
				}
			}(item)
		}
		segWG.Wait()
	}

	if batchClient, ok := w.segmentBatchClient(); ok && len(preparedWindows) > 0 {
		var modelOrder []string
		grouped := make(map[string][]preparedPass2Window)
		for _, item := range preparedWindows {
			effModel := strings.TrimSpace(item.model)
			if effModel == "" {
				effModel = defaultClientModel
			}
			if _, exists := grouped[effModel]; !exists {
				modelOrder = append(modelOrder, effModel)
			}
			grouped[effModel] = append(grouped[effModel], item)
		}

		type pass2BatchUnit struct {
			model string
			items []preparedPass2Window
		}
		var (
			batchUnits    []pass2BatchUnit
			oversizedSync []preparedPass2Window
		)
		for _, groupModel := range modelOrder {
			group := grouped[groupModel]
			rawSizes := make([]int, len(group))
			for i, item := range group {
				rawSizes[i] = pass2WindowInlineRawBytes(item.prompt, item.images)
			}
			subBatches, oversized := partitionInlineBatchIndices(
				rawSizes,
				videoSegmentBatchMaxRawBytes,
				videoSegmentBatchMaxSingleRawBytes,
				videoSegmentBatchMaxItems,
			)
			for _, idx := range oversized {
				item := group[idx]
				w.logger.Warn("Pass 2 segment inline payload exceeds single-item batch cap; using synchronous analysis",
					zap.String("session_id", p.SessionID),
					zap.String("model", groupModel),
					zap.Int("segment", item.idx+1),
					zap.Int("raw_bytes", rawSizes[idx]),
					zap.Int("tracking_references", len(item.images)))
				oversizedSync = append(oversizedSync, item)
			}
			for _, indices := range subBatches {
				items := make([]preparedPass2Window, len(indices))
				for k, idx := range indices {
					items[k] = group[idx]
				}
				batchUnits = append(batchUnits, pass2BatchUnit{model: groupModel, items: items})
			}
		}

		type pass2BatchUnitOutcome struct {
			skippedForHeadroom bool
			results            []gemini.BatchSegmentResult
			err                error
			fatalCancelErr     error
		}
		outcomes := make([]pass2BatchUnitOutcome, len(batchUnits))
		if len(batchUnits) > 0 {
			batchGroupCtx, cancelBatchGroup := context.WithCancel(ctx)
			defer cancelBatchGroup()

			concurrency := len(batchUnits)
			if concurrency > maxConcurrentPass2Batches {
				concurrency = maxConcurrentPass2Batches
			}
			sem := make(chan struct{}, concurrency)
			var batchWG sync.WaitGroup

			for unitIdx, unit := range batchUnits {
				batchWG.Add(1)
				go func(idx int, u pass2BatchUnit) {
					defer batchWG.Done()
					select {
					case sem <- struct{}{}:
					case <-batchGroupCtx.Done():
						outcomes[idx] = pass2BatchUnitOutcome{fatalCancelErr: batchGroupCtx.Err()}
						return
					}
					defer func() { <-sem }()

					if err := batchGroupCtx.Err(); err != nil {
						outcomes[idx] = pass2BatchUnitOutcome{fatalCancelErr: err}
						return
					}

					remainingWaves := pass2BatchRemainingWaves(idx, len(batchUnits), maxConcurrentPass2Batches)
					groupTimeout, canBatch := pass2BatchTimeout(batchGroupCtx, w.geminiBatchTimeout(), remainingWaves)
					if !canBatch {
						outcomes[idx] = pass2BatchUnitOutcome{skippedForHeadroom: true}
						return
					}

					reqs := make([]gemini.BatchSegmentRequest, 0, len(u.items))
					for _, item := range u.items {
						effFPS := 5.0
						if item.fps > 0 {
							effFPS = item.fps
						}
						w.logger.Info("Pass 2: Analyzing segment",
							zap.Int("segment", item.idx+1),
							zap.Int("total", len(windows)),
							zap.String("type", item.seg.Type),
							zap.Duration("start", item.start),
							zap.Duration("end", item.end),
							zap.String("model", u.model),
							zap.Float64("fps", effFPS),
							zap.Bool("score_prompt", false),
							zap.Bool("flash_model", item.model == gemini.ModelHydrogen4),
							zap.Bool("batch", true),
							zap.Int("tracking_references", len(item.images)))
						reqs = append(reqs, gemini.BatchSegmentRequest{
							FileURI:  upload.FileURI,
							MIMEType: upload.MIMEType,
							Start:    item.start,
							End:      item.end,
							FPS:      effFPS,
							Prompt:   item.prompt,
							Images:   item.images,
						})
					}

					batchCtx, cancel := context.WithTimeout(batchGroupCtx, groupTimeout)
					batchResults, batchErr := batchClient.AnalyzeSegmentsBatch(batchCtx, u.model, reqs)
					cancel()
					// A sibling may cancel the group before results are merged.
					for _, br := range batchResults {
						w.saveTokenUsage(p.SessionID, p.ProfileID, "video:segment:batch", br.Usage)
					}
					if batchErr != nil && (ctx.Err() != nil || errors.Is(batchErr, db.ErrSessionWorkCancelled)) {
						outcomes[idx] = pass2BatchUnitOutcome{fatalCancelErr: batchErr}
						cancelBatchGroup()
						return
					}
					if batchGroupCtx.Err() != nil {
						outcomes[idx] = pass2BatchUnitOutcome{fatalCancelErr: batchGroupCtx.Err()}
						return
					}
					outcomes[idx] = pass2BatchUnitOutcome{results: batchResults, err: batchErr}
				}(unitIdx, unit)
			}
			batchWG.Wait()
		}

		for _, out := range outcomes {
			if errors.Is(out.fatalCancelErr, db.ErrSessionWorkCancelled) {
				return out.fatalCancelErr
			}
		}
		for _, out := range outcomes {
			if out.fatalCancelErr != nil {
				return out.fatalCancelErr
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		var syncFallback []preparedPass2Window
		for unitIdx, unit := range batchUnits {
			groupModel := unit.model
			group := unit.items
			out := outcomes[unitIdx]
			if out.skippedForHeadroom {
				w.logger.Warn("Insufficient task deadline headroom for Pass 2 batch; using synchronous analysis",
					zap.String("session_id", p.SessionID),
					zap.String("model", groupModel),
					zap.Int("segment_count", len(group)))
				syncFallback = append(syncFallback, group...)
				continue
			}
			if out.err != nil || len(out.results) != len(group) {
				batchErr := out.err
				if batchErr == nil {
					batchErr = fmt.Errorf("unexpected batch result count: got %d, want %d", len(out.results), len(group))
				}
				w.logger.Warn("Pass 2 batch segment analysis failed; falling back to synchronous analysis",
					zap.String("session_id", p.SessionID),
					zap.String("model", groupModel),
					zap.Int("segment_count", len(group)),
					zap.Error(batchErr))
				syncFallback = append(syncFallback, group...)
				continue
			}
			for j, br := range out.results {
				if br.Err != nil && isRetryableActivityReviewAIError(ctx, br.Err) {
					w.logger.Warn("Pass 2 batch item hit transient error; retrying segment synchronously",
						zap.String("session_id", p.SessionID),
						zap.String("model", groupModel),
						zap.Int("segment", group[j].idx+1),
						zap.Error(br.Err))
					if br.Usage != nil {
						apiCalls++
					}
					syncFallback = append(syncFallback, group[j])
					continue
				}
				segResults[group[j].idx] = segmentAnalysisResult{
					analysis: br.Analysis,
					err:      br.Err,
				}
			}
		}
		syncFallback = append(syncFallback, oversizedSync...)
		if len(syncFallback) > 0 {
			runPass2Sync(syncFallback)
		}
	} else {
		runPass2Sync(preparedWindows)
	}

	for i, win := range windows {
		seg := win.Seg
		start := convertToSeconds(seg.Start)
		end := convertToSeconds(seg.End)
		res := segResults[i]

		apiCalls++
		if res.err != nil {
			wodComplete = false
			_, failedGaps := parseWorkoutObservations("", win.core(), i)
			progressGaps = append(progressGaps, failedGaps...)
			w.logger.Error("Segment analysis failed, skipping",
				zap.Int("segment", i+1),
				zap.String("type", seg.Type),
				zap.Error(res.err))
			continue
		}
		segAnalysis := res.analysis

		observedIntervals, observedGaps := parseWorkoutObservations(segAnalysis, seg, i)
		observedIntervals, observedGaps = ownWindowObservations(observedIntervals, observedGaps, win)
		if newWOD && !isFullyObservedRestWindow(win.core(), observedIntervals, observedGaps) {
			if evidence, ok := decodeWODEvidenceList(segAnalysis, seg); ok {
				wodEvidence = append(wodEvidence, clipWODEvidence(evidence, win)...)
			} else if !strings.Contains(segAnalysis, "```wod_evidence") {
				if fallback, ok := wodEvidenceFromObservedIntervals(observedIntervals); ok {
					wodEvidence = append(wodEvidence, fallback...)
				} else {
					wodComplete = false
				}
			} else {
				wodComplete = false
			}
		}
		progressIntervals = append(progressIntervals, observedIntervals...)
		progressGaps = append(progressGaps, observedGaps...)
		highlightCandidates = append(highlightCandidates, parseHighlightCandidates(segAnalysis, highlightSource{
			Index:           i,
			Start:           start.Seconds(),
			End:             end.Seconds(),
			Movement:        seg.Type,
			HasBounds:       true,
			HardGapBoundary: !win.Split,
		})...)

		headerSeg := seg
		if !win.Split {
			headerSeg = win.core()
		}
		allAnalysis.WriteString(fmt.Sprintf("\n\n---\n## 세그먼트 %d: %s (%s ~ %s)\n\n", i+1, headerSeg.Type, headerSeg.Start, headerSeg.End))
		allAnalysis.WriteString(segAnalysis)
	}
	sortWODEvidence(wodEvidence)

	analysis := allAnalysis.String()
	if analysis == "" {
		return fmt.Errorf("all segment analyses failed")
	}

	normalizedHighlights := consolidateHighlightCandidates(highlightCandidates, HighlightNormalizeOptions{
		VideoEndSeconds: upload.VideoDuration.Seconds(),
	})
	highlightSegments := ""
	if len(normalizedHighlights) > 0 {
		highlightSegments = MarshalHighlightSegments(normalizedHighlights)
	}
	w.logger.Info("Highlight evidence consolidated",
		zap.String("session_id", p.SessionID),
		zap.Int("candidate_count", len(highlightCandidates)),
		zap.Int("event_count", len(normalizedHighlights)))
	normalizedWorkout := ""
	if (p.WorkoutType == "" || p.WorkoutType == WorkoutTypeWOD) && strings.TrimSpace(p.WODDescription) != "" {
		normalizedWorkout = w.normalizeWorkout(ctx, p.SessionID, p.ProfileID, p.WODDescription, p.Movements)
	}
	progress := w.buildWorkoutProgress(ctx, p, localFilePath, progressIntervals, progressGaps, upload.VideoDuration.Seconds(), normalizedWorkout)
	progressJSON, err := json.Marshal(progress)
	if err != nil {
		return fmt.Errorf("encode workout progress: %w", err)
	}
	var sessionScore string
	if newWOD {
		sessionScore = w.synthesizeWODWithProgress(ctx, p, wodStart, wodEvidence, wodComplete, progress, "", observeWODUsage)
	} else {
		sessionScore = w.assessWorkoutProgress(ctx, p, progress, "", observeWODUsage)
	}
	analysis += "\n\n```score\n" + sessionScore + "\n```"

	mobilityObs := sanitizeMobilityObservations(parseMobilityObservations(analysis))
	mobilityJSON := marshalMobilityObservations(mobilityObs)
	stretchRecsJSON := w.recommendStretches(ctx, p.ProfileID, p.SessionID, mobilityObs, p.Injuries)

	expiresAt := uploadTime.Add(47 * time.Hour)
	result := &db.AnalysisResult{
		SessionID:              p.SessionID,
		Status:                 "COMPLETED",
		Output:                 analysis,
		AnalysisType:           db.AnalysisTypeWOD,
		HighlightSegments:      highlightSegments,
		WODDescription:         p.WODDescription,
		SessionScore:           sessionScore,
		WorkoutProgress:        db.NullableJSONDocument(progressJSON),
		NormalizedWorkout:      normalizedWorkout,
		MobilityObservations:   mobilityJSON,
		StretchRecommendations: stretchRecsJSON,
		AvailableVideos:        db.CommaStringArray{"merged"},
		GeminiFileURI:          upload.FileURI,
		GeminiFileName:         upload.FileName,
		GeminiMIMEType:         upload.MIMEType,
		GeminiFileExpiresAt:    &expiresAt,
	}
	result.ProfileID = p.ProfileID
	if err := w.persistVideoAnalysisCompleted(ctx, p, result); err != nil {
		return fmt.Errorf("failed to persist completed video analysis: %w", err)
	}
	success = true

	w.logger.Info("Two-pass analysis completed",
		zap.String("session_id", p.SessionID),
		zap.Int("segments_analyzed", len(segments)))

	// Auto-enqueue hardsub generation now that the final analysis is available.
	// The hardsub worker will fetch this analysis and burn it as subtitles.
	w.enqueueHardSub(p.SessionID, p.ProfileID, p.EnableTTS)

	// Agentic follow-up: pass fileURI/fileName so injury analysis can reuse the uploaded video
	if hasInjuries {
		focusTimestamps := parseInjuryTimestamps(analysis)
		injuryTask, taskErr := NewInjuryAnalysisTask(p.SessionID, p.FilePath, p.Injuries, p.ProfileID, focusTimestamps)
		if taskErr != nil {
			w.logger.Error("Failed to create injury analysis task", zap.Error(taskErr))
		} else {
			// Attach file info to the injury task payload
			var injPayload InjuryAnalysisPayload
			_ = json.Unmarshal(injuryTask.Payload(), &injPayload)
			injPayload.GeminiFileURI = upload.FileURI
			injPayload.GeminiFileName = upload.FileName
			injPayload.GeminiMIMEType = upload.MIMEType

			pMode := p.PipelineMode
			if pMode == "" {
				pMode = string(w.PipelineMode)
			}
			injPayload.PipelineMode = pMode

			data, _ := json.Marshal(injPayload)
			injuryTask = asynq.NewTask(TypeInjuryAnalysis, data)

			if _, enqErr := w.QueueClient.Enqueue(injuryTask); enqErr != nil {
				w.logger.Error("Failed to enqueue injury analysis task", zap.Error(enqErr))
			} else {
				w.logger.Info("Injury analysis enqueued with file URI",
					zap.String("session_id", p.SessionID),
					zap.String("file_uri", upload.FileURI),
					zap.Strings("injuries", p.Injuries))
			}
		}
	}

	pMode := p.PipelineMode
	if pMode == "" {
		pMode = string(w.PipelineMode)
	}
	w.recordStageMetrics(p.SessionID, p.ProfileID, "video_analysis", pMode, apiCalls, 0, fileSizeBytes, time.Since(started))
	return nil
}

// Reserve early/late pairs for selected warmup movements before filling the
// remaining budget. Omitted intervals remain unassessed in workout_progress.
func omittedIndexedSegments(indexed, selected []Segment) []Segment {
	kept := map[Segment]bool{}
	for _, seg := range selected {
		kept[seg] = true
	}
	omitted := []Segment{}
	for _, seg := range indexed {
		if !kept[seg] {
			omitted = append(omitted, seg)
		}
	}
	return omitted
}

// Rest is complete coverage only when the current-window observer directly
// identifies the target through the entire window. Missing evidence is unknown.
func isFullyObservedRestWindow(seg Segment, intervals []workoutprogress.Interval, gaps []workoutprogress.Gap) bool {
	if len(intervals) == 0 || len(gaps) > 0 {
		return false
	}
	start, end := convertToSeconds(seg.Start).Seconds(), convertToSeconds(seg.End).Seconds()
	cursor := start
	for _, in := range intervals {
		if in.Activity != "rest" || math.Abs(in.Start-cursor) > 0.01 {
			return false
		}
		cursor = in.End
	}
	return math.Abs(cursor-end) <= 0.01
}

func preserveWarmupTrajectories(all, selected []Segment, budget int) []Segment {
	if budget <= 0 {
		return nil
	}
	var types []string
	seenTypes := map[string]bool{}
	for _, seg := range append(append([]Segment(nil), selected...), all...) {
		key := strings.ToLower(strings.TrimSpace(seg.Type))
		if !seenTypes[key] && !video_analysis.IsNonExerciseMovement(seg.Type) {
			types = append(types, key)
			seenTypes[key] = true
		}
	}
	result := []Segment{}
	seen := map[string]bool{}
	keyFor := func(seg Segment) string { return seg.Start + "|" + seg.End + "|" + strings.ToLower(seg.Type) }
	add := func(seg Segment) {
		key := keyFor(seg)
		if len(result) < budget && !seen[key] {
			result = append(result, seg)
			seen[key] = true
		}
	}
	for _, kind := range types {
		matching := []Segment{}
		for _, seg := range all {
			if strings.ToLower(strings.TrimSpace(seg.Type)) == kind {
				matching = append(matching, seg)
			}
		}
		if len(matching) == 0 {
			continue
		}
		sort.SliceStable(matching, func(i, j int) bool { return convertToSeconds(matching[i].Start) < convertToSeconds(matching[j].Start) })
		needed := 1
		if len(matching) > 1 {
			needed = 2
		}
		if len(result)+needed <= budget {
			add(matching[0])
			add(matching[len(matching)-1])
		}
	}
	for _, seg := range selected {
		add(seg)
	}
	sort.SliceStable(result, func(i, j int) bool { return convertToSeconds(result[i].Start) < convertToSeconds(result[j].Start) })
	return result
}

const independentSegmentPolicy = `
## 독립 구간 관찰
현재 영상 구간에서 직접 보이는 대상 인물의 동작, 완료된 반복, 반복 시점, 자세, 정렬, 가동범위와 템포만 기록하세요.
이전 구간의 상태, 이전 점수나 이전 평가를 추측하거나 참조하지 마세요. 세션 점수와 누적 강도 평가는 별도 최종 평가 단계의 역할입니다. 관찰 단계에서 피로 원인, 힘 저하 또는 회복률을 추론하지 마세요.
현재 구간 안에서도 서로 다른 반복/세트의 관찰 시점을 보존하세요. 긴 구간을 한 문장의 평균 평가로 압축하지 마세요.
운동 계획과 프로필은 참고 정보이며 실제 수행 사실은 현재 영상으로 확인하세요. 복압이나 근육 활성은 영상만으로 확정하지 마세요.
현재 보이는 자세에 대한 짧은 안내는 가능하지만 과거 대비 개선/악화나 누적 피로를 코칭하지 마세요.
세션 점수(score) 블록을 생성하지 마세요.
`

// continuousSegmentPolicy: the window follows one person's continuous activity
// (Tracking), while movement assessment stays current-window only.
const continuousSegmentPolicy = `
## 연속 활동 구간
이 구간은 휴식으로 끊기지 않고 이어진 대상 인물의 활동 구간이며, 10초 청크 경계로 자르지 않았습니다.
구간 안에서 종목 전환이나 실제 휴식이 보이면 보이는 시각 그대로 별도 interval로 나누어 기록하세요. 같은 종목이 이어지면 하나의 interval로 기록하세요.
청크 라벨과 후보 종목은 대상 인물과 활동을 따라가기 위한 참고 정보입니다. 현재 영상과 모순되면 현재 영상을 따르세요.
자세·가동범위·템포 평가는 현재 구간에서 보이는 것만 기록하고, 직전 운동이나 누적 수행을 원인이나 변명으로 쓰지 마세요.
`

// Legacy history/final parameters are deliberately ignored. A video observer
// has the same inputs at the beginning and end of a session.
func (w *Worker) buildSegmentAnalysisPrompt(p VideoAnalysisPayload, seg Segment, wodContext, _ string, _ bool) string {
	personalProfile := w.lookupProfileString(p.ProfileID)

	prompt := fmt.Sprintf(`# 운동 영상 분석 요청
운동 영상 관찰자로서 이 구간(%s ~ %s)에서 직접 보이는 사실만 기록해 주세요. 내부 상태나 동작 변화의 원인을 설명하지 마세요.

## 중간 종목 라벨 (확정 아님)
이 구간의 이전 청크 라벨은 '%s'입니다. 현재 구간의 대상 인물 영상 근거로 다시 식별하고, 근거가 모순되면 라벨을 교정하거나 Unknown으로 판단하세요.

## 개인 프로필
%s
`, seg.Start, seg.End, seg.Type, personalProfile)
	if candidates := segmentCandidateMovements(seg); len(candidates) > 1 {
		prompt += fmt.Sprintf("\n이 구간의 청크 후보 종목(확정 아님): %s\n", strings.Join(candidates, ", "))
	}
	prompt += continuousSegmentPolicy
	prompt += w.buildTargetPersonContext(p.ProfileID, p.SessionID)

	// WOD context (type-specific analysis guidance)
	if wodContext != "" {
		prompt += wodContext
	}

	prompt += independentSegmentPolicy
	if IsRecoveryWorkoutType(p.WorkoutType) {
		prompt += promptpkg.RecoveryChunkPolicyPrompt
	}
	if hasSegmentTravelingPolicyContext(p, seg) {
		prompt += promptpkg.TravelingMovementPolicyPrompt
	}
	prompt += promptpkg.MovementEvidenceRulesPrompt
	prompt += promptpkg.ObservationOnlyRulesPrompt
	prompt += promptpkg.SpinalObservationRulesPrompt

	if len(p.Injuries) > 0 {
		prompt += fmt.Sprintf("%s\n   - 부상 부위: %s", InjuryTimestampPrompt, strings.Join(p.Injuries, ", "))
	}

	prompt += highlightSelectionPromptFor(p.WorkoutType)
	prompt += MobilityOutputPrompt

	prompt += promptpkg.BuildMovementHintsContext(promptpkg.NormalizeMovementHintsForWOD(p.Movements, p.WODDescription))

	if len(p.Injuries) > 0 {
		prompt += fmt.Sprintf("%s\n## 알려진 부상 사항: %s", KnownInjuriesPrompt, strings.Join(p.Injuries, ", "))
	}

	prompt += fmt.Sprintf(`

## 중요: 타임스탬프 규칙
- 이 구간은 %s ~ %s 입니다.
- 모든 타임스탬프는 이 범위 안에서만 지정하세요.
- 클립 내의 초 단위로 부상 위험이 있는 정확한 시점을 설명하세요.`, seg.Start, seg.End)

	prompt += workoutObservationPrompt
	prompt += promptpkg.ObservationOnlyOutputCheckPrompt
	return prompt
}

// parseSegments extracts the JSON array of Segment from the model's indexing output.
func parseSegments(text string) []Segment {
	re := regexp.MustCompile("(?s)```json\\s*(.*?)\\s*```")
	match := re.FindStringSubmatch(text)
	jsonStr := text
	if len(match) > 1 {
		jsonStr = match[1]
	}

	var segments []Segment
	_ = json.Unmarshal([]byte(jsonStr), &segments)
	return segments
}

func shouldSplitVideoForPass1(segments, skippedSegments []Segment, videoDuration, maxChunkEndSecs float64) bool {
	if len(segments) == 0 && len(skippedSegments) == 0 {
		return true
	}
	if videoDuration > 0 && videoDuration-maxChunkEndSecs > float64(splitChunkDurationSecs) {
		return true
	}
	return false
}

// queryMaxChunkEndSecs returns the maximum verified media-clock end timestamp
// from COMPLETED chunk analysis records for the given session. Capture-clock
// end_secs from mobile chunks are never compared against merged.mp4 duration.
func (w *Worker) queryMaxChunkEndSecs(sessionID string) float64 {
	if w.DB == nil {
		return 0
	}
	var chunks []db.ChunkAnalysisResult
	err := w.DB.Model(&db.ChunkAnalysisResult{}).
		Select("file_path, status, start_secs, end_secs, media_start_secs, media_end_secs").
		Where("session_id = ? AND status = ?", sessionID, "COMPLETED").
		Find(&chunks).Error
	if err != nil || len(chunks) == 0 {
		return 0
	}
	return db.MaxCompletedChunkMediaEndSecs(chunks)
}

func (w *Worker) loadSessionTimelineChunks(sessionID string, workoutType string) []timelineChunk {
	if w.DB == nil {
		return nil
	}

	var chunks []db.ChunkAnalysisResult
	err := w.DB.Where("session_id = ? AND status = ?", sessionID, "COMPLETED").
		Order("media_start_secs ASC NULLS LAST, id ASC").
		Find(&chunks).Error
	if err != nil || len(chunks) == 0 {
		return nil
	}
	chunks = db.FilterRedundantSplitChunks(chunks)

	timeline := make([]timelineChunk, 0, len(chunks))
	for _, chunk := range chunks {
		if !debugMediaIntervalValid(chunk.MediaStartSecs, chunk.MediaEndSecs) {
			continue
		}
		timeline = append(timeline, newTimelineChunk(chunk, workoutType))
	}
	return timeline
}

// buildChunkSegments also returns the verified media of chunks that chunk
// analysis explicitly classified as non-exercise, so their omission is recorded
// as skipped_non_exercise instead of unobserved media.
func (w *Worker) buildChunkSegments(sessionID string, workoutType string) ([]Segment, []Segment) {
	timeline := w.loadSessionTimelineChunks(sessionID, workoutType)
	if len(timeline) == 0 {
		return nil, nil
	}
	// Continuous active chunks form one bout regardless of chunk edges or
	// label jitter; a single non-active chunk between active ones is bridged.
	return buildContinuousSegments(timeline)
}

func formatSegmentTimestamp(seconds float64) string {
	if seconds < 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return "0:00"
	}
	totalCentis := int64(math.Round(seconds * 100))
	totalSeconds := totalCentis / 100
	centis := totalCentis % 100
	minutes := totalSeconds / 60
	wholeSeconds := totalSeconds % 60
	if centis == 0 {
		return fmt.Sprintf("%d:%02d", minutes, wholeSeconds)
	}
	if centis%10 == 0 {
		return fmt.Sprintf("%d:%02d.%d", minutes, wholeSeconds, centis/10)
	}
	return fmt.Sprintf("%d:%02d.%02d", minutes, wholeSeconds, centis)
}

// mergeSegmentsByMovement combines adjacent segments that have the same exercise
// type (case-insensitive). A timeline gap is kept so an omitted rest/setup interval
// cannot be pulled into a movement segment.
func mergeSegmentsByMovement(segments []Segment) []Segment {
	if len(segments) <= 1 {
		return segments
	}

	var merged []Segment
	current := segments[0]

	for i := 1; i < len(segments); i++ {
		// Preserve filtered rest/setup gaps even when the movement before and after
		// the gap has the same label.
		if strings.EqualFold(current.Type, segments[i].Type) &&
			segmentBoundariesTouch(current.End, segments[i].Start) {
			current.End = segments[i].End
			if segments[i].Description != "" {
				current.Description = current.Description + " | " + segments[i].Description
			}
		} else {
			merged = append(merged, current)
			current = segments[i]
		}
	}
	merged = append(merged, current)
	return merged
}

func segmentBoundariesTouch(end, start string) bool {
	endDuration, endOK := parseSegmentTimestamp(end)
	startDuration, startOK := parseSegmentTimestamp(start)
	if !endOK || !startOK {
		return false
	}
	difference := endDuration - startDuration
	// Tolerance aligns with formatSegmentTimestamp's 10ms (centisecond) resolution,
	// so adjacent boundaries straddling a rounding step (e.g. 12.0049s "0:12" and 12.0051s "0:12.01")
	// merge correctly.
	const boundaryTolerance = 10 * time.Millisecond
	return difference >= -boundaryTolerance && difference <= boundaryTolerance
}

// maxSegmentsForDuration calculates the maximum number of segments to analyze
// based on video duration: 1 segment per 2 minutes, with min 3 and max 20.
func maxSegmentsForDuration(videoDuration time.Duration) int {
	minutes := int(videoDuration.Minutes())
	max := minutes / 2
	if max < 3 {
		max = 3
	}
	if max > 20 {
		max = 20
	}
	return max
}

// TriagedSegment represents a segment scored by the triage model.
type TriagedSegment struct {
	Index  int    `json:"index"`  // 0-based index into the original segment list
	Score  int    `json:"score"`  // 1-10 coaching value score
	Reason string `json:"reason"` // Brief reason for the score
}

// triageSegments uses the Flash model to rank segments by coaching value.
// It sends the segment list + video to the model and returns the top N segments
// ordered by their original timeline position.
//
// Future optimization: use segment descriptions instead of video for cost saving,
// once chunk analysis descriptions are rich enough.
func (w *Worker) triageSegments(ctx context.Context, upload *gemini.UploadResult, segments []Segment, maxSegs int, workoutType string) ([]Segment, *gemini.TokenUsage, error) {
	triagePrompt := buildTriagePrompt(segments, maxSegs, upload.VideoDuration, workoutType)

	triageOutput, triageUsage, err := w.GeminiClient.IndexVideo(ctx, upload.FileURI, upload.MIMEType, triagePrompt)
	if err != nil {
		return nil, triageUsage, fmt.Errorf("triage model call failed: %w", err)
	}

	selected := parseTriagedSegments(triageOutput, segments, maxSegs)
	if len(selected) == 0 {
		return nil, triageUsage, fmt.Errorf("triage returned no valid segments")
	}

	return selected, triageUsage, nil
}

// buildTriagePrompt creates the Flash model prompt for segment prioritization.
func buildTriagePrompt(segments []Segment, maxSegs int, videoDuration time.Duration, workoutType string) string {
	var segList strings.Builder
	for i, seg := range segments {
		segList.WriteString(fmt.Sprintf("%d. [%s ~ %s] %s: %s\n", i, seg.Start, seg.End, seg.Type, seg.Description))
	}

	criteria := `1. **Form issues visible** - segments where posture problems, compensations, or technique errors are noted
2. **Visually established fatigue indicators** - sustained rep slowdown, cadence loss, range loss, or form breakdown during exercise; heart rate, walking, rest, recovery, and setup are not fatigue evidence
3. **High-technique movements** - complex movements (Olympic lifts, gymnastics) over simple ones (running, jumping jacks)
4. **Diversity** - try to cover different movement types rather than redundantly analyzing the same exercise
5. **Skip low-value** - rest periods, setup, transitions, or very short clips with no meaningful movement`

	if IsRecoveryWorkoutType(workoutType) {
		criteria = `1. **ROM restriction or asymmetry visible** - segments showing restricted joint range of motion, stiffness, or left-right asymmetry
2. **Hold quality & posture** - segments showing stretching holds, mobility positions, or posture alignment
3. **Movement diversity** - cover different joints/stretches rather than redundant segments
4. **Never skip slow or static holds** - static stretching holds and slow mobility movements are the core content of warm-up/cool-down sessions; do not discard them as rest. Only skip equipment setup or off-screen intervals.`
	}

	prompt := fmt.Sprintf(`## Task: Segment Triage for Coaching Analysis

You are a sports coaching expert. Below is a list of exercise segments identified in a %s workout video.
Your job is to select the **top %d segments** that would benefit most from detailed biomechanical analysis.

## Segments
%s
## Selection Criteria (in priority order)
%s

## Output Format
Return a JSON array of the top %d segment indices (0-based), sorted by coaching value (highest first).
Include a brief reason for each selection.
`,
		formatDuration(videoDuration), maxSegs, segList.String(), criteria, maxSegs)

	prompt += "\n" + "```" + "json\n" + `[{"index": 0, "score": 9, "reason": "Snatch pull shows early arm bend"}, {"index": 3, "score": 7, "reason": "Squat depth decreasing (fatigue)"}]` + "\n" + "```"

	return prompt
}

// parseTriagedSegments extracts the triaged segment indices from the model output
// and returns the corresponding segments in chronological order.
func parseTriagedSegments(output string, allSegments []Segment, maxSegs int) []Segment {
	// Extract JSON from code fence
	re := regexp.MustCompile("(?s)```json\\s*(.*?)\\s*```")
	match := re.FindStringSubmatch(output)
	jsonStr := output
	if len(match) > 1 {
		jsonStr = match[1]
	}

	var triaged []TriagedSegment
	if err := json.Unmarshal([]byte(jsonStr), &triaged); err != nil {
		return nil
	}

	// Collect valid indices, cap at maxSegs
	seen := make(map[int]bool)
	var indices []int
	for _, t := range triaged {
		if t.Index >= 0 && t.Index < len(allSegments) && !seen[t.Index] {
			seen[t.Index] = true
			indices = append(indices, t.Index)
			if len(indices) >= maxSegs {
				break
			}
		}
	}

	// Sort indices to maintain chronological order
	sort.Ints(indices)

	var selected []Segment
	for _, idx := range indices {
		selected = append(selected, allSegments[idx])
	}
	return selected
}

// convertToSeconds parses fractional or whole "MM:SS", "H:MM:SS", and plain
// seconds formats to time.Duration.
func convertToSeconds(input string) time.Duration {
	duration, ok := parseSegmentTimestamp(input)
	if !ok {
		return 0
	}
	return duration
}

func parseSegmentTimestamp(input string) (time.Duration, bool) {
	input = strings.TrimSpace(input)
	if strings.Contains(input, ":") {
		parts := strings.Split(input, ":")
		if len(parts) == 3 {
			hours, hoursErr := strconv.Atoi(parts[0])
			mins, minsErr := strconv.Atoi(parts[1])
			secs, secsErr := strconv.ParseFloat(parts[2], 64)
			if hoursErr != nil || minsErr != nil || secsErr != nil || hours < 0 || mins < 0 || secs < 0 {
				return 0, false
			}
			return secondsDuration(float64(hours*3600+mins*60) + secs), true
		}
		if len(parts) == 2 {
			mins, minsErr := strconv.Atoi(parts[0])
			secs, secsErr := strconv.ParseFloat(parts[1], 64)
			if minsErr != nil || secsErr != nil || mins < 0 || secs < 0 {
				return 0, false
			}
			return secondsDuration(float64(mins*60) + secs), true
		}
		return 0, false
	}
	clean := strings.TrimSuffix(input, "s")
	if seconds, err := strconv.ParseFloat(clean, 64); err == nil && seconds >= 0 {
		return secondsDuration(seconds), true
	}
	return 0, false
}

// filterSegments returns valid media intervals in chronological order. The
// model can emit sets out of order, and a malformed timestamp is not time zero.
func filterSegments(segments []Segment, videoDuration time.Duration) []Segment {
	var valid []Segment
	for _, seg := range segments {
		startDur, startOK := parseSegmentTimestamp(seg.Start)
		endDur, endOK := parseSegmentTimestamp(seg.End)
		if startOK && endOK && startDur >= 0 && startDur < videoDuration && endDur > startDur && endDur <= videoDuration+5*time.Second {
			valid = append(valid, seg)
		}
	}
	sort.SliceStable(valid, func(i, j int) bool {
		return convertToSeconds(valid[i].Start) < convertToSeconds(valid[j].Start)
	})
	return valid
}

// handleVideoAnalysisLegacy is the original file-upload based path.
func (w *Worker) handleVideoAnalysisLegacy(ctx context.Context, p VideoAnalysisPayload) error {
	started := time.Now()
	localFilePath, err := createTempFile("legacy-analysis", ".mp4")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(localFilePath); err != nil {
			w.logger.Error("Failed to remove temp file", zap.Error(err))
		}
	}()

	w.logger.Info("Downloading file from GCS", zap.String("uri", p.FilePath), zap.String("dest", localFilePath))
	if err := w.downloadAnalysisInput(ctx, p, localFilePath); err != nil {
		return fmt.Errorf("failed to download file from GCS: %w", err)
	}

	fi, _ := os.Stat(localFilePath)
	var fileSizeBytes int64
	if fi != nil {
		fileSizeBytes = fi.Size()
	}

	videoDuration := w.MediaRunner.ProbeVideoDuration(ctx, localFilePath)
	w.logger.Info("Probed video duration", zap.Float64("duration_secs", videoDuration))

	if videoDuration > maxAnalysisVideoDuration.Seconds() {
		w.logger.Error("Video duration exceeds maximum analysis limit (legacy)",
			zap.String("session_id", p.SessionID),
			zap.Float64("duration_secs", videoDuration),
			zap.Float64("max_duration_secs", maxAnalysisVideoDuration.Seconds()))

		mergedAvailable := w.ensureMergedPlaybackVideo(ctx, p, localFilePath)
		failedResult := &db.AnalysisResult{
			SessionID:    p.SessionID,
			ProfileID:    p.ProfileID,
			Status:       "FAILED",
			Output:       videoTooLongUserMessage,
			AnalysisType: db.AnalysisTypeWOD,
		}
		if mergedAvailable {
			failedResult.AvailableVideos = db.CommaStringArray{"merged"}
		}
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if dbErr := w.persistVideoAnalysisFailed(persistCtx, p, failedResult); dbErr != nil {
			w.logger.Error("Failed to persist legacy FAILED analysis result for overlong video",
				zap.String("session_id", p.SessionID),
				zap.Error(dbErr))
			return fmt.Errorf("failed to persist FAILED analysis result for overlong video: %w", dbErr)
		}
		return fmt.Errorf("%w (%.1fs, max %s): %w",
			errVideoTooLong, videoDuration, maxAnalysisVideoDuration, asynq.SkipRetry)
	}

	prompt := w.buildAnalysisPrompt(p, videoDuration)

	analysis, geminiFile, usage, err := w.GeminiClient.AnalyzeVideo(ctx, localFilePath, prompt)

	// Clean up Gemini file if it was uploaded
	if geminiFile != "" {
		defer func() {
			if err := w.GeminiClient.DeleteFile(ctx, geminiFile); err != nil {
				w.logger.Error("Failed to delete file from Gemini", zap.Error(err))
			}
		}()
	}

	// Save token usage regardless of analysis outcome
	w.saveTokenUsage(p.SessionID, p.ProfileID, "video:legacy", usage)

	// retry if analysis is empty
	if analysis == "" {
		w.logger.Warn("Analysis failed. Retrying...", zap.Error(err))
		return fmt.Errorf("analysis is empty")
	}

	if err != nil {
		if os.IsNotExist(err) {
			w.logger.Error("File not found. Skipping analysis.", zap.Error(err))
			return asynq.SkipRetry
		}

		w.logger.Error("Analysis failed", zap.Error(err))

		failedResult := &db.AnalysisResult{
			SessionID: p.SessionID,
			Status:    "FAILED",
			Output:    "An internal error occurred during analysis.",
		}
		failedResult.ProfileID = p.ProfileID
		if dbErr := w.persistVideoAnalysisFailed(ctx, p, failedResult); dbErr != nil {
			w.logger.Error("Failed to persist legacy FAILED analysis result",
				zap.String("session_id", p.SessionID),
				zap.Error(dbErr))
		}

		return err
	}

	// Parse and consolidate full-video highlight evidence using authoritative
	// media bounds. Exact observation intervals remain inside padded events.
	legacyCandidates := parseHighlightCandidates(analysis, highlightSource{
		Index: -1, Start: 0, End: videoDuration, HasBounds: videoDuration > 0,
	})
	normalizedHighlights := consolidateHighlightCandidates(legacyCandidates, HighlightNormalizeOptions{
		VideoEndSeconds: videoDuration,
	})
	highlightSegments := ""
	if len(normalizedHighlights) > 0 {
		highlightSegments = MarshalHighlightSegments(normalizedHighlights)
	}

	legacyNormalizedWorkout := ""
	if (p.WorkoutType == "" || p.WorkoutType == WorkoutTypeWOD) && strings.TrimSpace(p.WODDescription) != "" {
		legacyNormalizedWorkout = w.normalizeWorkout(ctx, p.SessionID, p.ProfileID, p.WODDescription, p.Movements)
	}
	// The full video is one independent observation window. A missing verified
	// duration cannot establish event bounds, so it produces unavailable evidence.
	var legacyIntervals []workoutprogress.Interval
	var legacyGaps []workoutprogress.Gap
	if videoDuration > 0 {
		wholeVideo := Segment{Start: "0:00", End: fmt.Sprintf("%.9f", videoDuration), Type: "Full Video"}
		legacyIntervals, legacyGaps = parseWorkoutObservations(analysis, wholeVideo, 0)
	}
	legacyProgress := w.buildWorkoutProgress(ctx, p, localFilePath, legacyIntervals, legacyGaps, videoDuration, legacyNormalizedWorkout)
	legacyProgressJSON, encodeErr := json.Marshal(legacyProgress)
	if encodeErr != nil {
		return fmt.Errorf("encode legacy workout progress: %w", encodeErr)
	}
	legacyCalls := 1
	legacySessionScore := w.assessWorkoutProgress(ctx, p, legacyProgress, "", func(task string, finalUsage *gemini.TokenUsage) {
		legacyCalls++
		w.saveTokenUsage(p.SessionID, p.ProfileID, task, finalUsage)
	})
	analysis += "\n\n```score\n" + legacySessionScore + "\n```"

	legacyMobilityObs := sanitizeMobilityObservations(parseMobilityObservations(analysis))
	legacyMobilityJSON := marshalMobilityObservations(legacyMobilityObs)
	legacyStretchRecsJSON := w.recommendStretches(ctx, p.ProfileID, p.SessionID, legacyMobilityObs, p.Injuries)

	result := &db.AnalysisResult{
		SessionID:              p.SessionID,
		Status:                 "COMPLETED",
		Output:                 analysis,
		AnalysisType:           db.AnalysisTypeWOD,
		HighlightSegments:      highlightSegments,
		WODDescription:         p.WODDescription,
		SessionScore:           legacySessionScore,
		WorkoutProgress:        db.NullableJSONDocument(legacyProgressJSON),
		NormalizedWorkout:      legacyNormalizedWorkout,
		MobilityObservations:   legacyMobilityJSON,
		StretchRecommendations: legacyStretchRecsJSON,
		AvailableVideos:        db.CommaStringArray{"merged"},
	}
	result.ProfileID = p.ProfileID
	if err := w.persistVideoAnalysisCompleted(ctx, p, result); err != nil {
		return fmt.Errorf("failed to persist completed legacy video analysis: %w", err)
	}

	w.logger.Info("Analysis completed", zap.String("session_id", p.SessionID), zap.String("analysis", analysis))

	// Auto-enqueue hardsub generation now that the final analysis is available.
	w.enqueueHardSub(p.SessionID, p.ProfileID, p.EnableTTS)

	// Agentic follow-up: if injuries are present, enqueue injury-focused re-analysis
	if len(p.Injuries) > 0 {
		focusTimestamps := parseInjuryTimestamps(analysis)
		injuryTask, taskErr := NewInjuryAnalysisTask(p.SessionID, p.FilePath, p.Injuries, p.ProfileID, focusTimestamps)
		if taskErr != nil {
			w.logger.Error("Failed to create injury analysis task", zap.Error(taskErr))
		} else {
			pMode := p.PipelineMode
			if pMode == "" {
				pMode = string(w.PipelineMode)
			}
			var injPayload InjuryAnalysisPayload
			if err := json.Unmarshal(injuryTask.Payload(), &injPayload); err == nil {
				injPayload.PipelineMode = pMode
				if data, err := json.Marshal(injPayload); err == nil {
					injuryTask = asynq.NewTask(injuryTask.Type(), data)
				}
			}

			if _, enqErr := w.QueueClient.Enqueue(injuryTask); enqErr != nil {
				w.logger.Error("Failed to enqueue injury analysis task", zap.Error(enqErr))
			} else {
				w.logger.Info("Injury analysis enqueued",
					zap.String("session_id", p.SessionID),
					zap.Strings("injuries", p.Injuries),
					zap.String("focus_timestamps", focusTimestamps))
			}
		}
	}

	pMode := p.PipelineMode
	if pMode == "" {
		pMode = string(w.PipelineMode)
	}
	w.recordStageMetrics(p.SessionID, p.ProfileID, "video_analysis", pMode, legacyCalls, 0, fileSizeBytes, time.Since(started))
	return nil
}

func (w *Worker) buildAnalysisPrompt(p VideoAnalysisPayload, videoDurationSecs float64) string {
	prompt := analysisPromptFor(p.WorkoutType) + promptpkg.MovementEvidenceRulesPrompt + promptpkg.ObservationOnlyRulesPrompt + promptpkg.SpinalObservationRulesPrompt

	if wod := promptpkg.BuildWODContext(p.WODDescription); wod != "" {
		prompt += wod
	}

	// When injuries are present, add a section requesting structured injury timestamps
	if len(p.Injuries) > 0 {
		prompt += fmt.Sprintf("%s\n   - 부상 부위: %s", InjuryTimestampPrompt, strings.Join(p.Injuries, ", "))
	}

	// Always request highlight segments for short-form video generation
	prompt += highlightSelectionPromptFor(p.WorkoutType)
	prompt += MobilityOutputPrompt

	prompt += promptpkg.BuildMovementHintsContext(promptpkg.NormalizeMovementHintsForWOD(p.Movements, p.WODDescription))

	if len(p.Injuries) > 0 {
		prompt += fmt.Sprintf("%s\n## 알려진 부상 사항: %s", KnownInjuriesPrompt, strings.Join(p.Injuries, ", "))
	}

	personalProfile := w.lookupProfileString(p.ProfileID)

	w.logger.Info("Personal Profile", zap.Uint("profile_id", p.ProfileID), zap.String("personal_profile", personalProfile))

	prompt += fmt.Sprintf("%s\n## 개인 프로필: %s", PersonalProfilePrompt, personalProfile)
	prompt += w.buildTargetPersonContext(p.ProfileID, p.SessionID)

	// Ground timestamps with actual video duration to prevent hallucinated timestamps.
	if videoDurationSecs > 0 {
		minutes := int(videoDurationSecs) / 60
		seconds := int(videoDurationSecs) % 60
		prompt += fmt.Sprintf(`

## 중요: 타임스탬프 정확도 규칙
- 이 영상의 총 재생 시간은 %d분 %d초입니다.
- 모든 타임스탬프(핵심 구간, 하이라이트, 부상 관련)는 반드시 영상의 실제 장면과 정확히 일치해야 합니다.
- 영상에 존재하지 않는 장면의 타임스탬프를 절대 생성하지 마세요.
- 모든 타임스탬프는 0:00 ~ %d:%02d 범위 안에 있어야 합니다.
- 타임스탬프를 추측하지 말고, 영상을 직접 확인하여 정확한 시점을 기록하세요.`, minutes, seconds, minutes, seconds)
		prompt += fmt.Sprintf("\n- Independent observation window: full-video media seconds 0.000 through %.9f; never exceed the exact end.\n", videoDurationSecs)
	}

	prompt += independentSegmentPolicy
	if IsRecoveryWorkoutType(p.WorkoutType) {
		prompt += promptpkg.RecoveryChunkPolicyPrompt
	}
	if hasLegacyTravelingPolicyContext(p) {
		prompt += promptpkg.TravelingMovementPolicyPrompt
	}
	prompt += workoutObservationPrompt
	prompt += promptpkg.ObservationOnlyOutputCheckPrompt

	return prompt
}

// ParseHighlightSegments is the compatibility entrypoint used by admin reparse
// and legacy/debug paths that do not have per-segment provenance. New two-pass
// analysis parses each response immediately and supplies authoritative bounds.
func ParseHighlightSegments(analysisOutput string) string {
	candidates := parseHighlightCandidates(analysisOutput, highlightSource{Index: -1})
	if len(candidates) == 0 {
		return ""
	}
	return MarshalHighlightSegments(consolidateHighlightCandidates(candidates, HighlightNormalizeOptions{}))
}

func isHeartRateOnlyFatigueHighlight(highlight HighlightSegment) bool {
	typeName := strings.ToLower(strings.TrimSpace(highlight.Type))
	if typeName != "fatigue_point" && typeName != HighlightObservationFatigueOnset {
		return false
	}
	reason := strings.ToLower(highlight.Reason)
	hasHeartRate := strings.Contains(reason, "bpm") ||
		strings.Contains(reason, "heart rate") ||
		strings.Contains(reason, "heartrate") ||
		strings.Contains(reason, "심박")
	if !hasHeartRate {
		return false
	}
	for _, visualCue := range []string{
		"slow", "cadence", "tempo", "range of motion", "form", "posture", "rep", "breakdown",
		"느려", "속도", "케이던스", "템포", "가동범위", "자세", "반복", "무너", "락아웃", "감소", "손실",
	} {
		if strings.Contains(reason, visualCue) {
			return false
		}
	}
	return true
}

// parseInjuryTimestamps extracts all JSON arrays from ```injury_timestamps``` code blocks
// or <injury_timestamps> XML tags in the WOD analysis output. When multiple blocks exist
// (one per segment), all timestamps are merged into a single JSON array.
// Returns the raw JSON string, or empty on failure.
func parseInjuryTimestamps(analysisOutput string) string {
	matches := injuryTimestampBlockRegex.FindAllStringSubmatch(analysisOutput, -1)
	if len(matches) == 0 {
		return ""
	}

	var allTimestamps []json.RawMessage
	for _, match := range matches {
		// The regex has two capture groups (backtick vs XML); pick the non-empty one.
		jsonStr := firstNonEmpty(match[1:])
		if jsonStr == "" {
			continue
		}
		var parsed []json.RawMessage
		if err := json.Unmarshal([]byte(jsonStr), &parsed); err != nil || len(parsed) == 0 {
			continue
		}
		allTimestamps = append(allTimestamps, parsed...)
	}

	if len(allTimestamps) == 0 {
		return ""
	}

	result, err := json.Marshal(allTimestamps)
	if err != nil {
		return ""
	}
	return string(result)
}

// firstNonEmpty returns the first non-empty string from the given slice.
func firstNonEmpty(ss []string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func isUnknownSegment(seg Segment) bool {
	return strings.EqualFold(strings.TrimSpace(seg.Type), "unknown")
}

func (w *Worker) warmupPass2FPS() float64 {
	if w != nil && w.WarmupPass2FPS > 0 && !math.IsNaN(w.WarmupPass2FPS) && !math.IsInf(w.WarmupPass2FPS, 0) {
		return w.WarmupPass2FPS
	}
	return defaultWarmupPass2FPS
}

const (
	pass2SyncFallbackHeadroom          = 10 * time.Minute
	videoSegmentBatchMaxRawBytes       = 8 * 1024 * 1024  // 8 MiB raw -> ~10.7 MiB base64 JSON, well under 20 MB inline limit
	videoSegmentBatchMaxSingleRawBytes = 14 * 1024 * 1024 // 14 MiB raw -> ~18.7 MiB base64 JSON max for a single-segment batch
	videoSegmentBatchMaxItems          = 25
	maxConcurrentPass2Batches          = 4
)

func pass2WindowInlineRawBytes(prompt string, images [][]byte) int {
	rawBytes := len(prompt)
	for _, img := range images {
		rawBytes += len(img)
	}
	return rawBytes
}

// partitionInlineBatchIndices splits item indices into size- and count-bounded
// inline batch chunks, routing any single item larger than maxSingleRawBytes
// directly to oversized (for synchronous execution).
func partitionInlineBatchIndices(rawSizes []int, maxRawBytes, maxSingleRawBytes, maxItems int) (batches [][]int, oversized []int) {
	eligible := make([]int, 0, len(rawSizes))
	for i, sz := range rawSizes {
		if maxSingleRawBytes > 0 && sz > maxSingleRawBytes {
			oversized = append(oversized, i)
			continue
		}
		eligible = append(eligible, i)
	}
	if len(eligible) == 0 {
		return nil, oversized
	}
	chunks := partitionActivityReviewBatchItems(len(eligible), func(j int) int {
		return rawSizes[eligible[j]]
	}, maxRawBytes, maxItems)
	batches = make([][]int, 0, len(chunks))
	for _, chunk := range chunks {
		mapped := make([]int, len(chunk))
		for k, j := range chunk {
			mapped[k] = eligible[j]
		}
		batches = append(batches, mapped)
	}
	return batches, oversized
}

func pass2BatchRemainingWaves(unitIdx, totalUnits, maxConcurrent int) int {
	if totalUnits <= 0 || maxConcurrent <= 0 {
		return 1
	}
	totalWaves := (totalUnits + maxConcurrent - 1) / maxConcurrent
	remaining := totalWaves - (unitIdx / maxConcurrent)
	if remaining < 1 {
		return 1
	}
	return remaining
}

func pass2BatchTimeout(ctx context.Context, configured time.Duration, remainingGroups int) (time.Duration, bool) {
	if configured <= 0 {
		configured = defaultGeminiBatchTimeout
	}
	if remainingGroups < 1 {
		remainingGroups = 1
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return configured, true
	}
	budget := time.Until(deadline) - pass2SyncFallbackHeadroom
	if budget <= 0 {
		return 0, false
	}
	perGroup := budget / time.Duration(remainingGroups)
	if perGroup <= 0 {
		return 0, false
	}
	if perGroup < configured {
		return perGroup, true
	}
	return configured, true
}

const (
	wodCyclicPass2FPS           = 2.0
	wodSlowPass2FPS             = 3.0
	chunkCandidatePrefixPattern = "청크 후보 종목:"
)

var pass2AdaptiveMovementFPS = buildPass2AdaptiveMovementFPS()

func buildPass2AdaptiveMovementFPS() map[string]float64 {
	fpsByMovement := make(map[string]float64)
	cyclicMovements := []string{
		"Row",
		"Echo Bike",
		"Bike Erg",
		"Skierg",
		"Run",
		"Shuttle Run",
		"Farmer's Carry",
	}
	for _, name := range cyclicMovements {
		fpsByMovement[name] = wodCyclicPass2FPS
	}
	for _, group := range movement.MovementGroups {
		if group.Category == "Yoga" {
			for _, name := range group.Movements {
				fpsByMovement[name] = wodCyclicPass2FPS
			}
		}
	}
	slowStepMovements := []string{
		"Wall Walk",
		"Handstand Walk",
		"Box Step-up",
		"Box Step-over",
		"DB Box Step-up",
		"DB Box Step-over",
		"Weighted Box Step-up",
		"Weighted Box Step-over",
		"Sandbag Box Step-up",
		"Sandbag Box Step-over",
	}
	for _, name := range slowStepMovements {
		fpsByMovement[name] = wodSlowPass2FPS
	}
	return fpsByMovement
}

func splitSegmentMovementLabels(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if canonical := movement.Canonical(trimmed); canonical != "" {
		return []string{canonical}
	}
	parts := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == '/' || r == '+' || r == '|'
	})
	labels := make([]string, 0, len(parts))
	for _, part := range parts {
		if piece := strings.TrimSpace(part); piece != "" {
			labels = append(labels, piece)
		}
	}
	return labels
}

func extractChunkCandidateLabels(description string) []string {
	rest := description
	var labels []string
	for {
		idx := strings.Index(rest, chunkCandidatePrefixPattern)
		if idx < 0 {
			break
		}
		after := rest[idx+len(chunkCandidatePrefixPattern):]
		clause := after
		if pipe := strings.Index(after, "|"); pipe >= 0 {
			clause = after[:pipe]
			rest = after[pipe+1:]
		} else {
			rest = ""
		}
		labels = append(labels, splitSegmentMovementLabels(clause)...)
		if rest == "" {
			break
		}
	}
	return labels
}

// adaptivePass2FPS lowers WOD Pass 2 sampling only when every movement in the bout
// (both Segment.Type and any Pass 1 chunk candidate list) is a known cyclic/Yoga (2 FPS)
// or slow/step (3 FPS) movement. Any fast, mixed, ambiguous, or unrecognized movement
// returns 0 so callers keep the full 5.0 FPS default.
func adaptivePass2FPS(seg Segment) float64 {
	if seg.hasUnknownMovement {
		return 0
	}
	labels := splitSegmentMovementLabels(seg.Type)
	labels = append(labels, extractChunkCandidateLabels(seg.Description)...)
	if len(labels) == 0 {
		return 0
	}

	maxFPS := 0.0
	for _, label := range labels {
		canonical := movement.Canonical(label)
		if canonical == "" {
			return 0
		}
		fps, ok := pass2AdaptiveMovementFPS[canonical]
		if !ok || fps <= 0 {
			return 0
		}
		if fps > maxFPS {
			maxFPS = fps
		}
	}
	return maxFPS
}

func (w *Worker) resolvePass2SegmentOptions(workoutType string, seg Segment) (model string, fps float64) {
	if NormalizeWorkoutType(workoutType) == WorkoutTypeWarmup {
		return gemini.ModelHydrogen4, w.warmupPass2FPS()
	}
	if isUnknownSegment(seg) {
		return gemini.ModelHydrogen4, 0
	}
	return "", adaptivePass2FPS(seg)
}
