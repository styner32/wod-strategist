package worker

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/wodeval"
)

// ScoreOutputPrompt instructs the model to emit a structured score JSON block at the end
// of the analysis. Scores are anchored to absolute CrossFit standards for the user's fitness
// level — NOT relative to the user's own past performance (to prevent grade inflation).
const ScoreOutputPrompt = `

## 세션 점수 (Session Score)
분석이 끝나면 반드시 아래 형식의 **score** JSON 블록을 출력하세요.

**점수 규칙:**
- **절대 기준**: 이 사용자의 피트니스 레벨(초급/중급/고급) 기준 CrossFit 표준으로 평가하세요.
- **WOD 타입 반영**: "For Time"이면 강도(intensity)를 높게 가중합니다. EMOM·스킬 WOD이면 자세(form)를 높게 가중합니다.
- **점수 인플레이션 금지**: 사용자가 최선을 다했다는 이유로 점수를 올리지 마세요. 기준은 항상 절대적입니다.
- 사용자 입력 WOD/운동 후보가 아니라 영상에서 대상 인물에게 직접 관찰되고 재검증된 운동만 movements와 점수에 포함하세요.
- 계획되었지만 보이지 않은 운동과 걷기, 휴식, 회복, 준비, 장비 세팅은 movements, 점수, 하이라이트에서 제외하세요.

` + "```score\n" + `{
  "overall": 0,
  "form": 0,
  "intensity": 0,
  "consistency": 0,
  "movements": {},
  "summary": "한 문장 요약 (한국어, 오늘 세션의 핵심 평가)"
}` + "\n```\n" + `
- overall: form×0.5 + intensity×0.3 + consistency×0.2 (스킬 WOD는 form×0.7 + 나머지 0.3)
- form: 자세 정확도 및 가동 범위 (0=매우 나쁨, 100=완벽한 표준 기술)
- intensity: 수행 강도와 페이스 (해당 레벨 기준 얼마나 열심히 하는가)
- consistency: 세트·라운드 간 동작의 일관성
- movements: 관찰된 종목별 form + intensity (예: {"Snatch": {"form": 65, "intensity": 80}})
- summary: 이번 세션 핵심 한 줄 요약 (한국어)`

// scoreBlockRegex matches ```score ... ``` fenced blocks in model output.
var scoreBlockRegex = regexp.MustCompile("(?is)```score\\s*(\\{.*?\\})\\s*```")

// SessionScore is the parsed structure of the score JSON block.
type SessionScore struct {
	Overall     int                       `json:"overall"`
	Form        int                       `json:"form"`
	Intensity   int                       `json:"intensity"`
	Consistency int                       `json:"consistency"`
	Movements   map[string]map[string]int `json:"movements"`
	Summary     string                    `json:"summary"`
}

// ParseSessionScore extracts the ```score {...} ``` JSON block from model output.
// Returns "{}" if no block is found or the JSON is malformed.
func ParseSessionScore(output string) string {
	match := scoreBlockRegex.FindStringSubmatch(output)
	if len(match) < 2 {
		return "{}"
	}
	raw := strings.TrimSpace(match[1])
	if score, ok := wodeval.Decode(raw); ok {
		encoded, _ := json.Marshal(score)
		return string(encoded)
	}
	// Validate it's parseable JSON with the expected structure
	var score SessionScore
	if err := json.Unmarshal([]byte(raw), &score); err != nil {
		return "{}"
	}
	for movement := range score.Movements {
		if video_analysis.IsNonExerciseMovement(movement) {
			delete(score.Movements, movement)
		}
	}
	// Re-marshal to ensure compact, consistent output
	out, err := json.Marshal(score)
	if err != nil {
		return "{}"
	}
	return string(out)
}

func parseSessionScore(output string) string {
	return ParseSessionScore(output)
}

// recentScoreRow holds the data needed to build one history table row.
type recentScoreRow struct {
	date        string
	wodDesc     string
	overall     int
	form        int
	intensity   string
	consistency int
}

// buildHistoryContext queries the last [limit] completed, non-archived sessions for profileID
// that have a non-empty session_score. Returns a compact Korean markdown table for prompt
// injection, or "" if no history is available.
func (w *Worker) buildHistoryContext(profileID uint, limit int) string {
	if w.DB == nil || profileID == 0 {
		return ""
	}

	type historyQueryRow struct {
		db.AnalysisResult
		WorkoutType string `gorm:"column:workout_type"`
	}

	var results []historyQueryRow
	err := w.DB.Table("analysis_results").
		Select("analysis_results.*, sessions.workout_type").
		Joins("LEFT JOIN sessions ON analysis_results.session_id = sessions.session_id").
		Where("analysis_results.profile_id = ? AND analysis_results.status = ? AND analysis_results.archived_at IS NULL AND analysis_results.session_score != '{}'",
			profileID, "COMPLETED").
		Order("analysis_results.created_at DESC").
		Limit(limit).
		Scan(&results).Error
	if err != nil || len(results) == 0 {
		return ""
	}

	var rows []recentScoreRow
	for _, r := range results {
		if score, ok := wodeval.Decode(r.SessionScore); ok && score.Overall == nil {
			continue
		}
		var score SessionScore
		if jsonErr := json.Unmarshal([]byte(r.SessionScore), &score); jsonErr != nil {
			continue
		}
		if score.Overall == 0 && score.Form == 0 {
			continue // skip zero scores (likely parse failures)
		}
		date := r.CreatedAt.In(time.FixedZone("KST", 9*60*60)).Format("01/02")
		wod := r.WODDescription
		if wod == "" {
			wod = "WOD"
		}

		normType := NormalizeWorkoutType(r.WorkoutType)
		if normType == WorkoutTypeWarmup {
			wod = "[웜업] " + wod
		} else if normType == WorkoutTypeCooldown {
			wod = "[쿨다운] " + wod
		}

		intensityStr := fmt.Sprintf("%d", score.Intensity)
		if IsRecoveryWorkoutType(r.WorkoutType) {
			intensityStr = "-"
		}
		rows = append(rows, recentScoreRow{
			date:        date,
			wodDesc:     wod,
			overall:     score.Overall,
			form:        score.Form,
			intensity:   intensityStr,
			consistency: score.Consistency,
		})
	}

	if len(rows) == 0 {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("\n\n## 최근 세션 성과 기록 (참고용)\n")
	sb.WriteString("| 날짜 | WOD | 종합 | 자세 | 강도 | 일관성 |\n")
	sb.WriteString("|------|-----|:----:|:----:|:----:|:------:|\n")
	for _, row := range rows {
		sb.WriteString(fmt.Sprintf("| %s | %s | %d | %d | %s | %d |\n",
			row.date, row.wodDesc, row.overall, row.form, row.intensity, row.consistency))
	}
	sb.WriteString("\n이 점수들을 참고하여 오늘 세션과 비교 분석하세요. 단, 오늘 점수는 절대 기준으로 새로 산정하세요.\n")
	return sb.String()
}
