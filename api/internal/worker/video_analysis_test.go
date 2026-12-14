package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/workoutprogress"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// Unit tests — no DB required
// ---------------------------------------------------------------------------

var _ = Describe("buildAnalysisPrompt", func() {
	var w *Worker

	BeforeEach(func() {
		w = &Worker{logger: zap.NewNop(), MediaRunner: media.NewRunner(true, zap.NewNop())}
	})

	It("uses the WOD prompt and keeps injury context when the workout type is wod", func() {
		prompt := w.buildAnalysisPrompt(VideoAnalysisPayload{
			WorkoutType: WorkoutTypeWOD,
			Movements:   []string{"Burpee"},
			Injuries:    []string{"Shoulder"},
		}, 0)

		Expect(prompt).To(ContainSubstring("# 운동 영상 분석 요청"))
		Expect(prompt).To(ContainSubstring("운동 후보 힌트"))
		Expect(prompt).To(ContainSubstring("Burpee"))
		Expect(prompt).To(ContainSubstring("영상에 등장한다는 보장이 없습니다"))
		Expect(prompt).To(ContainSubstring("## 알려진 부상 사항: Shoulder"))
	})
	It("keeps legacy full-video observation independent and moves all session scoring to final assessment", func() {
		for _, workoutType := range []string{WorkoutTypeAccessory, WorkoutTypeCooldown, WorkoutTypeWOD} {
			prompt := w.buildAnalysisPrompt(VideoAnalysisPayload{WorkoutType: workoutType, WODDescription: "User workout plan"}, 30.125)
			Expect(prompt).To(ContainSubstring("workout_observations"))
			Expect(prompt).To(ContainSubstring("full-video media seconds 0.000 through 30.125000000"))
			Expect(prompt).To(ContainSubstring("현재 구간 척추·골반 관찰 경계"))
			Expect(prompt).NotTo(ContainSubstring("```score"))
			Expect(prompt).NotTo(ContainSubstring("세션 전체 구조화 피로 근거"))
			Expect(prompt).NotTo(ContainSubstring("개인 종목 혼동 참고"))
		}
	})

	It("includes injury timestamp section when injuries are present", func() {
		prompt := w.buildAnalysisPrompt(VideoAnalysisPayload{
			WorkoutType: WorkoutTypeWOD,
			Movements:   []string{"Back Squat"},
			Injuries:    []string{"Lower Back"},
		}, 0)

		Expect(prompt).To(ContainSubstring("부상 관련 타임스탬프"))
		Expect(prompt).To(ContainSubstring("부상 부위: Lower Back"))
		Expect(prompt).To(ContainSubstring("json"))
	})

	It("does NOT include injury timestamp section when no injuries", func() {
		prompt := w.buildAnalysisPrompt(VideoAnalysisPayload{
			WorkoutType: WorkoutTypeWOD,
			Movements:   []string{"Burpee"},
		}, 0)

		Expect(prompt).NotTo(ContainSubstring("부상 관련 타임스탬프"))
	})

	It("requires visible target evidence and excludes unseen planned movements and non-exercise fatigue", func() {
		prompt := w.buildAnalysisPrompt(VideoAnalysisPayload{
			SessionID:      "session-evidence",
			WODDescription: "For Time: Pull-up, Rope Climb, then accessory work",
			Movements:      []string{"Pull-up", "Rope Climb"},
		}, 60)

		Expect(prompt).To(ContainSubstring("기구 접촉"))
		Expect(prompt).To(ContainSubstring("배경 인물"))
		Expect(prompt).To(ContainSubstring("목록에 있어도 보이지 않으면 결과·점수·하이라이트에서 제외"))
		Expect(prompt).To(ContainSubstring("걷기, 휴식, 회복, 준비, 장비 세팅, Unknown은 하이라이트"))
		Expect(prompt).To(ContainSubstring("fatigue_onset와 fatigue_point는 관찰 단계에서 출력하지 마세요"))
	})

	It("requests at most three exact evidence items without category quotas", func() {
		prompt := w.buildAnalysisPrompt(VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD}, 60)

		Expect(prompt).To(ContainSubstring("구간당 최대 3개"))
		Expect(prompt).To(ContainSubstring("카테고리별 개수 할당량은 없습니다"))
		Expect(prompt).To(ContainSubstring("confidence"))
		Expect(prompt).To(ContainSubstring("0.0~1.0"))
		for _, evidenceType := range []string{
			HighlightObservationPositiveForm,
			HighlightObservationFormIssue,
			HighlightObservationTechnique,
		} {
			Expect(prompt).To(ContainSubstring(evidenceType))
		}
		Expect(prompt).NotTo(ContainSubstring("카테고리별 최소"))
		Expect(prompt).NotTo(ContainSubstring("2개 이상"))
		Expect(prompt).NotTo(ContainSubstring("무제한"))
	})

	It("uses the default profile when ProfileID is 0", func() {
		prompt := w.buildAnalysisPrompt(VideoAnalysisPayload{
			WorkoutType: WorkoutTypeWOD,
			ProfileID:   0,
		}, 0)

		Expect(prompt).To(ContainSubstring("1984년 10월 17일"))
	})

	It("normalizes known workout types and defaults unknown to wod", func() {
		Expect(NormalizeWorkoutType("warmup")).To(Equal(WorkoutTypeWarmup))
		Expect(NormalizeWorkoutType("WARMUP")).To(Equal(WorkoutTypeWarmup))
		Expect(NormalizeWorkoutType("accessory")).To(Equal(WorkoutTypeAccessory))
		Expect(NormalizeWorkoutType("cooldown")).To(Equal(WorkoutTypeCooldown))
		Expect(NormalizeWorkoutType("wod")).To(Equal(WorkoutTypeWOD))
		Expect(NormalizeWorkoutType("rehab")).To(Equal(WorkoutTypeWOD))
		Expect(NormalizeWorkoutType("anything")).To(Equal(WorkoutTypeWOD))
		Expect(NormalizeWorkoutType("")).To(Equal(WorkoutTypeWOD))
	})

	It("validates known workout types and rejects unknown ones", func() {
		Expect(IsValidWorkoutType("wod")).To(BeTrue())
		Expect(IsValidWorkoutType("WOD")).To(BeTrue())
		Expect(IsValidWorkoutType("warmup")).To(BeTrue())
		Expect(IsValidWorkoutType("WARMUP")).To(BeTrue())
		Expect(IsValidWorkoutType("accessory")).To(BeTrue())
		Expect(IsValidWorkoutType("cooldown")).To(BeTrue())
		Expect(IsValidWorkoutType("rehab")).To(BeFalse())
		Expect(IsValidWorkoutType("anything")).To(BeFalse())
		Expect(IsValidWorkoutType("")).To(BeFalse())
	})
})

var _ = Describe("open-set movement prompts", func() {
	var w *Worker

	BeforeEach(func() {
		w = &Worker{logger: zap.NewNop(), MediaRunner: media.NewRunner(true, zap.NewNop())}
	})

	It("does not let nearby equipment or background athletes override target motion", func() {
		prompt := w.buildIndexPrompt(VideoAnalysisPayload{
			Movements: []string{"Rope Climb"},
		}, 2*time.Minute)

		Expect(prompt).To(ContainSubstring("suggestions, not confirmation and not a closed list"))
		Expect(prompt).To(ContainSubstring("apparatus contact"))
		Expect(prompt).To(ContainSubstring("body position"))
		Expect(prompt).To(ContainSubstring("continuous motion pattern"))
		Expect(prompt).To(ContainSubstring("A rope beside a pull-up bar does not make a target person's pull-up a rope climb"))
		Expect(prompt).To(ContainSubstring("Background athletes"))
		Expect(prompt).To(ContainSubstring(`use type "Unknown"`))
	})

	It("revalidates a preliminary chunk label during deep analysis", func() {
		prompt := w.buildSegmentAnalysisPrompt(
			VideoAnalysisPayload{Movements: []string{"Rope Climb"}},
			Segment{Start: "0:10", End: "0:20", Type: "Rope Climb"},
			"",
			"",
			false,
		)

		Expect(prompt).To(ContainSubstring("중간 종목 라벨 (확정 아님)"))
		Expect(prompt).To(ContainSubstring("현재 구간의 대상 인물 영상 근거로 다시 식별"))
		Expect(prompt).To(ContainSubstring("라벨을 교정하거나 Unknown"))
		Expect(prompt).To(ContainSubstring("힌트에 없는 종목이라도 시각적 근거가 충분"))
	})

	It("keeps every segment independent of historical or cumulative assessment", func() {
		context := "\n\n## 세션 전체 구조화 피로 근거 (모든 수신 청크 집계)\n- 구조화 청크: 4"
		first := w.buildSegmentAnalysisPrompt(VideoAnalysisPayload{}, Segment{Start: "0:00", End: "0:10", Type: "Snatch"}, "", context, false)
		last := w.buildSegmentAnalysisPrompt(VideoAnalysisPayload{}, Segment{Start: "0:10", End: "0:20", Type: "Snatch"}, "", context, true)

		Expect(first).NotTo(ContainSubstring("모든 수신 청크 집계"))
		Expect(last).NotTo(ContainSubstring("모든 수신 청크 집계"))
		Expect(last).NotTo(ContainSubstring("구조화 청크: 4"))
		Expect(last).NotTo(ContainSubstring("```score"))
		Expect(last).To(ContainSubstring("workout_observations"))
		Expect(last).To(ContainSubstring("현재 구간 척추·골반 관찰 경계"))
		unchanged := w.buildSegmentAnalysisPrompt(VideoAnalysisPayload{}, Segment{Start: "0:10", End: "0:20", Type: "Snatch"}, "", "a different history and prior score", false)
		Expect(last).To(Equal(unchanged))
	})
})

var _ = Describe("parseInjuryTimestamps", func() {
	It("extracts valid JSON from fenced injury_timestamps code block", func() {
		input := "Some analysis text...\n```injury_timestamps\n[{\"start\":\"0:32\",\"end\":\"0:45\",\"reason\":\"무릎 내전\"}]\n```\nMore text."
		result := parseInjuryTimestamps(input)
		Expect(result).To(ContainSubstring("0:32"))
	})

	It("returns empty for no JSON block", func() {
		result := parseInjuryTimestamps("No JSON here")
		Expect(result).To(BeEmpty())
	})

	It("returns empty for invalid JSON in block", func() {
		input := "```injury_timestamps\nnot valid json\n```"
		result := parseInjuryTimestamps(input)
		Expect(result).To(BeEmpty())
	})

	It("merges injury timestamps from multiple segments", func() {
		input := "## Seg 1\n" +
			"```injury_timestamps\n" +
			`[{"start": "0:45", "end": "0:50", "reason": "발목 부상"}]` +
			"\n```\n" +
			"## Seg 2\n" +
			"```injury_timestamps\n" +
			`[{"start": "04:54.000", "end": "04:58.000", "reason": "우측 발목 충격"}]` +
			"\n```"
		result := parseInjuryTimestamps(input)
		Expect(result).To(ContainSubstring("0:45"))
		Expect(result).To(ContainSubstring("04:54.000"))

		var parsed []json.RawMessage
		Expect(json.Unmarshal([]byte(result), &parsed)).To(Succeed())
		Expect(parsed).To(HaveLen(2))
	})

	It("handles XML-style <injury_timestamps> tags", func() {
		input := "<injury_timestamps>\n" +
			`[{"start": "12:55", "end": "12:57", "reason": "착지 충격"}]` +
			"\n</injury_timestamps>"
		result := parseInjuryTimestamps(input)
		Expect(result).To(ContainSubstring("12:55"))
	})
})

var _ = Describe("ParseHighlightSegments", func() {
	It("extracts highlights from a single backtick code block", func() {
		input := "Some text\n" +
			"```highlights\n" +
			`[{"start":"0:05","end":"0:15","type":"best_form","reason":"완벽한 자세"}]` +
			"\n```\nMore text."
		result := ParseHighlightSegments(input)
		var segs []HighlightSegment
		Expect(json.Unmarshal([]byte(result), &segs)).To(Succeed())
		Expect(segs).To(HaveLen(1))
		Expect(segs[0].Type).To(Equal("best_form"))
	})

	It("returns empty for no highlights block", func() {
		result := ParseHighlightSegments("No highlights here")
		Expect(result).To(BeEmpty())
	})

	It("returns empty for invalid JSON in block", func() {
		input := "```highlights\nnot valid json\n```"
		result := ParseHighlightSegments(input)
		Expect(result).To(BeEmpty())
	})

	It("merges highlights from multiple backtick blocks across segments", func() {
		input := "## Seg 1\n" +
			"```highlights\n" +
			`[{"start":"0:45","end":"0:47","type":"best_form","movement":"Triceps Extension","reason":"좋은 자세"}]` +
			"\n```\n" +
			"## Seg 2\n" +
			"```highlights\n" +
			`[{"start":"04:52.000","end":"04:54.000","type":"best_form","movement":"Box Step-up","reason":"안정적 템포"},{"start":"04:54.000","end":"04:58.000","type":"key_moment","movement":"Box Step-up","reason":"우측 다리 핵심 구간"}]` +
			"\n```"
		result := ParseHighlightSegments(input)
		var segs []HighlightSegment
		Expect(json.Unmarshal([]byte(result), &segs)).To(Succeed())
		Expect(segs).To(HaveLen(2))
		Expect(segs[0].Movement).To(Equal("Triceps Extension"))
		Expect(segs[1].Movement).To(Equal("Box Step-up"))
		Expect(segs[1].Observations).To(HaveLen(2))
		Expect(HighlightSegmentHasTag(segs[1], HighlightTagKeyMoment)).To(BeTrue())
	})

	It("handles XML-style <highlights> tags", func() {
		input := "<highlights>\n" +
			`[{"start":"12:46","end":"12:51","type":"best_form","movement":"Toes to Bar","reason":"키핑 리듬"}]` +
			"\n</highlights>"
		result := ParseHighlightSegments(input)
		var segs []HighlightSegment
		Expect(json.Unmarshal([]byte(result), &segs)).To(Succeed())
		Expect(segs).To(HaveLen(1))
		Expect(segs[0].Movement).To(Equal("Toes to Bar"))
	})

	It("merges highlights from mixed backtick and XML-style blocks", func() {
		input := "## Seg 1\n" +
			"```highlights\n" +
			`[{"start":"0:45","end":"0:47","type":"best_form","movement":"Snatch","reason":"좋은 풀"}]` +
			"\n```\n" +
			"## Seg 2\n" +
			"<highlights>\n" +
			`[{"start":"12:46","end":"12:51","type":"key_moment","movement":"Toes to Bar","reason":"연속 수행"}]` +
			"\n</highlights>"
		result := ParseHighlightSegments(input)
		var segs []HighlightSegment
		Expect(json.Unmarshal([]byte(result), &segs)).To(Succeed())
		Expect(segs).To(HaveLen(2))
		Expect(segs[0].Movement).To(Equal("Snatch"))
		Expect(segs[1].Movement).To(Equal("Toes to Bar"))
	})

	It("drops walking, rest, setup, recovery, and unknown highlights", func() {
		input := "```highlights\n" +
			`[{"start":"0:00","end":"0:05","type":"fatigue_point","movement":"Walking","reason":"high bpm"},{"start":"0:05","end":"0:10","type":"fatigue_point","movement":"Rest","reason":"resting"},{"start":"0:10","end":"0:15","type":"key_moment","movement":"Unknown","reason":"unclear"},{"start":"0:15","end":"0:20","type":"best_form","movement":"Pull-up","reason":"visible reps"},{"start":"0:20","end":"0:25","type":"fatigue_point","movement":"Burpee","reason":"heart rate reached 170 bpm"},{"start":"0:25","end":"0:30","type":"fatigue_point","movement":"Burpee","reason":"rep cadence slowed for several reps while heart rate stayed high"}]` +
			"\n```"

		result := ParseHighlightSegments(input)
		var segs []HighlightSegment
		Expect(json.Unmarshal([]byte(result), &segs)).To(Succeed())
		Expect(segs).To(HaveLen(2))
		Expect(segs[0].Movement).To(Equal("Pull-up"))
		Expect(segs[1].Movement).To(Equal("Burpee"))
		Expect(segs[1].Reason).To(ContainSubstring("rep cadence slowed"))
	})

	It("parses the full 13-segment real-world Gemini output", func() {
		// This test uses the exact output format from a real 13-segment workout analysis.
		// Segments use mostly ```highlights blocks but segment 6 uses <highlights> XML tags.
		input := realWorldMultiSegmentOutput
		result := ParseHighlightSegments(input)
		Expect(result).NotTo(BeEmpty())

		var segs []HighlightSegment
		Expect(json.Unmarshal([]byte(result), &segs)).To(Succeed())

		// The legacy flat output is consolidated into parent playback events and
		// capped at one positive, one improvement, and one technique card per movement.
		Expect(segs).To(HaveLen(21))

		// Verify highlights from different segments are represented
		movements := map[string]bool{}
		starts := map[string]bool{}
		movementCounts := map[string]int{}
		for _, seg := range segs {
			movements[seg.Movement] = true
			starts[seg.Start] = true
			movementCounts[normalizeHighlightMovementKey(seg.Movement)]++
			Expect(seg.Version).To(Equal(2))
			Expect(seg.Observations).NotTo(BeEmpty())
			start, startErr := parseTimestampToSeconds(seg.Start)
			end, endErr := parseTimestampToSeconds(seg.End)
			Expect(startErr).NotTo(HaveOccurred())
			Expect(endErr).NotTo(HaveOccurred())
			Expect(end - start).To(BeNumerically(">=", 5))
			Expect(end - start).To(BeNumerically("<=", 20))
		}
		for _, count := range movementCounts {
			Expect(count).To(BeNumerically("<=", 3))
		}
		Expect(starts).NotTo(HaveKey("04:58.000"))
		Expect(starts).NotTo(HaveKey("17:48"))
		Expect(starts).NotTo(HaveKey("21:40"))
		Expect(movements).To(HaveKey("Overhead Triceps Extension"))
		Expect(movements).To(HaveKey("Box Step-up"))
		Expect(movements).To(HaveKey("Dumbbell Snatch"))
		Expect(movements).To(HaveKey("Toes-to-bar (Knee Raise)"))
		Expect(movements).To(HaveKey("Toes to Bar"))
		Expect(movements).To(HaveKey("Pull-up"))
		Expect(movements).To(HaveKey("Box Jump"))
		Expect(movements).To(HaveKey("Burpee"))

		// Verify the XML-tagged segment 6 (Toes to Bar) is included
		var toesToBarCount int
		for _, seg := range segs {
			if seg.Movement == "Toes to Bar" {
				toesToBarCount++
			}
		}
		Expect(toesToBarCount).To(BeNumerically(">", 0))
		Expect(toesToBarCount).To(BeNumerically("<=", 3))
	})

	It("also merges injury timestamps from the same real-world output", func() {
		input := realWorldMultiSegmentOutput
		result := parseInjuryTimestamps(input)
		Expect(result).NotTo(BeEmpty())

		var timestamps []json.RawMessage
		Expect(json.Unmarshal([]byte(result), &timestamps)).To(Succeed())
		// Many segments have injury timestamps; verify we got more than just the first one
		Expect(len(timestamps)).To(BeNumerically(">=", 10))
	})
})

var _ = Describe("NewVideoAnalysisTask", func() {
	It("normalizes workout type to wod, keeps injuries in the payload, and configures a 1-hour timeout", func() {
		Expect(videoAnalysisTaskTimeout).To(Equal(time.Hour))
		Expect(isUnknownSegment(Segment{Type: "Unknown"})).To(BeTrue())
		Expect(isUnknownSegment(Segment{Type: " unknown "})).To(BeTrue())
		Expect(isUnknownSegment(Segment{Type: "Snatch"})).To(BeFalse())

		task, err := NewVideoAnalysisTask(
			"session-1",
			"gs://bucket/video.mp4",
			"REHAB",
			[]string{"Burpee"},
			[]string{"Knee"},
			42,
			false,
			"",
		)
		Expect(err).NotTo(HaveOccurred())

		var payload VideoAnalysisPayload
		Expect(json.Unmarshal(task.Payload(), &payload)).To(Succeed())
		Expect(payload.WorkoutType).To(Equal(WorkoutTypeWOD))
		Expect(payload.Movements).To(Equal([]string{"Burpee"}))
		Expect(payload.Injuries).To(Equal([]string{"Knee"}))
		Expect(payload.ProfileID).To(Equal(uint(42)))
	})
})

const analysisWithHighlights = `
## 분석 결과

훌륭한 운동이었습니다. 코어 안정성이 매우 뛰어났습니다.

` + "```highlights" + `
[{"start":"0:05","end":"0:15","type":"best_form","reason":"완벽한 자세 유지"},{"start":"0:30","end":"0:45","type":"key_moment","reason":"최고 페이스 구간"}]
` + "```" + `

전반적으로 훌륭했습니다.`

var _ = Describe("HandleVideoAnalysisTask", func() {
	const (
		geminiBaseURL = "https://generativelanguage.googleapis.com"
		geminiAPIKey  = "test-api-key"
	)

	var (
		dbOnce           sync.Once
		dbConn           *gorm.DB
		storageTransport *testhelpers.MockTransport
		queueClient      *asynq.Client
		inspector        *asynq.Inspector
		w                *Worker
		profileID        uint
	)

	// setupGeminiTransport creates a real gemini.Client backed by MockTransport
	// and wires it into w. It registers the standard 5-request chain:
	//   upload-start → upload-finalize → poll(ACTIVE) → generateContent → deleteFile
	// Returns the transport so each test can call Verify() and inspect Requests().
	setupGeminiTransport := func(generateContentText string) *testhelpers.MockTransport {
		transport := testhelpers.NewMockTransport()
		realClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:       geminiAPIKey,
			BaseURL:      geminiBaseURL,
			HTTPClient:   &http.Client{Transport: transport},
			PollInterval: time.Millisecond,
			Sleep:        func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())
		w.GeminiClient = realClient

		transport.New(geminiBaseURL).
			Post("/upload/v1beta/files").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).
			Header("X-Goog-Upload-Url", geminiBaseURL+"/upload-session").
			JSON(map[string]any{})

		transport.New(geminiBaseURL).
			Post("/upload-session").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).
			Header("X-Goog-Upload-Status", "final").
			JSON(map[string]any{
				"file": map[string]any{
					"name": "files/mock-file",
					"uri":  geminiBaseURL + "/files/mock-file",
				},
			})

		transport.New(geminiBaseURL).
			Get("/v1beta/files/mock-file").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).
			JSON(map[string]any{"name": "files/mock-file", "state": "ACTIVE"})

		// The generateContent body must reference the file URI returned by the
		// upload chain — a client that drops or mangles it fails here, not in prod.
		transport.New(geminiBaseURL).
			Post("/v1beta/models/"+gemini.ModelCarbon4+":generateContent").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			MatchBodyContains(`"fileUri":"` + geminiBaseURL + `/files/mock-file"`).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"parts": []map[string]any{{"text": generateContentText}},
					},
				}},
			})

		transport.New(geminiBaseURL).
			Delete("/v1beta/files/mock-file").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).
			JSON(map[string]any{})

		transport.New(geminiBaseURL).
			Post("/v1beta/models/"+gemini.ModelHydrogen4+":generateContent").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			SetOptional().
			Reply(http.StatusOK).
			JSON(map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"parts": []map[string]any{{"text": "```movements\n{\"movements\":[{\"movement\":\"burpee\",\"is_main\":true}]}\n```"}},
					},
				}},
			})

		return transport
	}

	BeforeEach(func() {
		dbOnce.Do(func() {
			var err error
			dbConn, err = testhelpers.InitDB()
			Expect(err).NotTo(HaveOccurred())
		})
		testhelpers.CleanupDB(dbConn)

		storageTransport = testhelpers.NewMockTransport()
		storageClient, sErr := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(sErr).NotTo(HaveOccurred())

		queueClient = testhelpers.NewQueueClient()
		inspector = testhelpers.NewQueueInspector()
		testhelpers.FlushRedis()

		logger, _ := zap.NewDevelopment()
		w = &Worker{
			DB:            dbConn,
			StorageClient: storageClient,
			GeminiClient:  nil, // set per-test via setupGeminiTransport
			QueueClient:   queueClient,
			BucketName:    "test-bucket",
			MediaRunner:   media.NewRunner(true, zap.NewNop()),
			logger:        logger,
		}

		p := testhelpers.CreateProfile(dbConn, &db.Profile{})
		profileID = p.ID
	})

	It("rejects a task with no resolvable profile before accessing video services", func() {
		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID: "WOD-20260715-01J00000000000000000000000",
			FilePath:  "gs://test-bucket/videos/0/unowned/video.mp4",
		})

		err := w.HandleVideoAnalysisTask(context.Background(), task)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, asynq.SkipRetry)).To(BeTrue())
		Expect(storageTransport.Requests()).To(BeEmpty())

		var count int64
		Expect(dbConn.Model(&db.AnalysisResult{}).Count(&count).Error).To(Succeed())
		Expect(count).To(BeZero())
	})

	It("rejects a task whose profile does not own the persisted session", func() {
		other := testhelpers.CreateProfile(dbConn, &db.Profile{})
		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID: "WOD-20260715-01J00000000000000000000001",
			ProfileID: profileID,
		})
		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID: "WOD-20260715-01J00000000000000000000001",
			ProfileID: other.ID,
			FilePath:  "gs://test-bucket/videos/mismatch/video.mp4",
		})

		err := w.HandleVideoAnalysisTask(context.Background(), task)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, asynq.SkipRetry)).To(BeTrue())
		Expect(storageTransport.Requests()).To(BeEmpty())
	})

	It("recovers profile_id=0 for a queued task from its persisted session", func() {
		const sessionID = "WOD-20260715-01J00000000000000000000002"
		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:   sessionID,
			ProfileID:   profileID,
			WorkoutType: WorkoutTypeAccessory,
		})
		testhelpers.MockGCSDownload(storageTransport, "gs://test-bucket/videos/0/"+sessionID+"/video.mp4")
		setupGeminiTransport(analysisWithHighlights)

		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID: sessionID,
			ProfileID: 0,
			FilePath:  "gs://test-bucket/videos/0/" + sessionID + "/video.mp4",
		})
		Expect(w.HandleVideoAnalysisTask(context.Background(), task)).To(Succeed())

		var result db.AnalysisResult
		Expect(dbConn.Where("session_id = ?", sessionID).First(&result).Error).To(Succeed())
		Expect(result.ProfileID).To(Equal(profileID))
	})

	It("persists a COMPLETED AnalysisResult with parsed highlight segments", func() {
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: "sess-happy-001", ProfileID: profileID, WorkoutType: WorkoutTypeAccessory})
		testhelpers.MockGCSDownload(storageTransport, "gs://test-bucket/videos/sess-happy-001/chunk_001.mp4")
		transport := setupGeminiTransport(analysisWithHighlights)

		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID:   "sess-happy-001",
			ProfileID:   profileID,
			FilePath:    "gs://test-bucket/videos/sess-happy-001/chunk_001.mp4",
			WorkoutType: WorkoutTypeAccessory,
			Movements:   []string{"Burpee", "Pull-up"},
		})
		Expect(w.HandleVideoAnalysisTask(context.Background(), task)).To(Succeed())

		Expect(transport.Verify()).To(Succeed())

		// Wire-level body check: the analyze request must carry the prompt built
		// for this payload's movements. Unmatched extra requests already fail in
		// RoundTrip, so no exact request-count assertion is needed.
		var genBody string
		for _, r := range transport.Requests() {
			if strings.Contains(r.URL, gemini.ModelCarbon4+":generateContent") {
				genBody = string(r.Body)
			}
		}
		Expect(genBody).To(ContainSubstring("운동 후보 힌트"))
		Expect(genBody).To(ContainSubstring("Burpee, Pull-up"))

		var result db.AnalysisResult
		Expect(dbConn.Where("session_id = ?", "sess-happy-001").First(&result).Error).
			NotTo(HaveOccurred())

		Expect(result.Status).To(Equal("COMPLETED"))
		Expect(result.AnalysisType).To(Equal(db.AnalysisTypeWOD))
		Expect(result.Output).To(ContainSubstring("훌륭한 운동이었습니다"))

		var segs []HighlightSegment
		Expect(json.Unmarshal([]byte(result.HighlightSegments), &segs)).To(Succeed())
		Expect(segs).To(HaveLen(2))
		Expect(segs[0].Type).To(Equal("best_form"))
		Expect(segs[1].Type).To(Equal("key_moment"))
	})

	It("sets ProfileID on the result when ProfileID > 0", func() {
		user := testhelpers.CreateUser(dbConn, &db.User{
			Username:     "test-username",
			PasswordHash: "test-password",
		})

		profile := testhelpers.CreateProfile(dbConn, &db.Profile{
			UserID:    user.ID,
			BirthYear: ptr(1990), BirthMonth: ptr(6), BirthDay: ptr(15),
			Gender: ptr("male"), HeightCm: ptr(175), WeightKg: ptr(75.0),
		})
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: "sess-profile-001", ProfileID: profile.ID, WorkoutType: WorkoutTypeAccessory})

		testhelpers.MockGCSDownload(storageTransport, "gs://test-bucket/videos/sess-profile-001/chunk_001.mp4")
		transport := setupGeminiTransport(analysisWithHighlights)

		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID:   "sess-profile-001",
			FilePath:    "gs://test-bucket/videos/sess-profile-001/chunk_001.mp4",
			ProfileID:   profile.ID,
			WorkoutType: WorkoutTypeAccessory,
		})

		Expect(w.HandleVideoAnalysisTask(context.Background(), task)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())

		var result db.AnalysisResult
		Expect(dbConn.Where("session_id = ?", "sess-profile-001").First(&result).Error).
			NotTo(HaveOccurred())
		Expect(result.ProfileID).To(Equal(profile.ID))
	})

	It("enqueues an injury:analysis follow-up task with parsed focus timestamps", func() {
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: "sess-injury-001", ProfileID: profileID, WorkoutType: WorkoutTypeAccessory})
		analysisWithInjury := analysisWithHighlights + "\n```injury_timestamps\n" +
			`[{"start":"0:32","end":"0:45","reason":"무릎 내전 관찰"}]` + "\n```"

		testhelpers.MockGCSDownload(storageTransport, "gs://test-bucket/videos/sess-injury-001/chunk_001.mp4")
		transport := setupGeminiTransport(analysisWithInjury)

		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID:   "sess-injury-001",
			FilePath:    "gs://test-bucket/videos/sess-injury-001/chunk_001.mp4",
			ProfileID:   profileID,
			Injuries:    []string{"Knee"},
			WorkoutType: WorkoutTypeAccessory,
		})

		Expect(w.HandleVideoAnalysisTask(context.Background(), task)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())

		// Give asynq a moment to flush to Redis, then inspect.
		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(3))
		var injuryTask *asynq.TaskInfo
		var taskTypes []string
		for _, info := range pending {
			taskTypes = append(taskTypes, info.Type)
			if info.Type == TypeInjuryAnalysis {
				injuryTask = info
			}
		}
		Expect(taskTypes).To(ConsistOf(TypeInjuryAnalysis, TypeGenerateHardSub, TypeAnalysisEnrichment))
		Expect(injuryTask).NotTo(BeNil())

		var injPayload InjuryAnalysisPayload
		Expect(json.Unmarshal(injuryTask.Payload, &injPayload)).To(Succeed())
		Expect(injPayload.SessionID).To(Equal("sess-injury-001"))
		Expect(injPayload.Injuries).To(Equal([]string{"Knee"}))
		Expect(injPayload.FocusTimestamps).To(ContainSubstring("0:32"))
	})

	It("does NOT enqueue an injury task when there are no injuries", func() {
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: "sess-no-injury-001", ProfileID: profileID, WorkoutType: WorkoutTypeAccessory})
		testhelpers.MockGCSDownload(storageTransport, "gs://test-bucket/videos/sess-no-injury-001/chunk_001.mp4")
		transport := setupGeminiTransport(analysisWithHighlights)

		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID:   "sess-no-injury-001",
			FilePath:    "gs://test-bucket/videos/sess-no-injury-001/chunk_001.mp4",
			ProfileID:   profileID,
			WorkoutType: WorkoutTypeAccessory,
		})

		Expect(w.HandleVideoAnalysisTask(context.Background(), task)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())

		// Hardsub is enqueued, but no injury follow-up is created.
		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(2))
		Expect([]string{pending[0].Type, pending[1].Type}).To(ConsistOf(TypeGenerateHardSub, TypeAnalysisEnrichment))
	})

	It("returns an error and saves no record when Gemini returns empty analysis", func() {
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: "sess-empty-001", ProfileID: profileID, WorkoutType: WorkoutTypeAccessory})
		testhelpers.MockGCSDownload(storageTransport, "gs://test-bucket/videos/sess-empty-001/chunk.mp4")

		transport := testhelpers.NewMockTransport()
		realClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:       geminiAPIKey,
			BaseURL:      geminiBaseURL,
			HTTPClient:   &http.Client{Transport: transport},
			PollInterval: time.Millisecond,
			Sleep:        func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())
		w.GeminiClient = realClient

		// Upload succeeds...
		transport.New(geminiBaseURL).
			Post("/upload/v1beta/files").
			Reply(http.StatusOK).
			Header("X-Goog-Upload-Url", geminiBaseURL+"/upload-session").
			JSON(map[string]any{})

		transport.New(geminiBaseURL).
			Post("/upload-session").
			Reply(http.StatusOK).
			Header("X-Goog-Upload-Status", "final").
			JSON(map[string]any{
				"file": map[string]any{
					"name": "files/mock-file",
					"uri":  geminiBaseURL + "/files/mock-file",
				},
			})

		transport.New(geminiBaseURL).
			Get("/v1beta/files/mock-file").
			Reply(http.StatusOK).
			JSON(map[string]any{"name": "files/mock-file", "state": "ACTIVE"})

		// ...but generateContent returns no candidates
		transport.New(geminiBaseURL).
			Post("/v1beta/models/" + gemini.ModelCarbon4 + ":generateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{"candidates": []map[string]any{}})

		// Since geminiFile IS set, the defer deleteFile runs.
		transport.New(geminiBaseURL).
			Delete("/v1beta/files/mock-file").
			Reply(http.StatusOK).
			JSON(map[string]any{})

		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID:   "sess-empty-001",
			FilePath:    "gs://test-bucket/videos/sess-empty-001/chunk.mp4",
			ProfileID:   profileID,
			WorkoutType: WorkoutTypeAccessory,
		})

		err = w.HandleVideoAnalysisTask(context.Background(), task)
		Expect(err).To(HaveOccurred())
		Expect(transport.Verify()).To(Succeed())

		var count int64
		dbConn.Model(&db.AnalysisResult{}).Where("session_id = ?", "sess-empty-001").Count(&count)
		Expect(count).To(BeZero())
	})
	It("preserves independent legacy observations when the separate final assessment fails validation", func() {
		if !hasFfmpeg() {
			Skip("ffmpeg not found in PATH")
		}
		const sessionID = "COOLDOWN-20261013-01JLEGACYPROGRESSTEST00000"
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profileID, WorkoutType: WorkoutTypeCooldown})
		videoBytes, err := os.ReadFile(createTinyMP4(GinkgoT()))
		Expect(err).NotTo(HaveOccurred())
		source := "gs://test-bucket/videos/" + sessionID + "/video.mp4"
		testhelpers.MockGCSDownloadWithBody(storageTransport, source, videoBytes)
		observations := "현재 영상의 동작 관찰\n```workout_observations\n" + `{"intervals":[{"start_secs":0,"end_secs":1,"activity":"exercise","movement":"Air Squat","target_confirmed":true,"rep_events":[{"movement":"Air Squat","unit":"reps","start_secs":0.1,"end_secs":0.3,"complete":true,"evidence":"visible complete squat"}],"form_observations":[{"start_secs":0.1,"end_secs":0.3,"evidence":"controlled initial squat"},{"start_secs":0.7,"end_secs":0.9,"evidence":"controlled later squat"}],"rom_observations":[],"pace_observations":[]}],"unassessed":[]}` + "\n```"
		transport := setupGeminiTransport(observations)
		for _, expectation := range transport.Expectations {
			if expectation.Optional {
				expectation.MatchBodyContains("분석 대상 WOD")
			}
		}
		transport.New(geminiBaseURL).Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").MatchBodyContains("workout_progress").Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": `{"form":"invalid score"}`}}}}}})
		task := makeVideoAnalysisTask(VideoAnalysisPayload{SessionID: sessionID, ProfileID: profileID, FilePath: source, WorkoutType: WorkoutTypeCooldown})
		Expect(w.HandleVideoAnalysisTask(context.Background(), task)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		var result db.AnalysisResult
		Expect(dbConn.Where("session_id = ? AND profile_id = ?", sessionID, profileID).First(&result).Error).To(Succeed())
		Expect(result.Status).To(Equal("COMPLETED"))
		Expect(result.SessionScore).To(Equal("{}"))
		progress, err := workoutprogress.Decode(result.WorkoutProgress)
		Expect(err).NotTo(HaveOccurred())
		Expect(progress.Intervals).To(HaveLen(1))
		Expect(progress.Intervals[0].RepEvents).To(HaveLen(1))
		Expect(progress.Intervals[0].FormObservations).To(HaveLen(2))
		Expect(progress.MediaSourceID).To(HavePrefix("media-sha256:"))
		for _, request := range transport.Requests() {
			if strings.Contains(request.URL, gemini.ModelCarbon4+":generateContent") {
				Expect(string(request.Body)).To(ContainSubstring("workout_observations"))
				Expect(string(request.Body)).NotTo(ContainSubstring("개인 종목 혼동 참고"))
				Expect(string(request.Body)).NotTo(ContainSubstring("세션 전체 구조화 피로 근거"))
				Expect(string(request.Body)).NotTo(ContainSubstring("```score"))
			}
		}
	})

	It("skips retry and returns SkipRetry when file path is not a GCS URI", func() {
		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID: "sess-baduri-001",
			FilePath:  "/local/path/video.mp4",
		})

		err := w.HandleVideoAnalysisTask(context.Background(), task)
		Expect(err).To(MatchError(ContainSubstring("invalid file path")))
	})

	It("rejects legacy analysis videos longer than 90 minutes before calling Gemini while ensuring merged.mp4 playback", func() {
		if !hasFfmpeg() {
			Skip("ffmpeg not found in PATH")
		}
		Expect(maxAnalysisVideoDuration).To(Equal(90 * time.Minute))

		const sessionID = "COOLDOWN-20261029-01JLEGACYOVERLONG000000000"
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profileID, WorkoutType: WorkoutTypeCooldown})

		overlongBytes := createDurationMP4Bytes(GinkgoT(), 5460) // 91 minutes (> 90m)
		source := fmt.Sprintf("gs://test-bucket/videos/%d/%s/upload.mp4", profileID, sessionID)
		mergedObject := fmt.Sprintf("videos/%d/%s/merged.mp4", profileID, sessionID)

		testhelpers.MockGCSDownloadWithBody(storageTransport, source, overlongBytes)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", mergedObject, []string{})
		testhelpers.MockGCSUpload(storageTransport, "test-bucket", "merged")

		geminiTransport := testhelpers.NewMockTransport()
		realClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     geminiAPIKey,
			BaseURL:    geminiBaseURL,
			HTTPClient: &http.Client{Transport: geminiTransport},
		})
		Expect(err).NotTo(HaveOccurred())
		w.GeminiClient = realClient

		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID:   sessionID,
			ProfileID:   profileID,
			FilePath:    source,
			WorkoutType: WorkoutTypeCooldown,
		})

		err = w.HandleVideoAnalysisTask(context.Background(), task)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, asynq.SkipRetry)).To(BeTrue())
		Expect(geminiTransport.Requests()).To(BeEmpty(), "overlong legacy video must not invoke Gemini")
		Expect(storageTransport.Verify()).To(Succeed())

		var result db.AnalysisResult
		Expect(dbConn.Where("session_id = ? AND profile_id = ?", sessionID, profileID).First(&result).Error).To(Succeed())
		Expect(result.Status).To(Equal("FAILED"))
		Expect(result.Output).To(Equal(videoTooLongUserMessage))
		Expect([]string(result.AvailableVideos)).To(Equal([]string{"merged"}))
	})
})

var _ = Describe("HandleVideoAnalysisTask (UseCache / TwoPass)", func() {
	var (
		geminiBaseURL    = "https://generativelanguage.googleapis.com"
		geminiAPIKey     = "test-api-key"
		dbOnce           sync.Once
		dbConn           *gorm.DB
		storageTransport *testhelpers.MockTransport
		queueClient      *asynq.Client
		inspector        *asynq.Inspector
		w                *Worker
		profileID        uint
	)

	// Real upload/poll, bounded exercise observers, recorded between-set rest,
	// then a separate text-only final assessment. Successful files are retained.
	setupTwoPassTransportWithSegmentModel := func(segmentAnalysis string, hasInjuries bool, segmentModel string, newWOD ...bool) *testhelpers.MockTransport {
		if segmentModel == "" {
			segmentModel = gemini.ModelCarbon4
		}
		transport := testhelpers.NewMockTransport()
		realClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:       geminiAPIKey,
			BaseURL:      geminiBaseURL,
			HTTPClient:   &http.Client{Transport: transport},
			PollInterval: time.Millisecond,
			Sleep:        func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())
		w.GeminiClient = realClient

		transport.New(geminiBaseURL).
			Post("/upload/v1beta/files").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).
			Header("X-Goog-Upload-Url", geminiBaseURL+"/upload-session").
			JSON(map[string]any{})

		transport.New(geminiBaseURL).
			Post("/upload-session").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).
			Header("X-Goog-Upload-Status", "final").
			JSON(map[string]any{
				"file": map[string]any{
					"name": "files/mock-two-pass",
					"uri":  geminiBaseURL + "/files/mock-two-pass",
				},
			})

		transport.New(geminiBaseURL).
			Get("/v1beta/files/mock-two-pass").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name":          "files/mock-two-pass",
				"state":         "ACTIVE",
				"videoMetadata": map[string]string{"videoDuration": "90s"},
			})
		observationBlock := func(name string, start, end float64, rest bool) string {
			in := workoutObservationInterval{Interval: workoutprogress.Interval{Start: start, End: end, Activity: "exercise", Movement: name, RepEvents: []activity.Observation{{Movement: name, Unit: "reps", Start: start + 1, End: start + 2, Complete: true, Evidence: "visible complete repetition"}}, FormObservations: []workoutprogress.Observation{{Start: start + 1, End: start + 2, Evidence: "controlled early position"}, {Start: end - 3, End: end - 1, Evidence: "controlled late position"}}, ROMObservations: []workoutprogress.Observation{}, PaceObservations: []workoutprogress.Observation{}}, TargetConfirmed: true}
			if rest {
				in.Activity, in.Movement, in.RepEvents = "rest", "", []activity.Observation{}
				in.FormObservations = []workoutprogress.Observation{{Start: start, End: end, Evidence: "target standing with equipment released throughout this recorded window"}}
			}
			raw, err := json.Marshal(map[string]any{"intervals": []workoutObservationInterval{in}, "unassessed": []workoutprogress.Gap{}})
			Expect(err).NotTo(HaveOccurred())
			return "\n```workout_observations\n" + string(raw) + "\n```"
		}
		wodEvidenceBlock := func(name string, start, end float64) string {
			if len(newWOD) == 0 || !newWOD[0] {
				return ""
			}
			raw, err := json.Marshal(wodSegmentEvidence{TargetConfirmed: true, Movement: name, StartSecs: start, EndSecs: end, Form: []string{"controlled positions throughout visible exercise"}, Pace: []string{"early visible cycle", "late visible cycle"}})
			Expect(err).NotTo(HaveOccurred())
			return "\n```wod_evidence\n" + string(raw) + "\n```"
		}
		if len(newWOD) > 0 && newWOD[0] {
			transport.New(geminiBaseURL).Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").MatchBodyContains("Locate the earliest actual WOD exercise onset").Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": `{"seconds":0,"target_confirmed":true,"preceding_activity":"rest_setup","evidence":"target begins the first visible exercise at video time zero"}`}}}}}})
		}

		// Segment 1 (Snatch) analysis — 45..50s walking gap is bisected at 47.5s for rest-boundary spillover context.
		transport.New(geminiBaseURL).
			Post("/v1beta/models/"+segmentModel+":generateContent").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			MatchBodyContains(`"startOffset":"0s"`).MatchBodyContains(`"endOffset":"47.500s"`).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"parts": []map[string]any{{"text": segmentAnalysis + observationBlock("Power Snatch", 0, 45, false) + wodEvidenceBlock("Power Snatch", 0, 45)}},
					},
				}},
			})

		// Segment 2 (Pull-up) analysis — leading rest-boundary spillover starts at 47.5s.
		transport.New(geminiBaseURL).
			Post("/v1beta/models/"+segmentModel+":generateContent").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			MatchBodyContains(`"startOffset":"47.500s"`).MatchBodyContains(`"endOffset":"90s"`).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"parts": []map[string]any{{"text": "현재 Pull-up 구간을 독립적으로 관찰했습니다." + observationBlock("Pull-up", 50, 90, false) + wodEvidenceBlock("Pull-up", 50, 90)}},
					},
				}},
			})
		transport.New(geminiBaseURL).Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").MatchBodyContains("workout_progress").MatchBodyContains("controlled early position").MatchBodyContains("controlled late position").Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": `{"overall":100,"form":80,"intensity":80,"consistency":80,"movements":{"Power Snatch":{"form":80,"intensity":80},"Pull-up":{"form":80,"intensity":80}},"summary":"모든 관찰 구간의 진행 평가입니다."}`}}}}}})

		return transport
	}

	setupTwoPassTransport := func(segmentAnalysis string, hasInjuries bool, newWOD ...bool) *testhelpers.MockTransport {
		return setupTwoPassTransportWithSegmentModel(segmentAnalysis, hasInjuries, gemini.ModelCarbon4, newWOD...)
	}

	seedChunks := func(sessionID string, profileID uint) {
		start0 := 0.0
		end0 := 45.0
		start1 := 50.0
		end1 := 90.0
		mediaStart0 := 0.0
		mediaEnd0 := 45.0
		mediaStart1 := 50.0
		mediaEnd1 := 90.0
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       sessionID,
			ProfileID:       profileID,
			FilePath:        "gs://test-bucket/videos/" + sessionID + "/chunk_0.mp4",
			Status:          "COMPLETED",
			ExerciseType:    "Snatch",
			Output:          "좋은 스내치 자세입니다",
			ObservedSignals: `{"movement":"Snatch","activity_state":"exercise","fatigue_visually_established":true,"fatigue_evidence_types":["rep_slowdown"],"fatigue_evidence":["반복 속도가 지속적으로 감소함"]}`,
			StartSecs:       &start0,
			EndSecs:         &end0,
			MediaStartSecs:  &mediaStart0,
			MediaEndSecs:    &mediaEnd0,
		})
		// Walking is classified non-exercise for WOD and recovery sessions alike.
		// Two consecutive non-exercise chunks are real rest; a single one between
		// exercise chunks would be bridged into one continuous bout.
		restStart, restMid, restEnd := 45.0, 47.5, 50.0
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       sessionID,
			ProfileID:       profileID,
			FilePath:        "gs://test-bucket/videos/" + sessionID + "/chunk_walk_0.mp4",
			Status:          "COMPLETED",
			ExerciseType:    "Walking",
			Output:          "다음 기구로 걸어갑니다",
			ObservedSignals: `{"movement":"Walking","activity_state":"walking","fatigue_visually_established":false}`,
			StartSecs:       &restStart,
			EndSecs:         &restMid,
			MediaStartSecs:  &restStart,
			MediaEndSecs:    &restMid,
		})
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       sessionID,
			ProfileID:       profileID,
			FilePath:        "gs://test-bucket/videos/" + sessionID + "/chunk_walk.mp4",
			Status:          "COMPLETED",
			ExerciseType:    "Walking",
			Output:          "다음 기구로 걸어갑니다",
			ObservedSignals: `{"movement":"Walking","activity_state":"walking","fatigue_visually_established":false}`,
			StartSecs:       &restMid,
			EndSecs:         &restEnd,
			MediaStartSecs:  &restMid,
			MediaEndSecs:    &restEnd,
		})
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       sessionID,
			ProfileID:       profileID,
			FilePath:        "gs://test-bucket/videos/" + sessionID + "/chunk_1.mp4",
			Status:          "COMPLETED",
			ExerciseType:    "Pull-up",
			Output:          "풀업 킵핑 동작이 안정적입니다",
			ObservedSignals: `{"movement":"Pull-up","activity_state":"exercise","fatigue_visually_established":false,"fatigue_evidence_types":[],"fatigue_evidence":[]}`,
			StartSecs:       &start1,
			EndSecs:         &end1,
			MediaStartSecs:  &mediaStart1,
			MediaEndSecs:    &mediaEnd1,
		})
	}

	BeforeEach(func() {
		dbOnce.Do(func() {
			var err error
			dbConn, err = testhelpers.InitDB()
			Expect(err).NotTo(HaveOccurred())
		})
		testhelpers.CleanupDB(dbConn)

		queueClient = testhelpers.NewQueueClient()
		inspector = testhelpers.NewQueueInspector()
		testhelpers.FlushRedis()

		storageTransport = testhelpers.NewMockTransport()
		storageClient, sErr := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(sErr).NotTo(HaveOccurred())

		w = &Worker{
			DB:            dbConn,
			StorageClient: storageClient,
			GeminiClient:  nil,
			QueueClient:   queueClient,
			BucketName:    "test-bucket",
			UseCache:      true,
			MediaRunner:   media.NewRunner(true, zap.NewNop()),
			logger:        zap.NewNop(),
		}

		p := testhelpers.CreateProfile(dbConn, &db.Profile{})
		profileID = p.ID
	})

	It("builds deep-analysis segments only from verified media offsets", func() {
		captureStart := 900.0
		captureEnd := 910.0
		mediaStart := 12.25
		mediaEnd := 22.75
		Expect(dbConn.Create(&db.ChunkAnalysisResult{
			SessionID:         "sess-media-timeline-001",
			ProfileID:         profileID,
			Status:            "COMPLETED",
			ExerciseType:      "Unknown",
			Output:            "movement requires deeper revalidation",
			ObservedSignals:   `{"movement":"Unknown","activity_state":"unknown"}`,
			StartSecs:         &captureStart,
			EndSecs:           &captureEnd,
			MediaStartSecs:    &mediaStart,
			MediaEndSecs:      &mediaEnd,
			WorkoutConfidence: 0.5,
		}).Error).NotTo(HaveOccurred())

		missingMediaStart := 1000.0
		missingMediaEnd := 1010.0
		Expect(dbConn.Create(&db.ChunkAnalysisResult{
			SessionID:       "sess-media-timeline-001",
			ProfileID:       profileID,
			Status:          "COMPLETED",
			ExerciseType:    "Snatch",
			ObservedSignals: `{}`,
			StartSecs:       &missingMediaStart,
			EndSecs:         &missingMediaEnd,
		}).Error).NotTo(HaveOccurred())

		walkingStart := 22.75
		walkingEnd := 30.0
		Expect(dbConn.Create(&db.ChunkAnalysisResult{
			SessionID:       "sess-media-timeline-001",
			ProfileID:       profileID,
			Status:          "COMPLETED",
			ExerciseType:    "Walking",
			ObservedSignals: `{"movement":"Walking","activity_state":"walking"}`,
			MediaStartSecs:  &walkingStart,
			MediaEndSecs:    &walkingEnd,
		}).Error).NotTo(HaveOccurred())

		segments, _ := w.buildChunkSegments("sess-media-timeline-001", WorkoutTypeWOD)
		Expect(segments).To(Equal([]Segment{{
			Start:              "0:12.25",
			End:                "0:22.75",
			Type:               "Unknown",
			Description:        "movement requires deeper revalidation",
			hasUnknownMovement: true,
		}}))
	})

	It("persists COMPLETED result using chunk-based segments (no injuries)", func() {
		w.UseCache = false // WOD still requires the independent two-pass observer.
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: "sess-twopass-001", ProfileID: profileID, WorkoutType: WorkoutTypeWOD, WODEvaluationVersion: 0})
		seedChunks("sess-twopass-001", profileID)
		testhelpers.MockGCSDownload(storageTransport, "gs://test-bucket/videos/sess-twopass-001/merged.mp4")
		merged := fmt.Sprintf("videos/%d/sess-twopass-001/merged.mp4", profileID)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", merged, []string{merged})
		transport := setupTwoPassTransport(analysisWithHighlights, false)

		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID:   "sess-twopass-001",
			ProfileID:   profileID,
			FilePath:    "gs://test-bucket/videos/sess-twopass-001/merged.mp4",
			WorkoutType: WorkoutTypeWOD,
			Movements:   []string{"Snatch"},
		})
		Expect(w.HandleVideoAnalysisTask(context.Background(), task)).To(Succeed())

		Expect(transport.Verify()).To(Succeed())

		var result db.AnalysisResult
		Expect(dbConn.Where("session_id = ?", "sess-twopass-001").First(&result).Error).
			NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("COMPLETED"))
		Expect(result.Output).To(ContainSubstring("훌륭한 운동이었습니다"))
		seg1Idx := strings.Index(result.Output, "## 세그먼트 1: Snatch (0:00 ~ 0:45)")
		seg2Idx := strings.Index(result.Output, "## 세그먼트 2: Pull-up (0:50 ~ 1:30)")
		Expect(seg1Idx).To(BeNumerically(">=", 0))
		Expect(seg2Idx).To(BeNumerically(">", seg1Idx))
		Expect(result.SessionScore).To(MatchJSON(`{"overall":80,"form":80,"intensity":80,"consistency":80,"movements":{"Power Snatch":{"form":80,"intensity":80},"Pull-up":{"form":80,"intensity":80}},"summary":"모든 관찰 구간의 진행 평가입니다."}`))
		progress, err := workoutprogress.Decode(result.WorkoutProgress)
		Expect(err).NotTo(HaveOccurred())
		Expect(progress.Intervals).To(HaveLen(2))
		Expect(progress.Unassessed).To(Equal([]workoutprogress.Gap{{Start: 45, End: 50, Clock: "media", Reason: skippedNonExerciseReason}}))
		for _, request := range transport.Requests() {
			Expect(request.Method).NotTo(Equal(http.MethodDelete))
			if strings.Contains(request.URL, gemini.ModelCarbon4+":generateContent") {
				Expect(string(request.Body)).NotTo(ContainSubstring("모든 수신 청크 집계"))
				Expect(string(request.Body)).NotTo(ContainSubstring("```score"))
				Expect(string(request.Body)).To(ContainSubstring("workout_observations"))
			} else if strings.Contains(request.URL, gemini.ModelHydrogen4+":generateContent") {
				body := string(request.Body)
				Expect(body).To(ContainSubstring("workout_progress"))
				Expect(body).NotTo(ContainSubstring("fileUri"))
			}
		}

		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		// Hardsub and text summary are enqueued; no injury task.
		Expect(pending).To(HaveLen(2))
		Expect([]string{pending[0].Type, pending[1].Type}).To(ConsistOf(TypeGenerateHardSub, TypeAnalysisEnrichment))
	})

	It("enqueues injury task with file URI and does NOT delete file", func() {
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: "sess-twopass-inj-001", ProfileID: profileID, WorkoutType: WorkoutTypeWOD, WODEvaluationVersion: 0})
		seedChunks("sess-twopass-inj-001", profileID)
		analysisWithInjury := analysisWithHighlights + "\n```injury_timestamps\n" +
			`[{"start":"0:32","end":"0:45","reason":"무릎 내전 관찰"}]` + "\n```"

		testhelpers.MockGCSDownload(storageTransport, "gs://test-bucket/videos/sess-twopass-inj-001/merged.mp4")
		merged := fmt.Sprintf("videos/%d/sess-twopass-inj-001/merged.mp4", profileID)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", merged, []string{merged})
		transport := setupTwoPassTransport(analysisWithInjury, true)

		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID: "sess-twopass-inj-001",
			FilePath:  "gs://test-bucket/videos/sess-twopass-inj-001/merged.mp4",
			ProfileID: profileID,
			Injuries:  []string{"Knee"},
		})

		Expect(w.HandleVideoAnalysisTask(context.Background(), task)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		for _, request := range transport.Requests() {
			Expect(request.Method).NotTo(Equal(http.MethodDelete))
		}

		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(3))
		var injuryTask *asynq.TaskInfo
		var taskTypes []string
		for _, info := range pending {
			taskTypes = append(taskTypes, info.Type)
			if info.Type == TypeInjuryAnalysis {
				injuryTask = info
			}
		}
		Expect(taskTypes).To(ConsistOf(TypeInjuryAnalysis, TypeGenerateHardSub, TypeAnalysisEnrichment))
		Expect(injuryTask).NotTo(BeNil())

		var injPayload InjuryAnalysisPayload
		Expect(json.Unmarshal(injuryTask.Payload, &injPayload)).To(Succeed())
		Expect(injPayload.GeminiFileURI).To(ContainSubstring("/files/mock-two-pass"))
		Expect(injPayload.GeminiFileName).To(Equal("files/mock-two-pass"))
		Expect(injPayload.FocusTimestamps).To(ContainSubstring("0:32"))
	})
	It("routes warmup through independent observations without cache and scores only in text final assessment", func() {
		const sessionID = "WARMUP-20261013-01JFORCEDOBSERVATIONTEST00"
		w.UseCache = false
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profileID, WorkoutType: WorkoutTypeWarmup})
		seedChunks(sessionID, profileID)
		source := "gs://test-bucket/videos/" + sessionID + "/merged.mp4"
		testhelpers.MockGCSDownload(storageTransport, source)
		merged := fmt.Sprintf("videos/%d/%s/merged.mp4", profileID, sessionID)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", merged, []string{merged})
		transport := setupTwoPassTransportWithSegmentModel(analysisWithHighlights, false, gemini.ModelHydrogen4)
		Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoAnalysisTask(VideoAnalysisPayload{SessionID: sessionID, ProfileID: profileID, FilePath: source, WorkoutType: WorkoutTypeWarmup}))).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		var result db.AnalysisResult
		Expect(dbConn.Where("session_id = ? AND profile_id = ?", sessionID, profileID).First(&result).Error).To(Succeed())
		Expect(result.SessionScore).To(MatchJSON(`{"overall":80,"form":80,"intensity":0,"consistency":80,"movements":{"Power Snatch":{"form":80},"Pull-up":{"form":80}},"summary":"모든 관찰 구간의 진행 평가입니다."}`))
		progress, err := workoutprogress.Decode(result.WorkoutProgress)
		Expect(err).NotTo(HaveOccurred())
		Expect(progress.Intervals).To(HaveLen(2))
		for _, request := range transport.Requests() {
			if strings.Contains(request.URL, gemini.ModelHydrogen4+":generateContent") && strings.Contains(string(request.Body), `"videoMetadata"`) {
				Expect(string(request.Body)).NotTo(ContainSubstring("```score"))
				Expect(string(request.Body)).NotTo(ContainSubstring("모든 수신 청크 집계"))
			}
		}
	})
	It("keeps version-one WOD onset and complete coverage across skipped non-exercise gaps in the production final assessment", func() {
		const sessionID = "WOD-20261013-01JV1PROGRESSONSETTEST00000"
		w.UseCache = false
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profileID, WorkoutType: WorkoutTypeWOD, WODEvaluationVersion: 1})
		seedChunks(sessionID, profileID)
		source := "gs://test-bucket/videos/" + sessionID + "/merged.mp4"
		testhelpers.MockGCSDownload(storageTransport, source)
		merged := fmt.Sprintf("videos/%d/%s/merged.mp4", profileID, sessionID)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", merged, []string{merged})
		transport := setupTwoPassTransport(analysisWithHighlights, false, true)
		Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoAnalysisTask(VideoAnalysisPayload{SessionID: sessionID, ProfileID: profileID, FilePath: source, WorkoutType: WorkoutTypeWOD}))).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		var result db.AnalysisResult
		Expect(dbConn.Where("session_id = ? AND profile_id = ?", sessionID, profileID).First(&result).Error).To(Succeed())
		var score struct {
			Version        int    `json:"evaluation_version"`
			Form           *int   `json:"form"`
			Intensity      *int   `json:"intensity"`
			Consistency    *int   `json:"consistency"`
			EvidenceStatus string `json:"evidence_status"`
			WODStart       struct {
				Status  string   `json:"status"`
				Seconds *float64 `json:"seconds"`
				End     *float64 `json:"end_seconds"`
			} `json:"wod_start"`
		}
		Expect(json.Unmarshal([]byte(result.SessionScore), &score)).To(Succeed())
		Expect(score.Version).To(Equal(1))
		Expect(score.EvidenceStatus).To(Equal("complete"))
		Expect(score.WODStart.Status).To(Equal("confirmed"))
		Expect(score.WODStart.Seconds).NotTo(BeNil())
		Expect(score.WODStart.End).NotTo(BeNil())
		Expect(*score.WODStart.Seconds).To(Equal(0.0))
		Expect(*score.WODStart.End).To(Equal(90.0))
		Expect(score.Form).NotTo(BeNil())
		Expect(score.Intensity).NotTo(BeNil())
		Expect(*score.Form).To(Equal(80))
		Expect(*score.Intensity).To(Equal(80))
		Expect(score.Consistency).NotTo(BeNil())
		Expect(*score.Consistency).To(Equal(80))
		progress, err := workoutprogress.Decode(result.WorkoutProgress)
		Expect(err).NotTo(HaveOccurred())
		Expect(progress.Intervals).To(HaveLen(2))
		Expect(progress.Unassessed).To(Equal([]workoutprogress.Gap{{Start: 45, End: 50, Clock: "media", Reason: skippedNonExerciseReason}}))
	})

	It("rejects videos longer than 90 minutes before FFmpeg re-encode or Gemini upload while preserving merged.mp4 playback", func() {
		if !hasFfmpeg() {
			Skip("ffmpeg not found in PATH")
		}
		Expect(maxAnalysisVideoDuration).To(Equal(90 * time.Minute))

		const sessionID = "WOD-20261029-01JTWOPASSOVERLONG00000000"
		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:   sessionID,
			ProfileID:   profileID,
			WorkoutType: WorkoutTypeWOD,
		})

		overlongBytes := createDurationMP4Bytes(GinkgoT(), 5460) // 91 minutes (> 90m)
		source := fmt.Sprintf("gs://test-bucket/videos/%d/%s/upload.mp4", profileID, sessionID)
		mergedObject := fmt.Sprintf("videos/%d/%s/merged.mp4", profileID, sessionID)

		testhelpers.MockGCSDownloadWithBody(storageTransport, source, overlongBytes)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", mergedObject, []string{})
		testhelpers.MockGCSUpload(storageTransport, "test-bucket", "merged")

		geminiTransport := testhelpers.NewMockTransport()
		realClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     geminiAPIKey,
			BaseURL:    geminiBaseURL,
			HTTPClient: &http.Client{Transport: geminiTransport},
		})
		Expect(err).NotTo(HaveOccurred())
		w.GeminiClient = realClient

		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID:   sessionID,
			ProfileID:   profileID,
			FilePath:    source,
			WorkoutType: WorkoutTypeWOD,
		})

		err = w.HandleVideoAnalysisTask(context.Background(), task)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, asynq.SkipRetry)).To(BeTrue())
		Expect(geminiTransport.Requests()).To(BeEmpty(), "overlong video must be rejected before Gemini upload")
		Expect(storageTransport.Verify()).To(Succeed())

		var result db.AnalysisResult
		Expect(dbConn.Where("session_id = ? AND profile_id = ?", sessionID, profileID).First(&result).Error).To(Succeed())
		Expect(result.Status).To(Equal("FAILED"))
		Expect(result.Output).To(Equal(videoTooLongUserMessage))
		Expect([]string(result.AvailableVideos)).To(Equal([]string{"merged"}))

		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeEmpty(), "failed overlong session must not enqueue hardsub or enrichment")
	})

	It("deletes uploaded Gemini file and skips Pass 1/2 when Gemini reports videoDuration > 90m after unprobed local file", func() {
		const sessionID = "WOD-20261029-01JTWOPASSGEMINIDUR0000000"
		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:   sessionID,
			ProfileID:   profileID,
			WorkoutType: WorkoutTypeWOD,
		})

		mergedObject := fmt.Sprintf("videos/%d/%s/merged.mp4", profileID, sessionID)
		source := "gs://test-bucket/" + mergedObject
		// Non-MP4 bytes cause local probeVideoDuration to return 0, exercising the post-UploadVideo fallback check.
		testhelpers.MockGCSDownload(storageTransport, source)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", mergedObject, []string{mergedObject})

		geminiTransport := testhelpers.NewMockTransport()
		realClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:       geminiAPIKey,
			BaseURL:      geminiBaseURL,
			HTTPClient:   &http.Client{Transport: geminiTransport},
			PollInterval: time.Millisecond,
			Sleep:        func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())
		w.GeminiClient = realClient

		geminiTransport.New(geminiBaseURL).
			Post("/upload/v1beta/files").
			Reply(http.StatusOK).
			Header("X-Goog-Upload-Url", geminiBaseURL+"/upload-session").
			JSON(map[string]any{})
		geminiTransport.New(geminiBaseURL).
			Post("/upload-session").
			Reply(http.StatusOK).
			Header("X-Goog-Upload-Status", "final").
			JSON(map[string]any{
				"file": map[string]any{
					"name": "files/overlong-file",
					"uri":  geminiBaseURL + "/files/overlong-file",
				},
			})
		geminiTransport.New(geminiBaseURL).
			Get("/v1beta/files/overlong-file").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name":          "files/overlong-file",
				"state":         "ACTIVE",
				"videoMetadata": map[string]any{"videoDuration": "5401s"},
			})
		geminiTransport.New(geminiBaseURL).
			Delete("/v1beta/files/overlong-file").
			Reply(http.StatusOK).
			JSON(map[string]any{})

		task := makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID:   sessionID,
			ProfileID:   profileID,
			FilePath:    source,
			WorkoutType: WorkoutTypeWOD,
		})

		err = w.HandleVideoAnalysisTask(context.Background(), task)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, asynq.SkipRetry)).To(BeTrue())
		Expect(geminiTransport.Verify()).To(Succeed())
		for _, req := range geminiTransport.Requests() {
			Expect(req.URL).NotTo(ContainSubstring(":generateContent"))
		}

		var result db.AnalysisResult
		Expect(dbConn.Where("session_id = ? AND profile_id = ?", sessionID, profileID).First(&result).Error).To(Succeed())
		Expect(result.Status).To(Equal("FAILED"))
		Expect(result.Output).To(Equal(videoTooLongUserMessage))
		Expect([]string(result.AvailableVideos)).To(Equal([]string{"merged"}))
	})

	It("routes WARMUP Pass 2 segments to gemini-4-hydrogen at default 2 FPS", func() {
		const sessionID = "WARMUP-20261201-01JWARMUPDEFAULTFPS00000"
		w.UseCache = false
		w.WarmupPass2FPS = 0
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profileID, WorkoutType: WorkoutTypeWarmup})
		seedChunks(sessionID, profileID)
		source := "gs://test-bucket/videos/" + sessionID + "/merged.mp4"
		testhelpers.MockGCSDownload(storageTransport, source)
		merged := fmt.Sprintf("videos/%d/%s/merged.mp4", profileID, sessionID)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", merged, []string{merged})

		transport := testhelpers.NewMockTransport()
		realClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:       geminiAPIKey,
			BaseURL:      geminiBaseURL,
			HTTPClient:   &http.Client{Transport: transport},
			PollInterval: time.Millisecond,
			Sleep:        func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())
		w.GeminiClient = realClient

		transport.New(geminiBaseURL).Post("/upload/v1beta/files").MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).Header("X-Goog-Upload-Url", geminiBaseURL+"/upload-session").JSON(map[string]any{})
		transport.New(geminiBaseURL).Post("/upload-session").MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).Header("X-Goog-Upload-Status", "final").
			JSON(map[string]any{"file": map[string]any{"name": "files/mock-warmup-default", "uri": geminiBaseURL + "/files/mock-warmup-default"}})
		transport.New(geminiBaseURL).Get("/v1beta/files/mock-warmup-default").MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).JSON(map[string]any{"name": "files/mock-warmup-default", "state": "ACTIVE", "videoMetadata": map[string]string{"videoDuration": "90s"}})

		obsBlock := func(name string, start, end float64) string {
			raw, mErr := json.Marshal(map[string]any{"intervals": []workoutObservationInterval{{Interval: workoutprogress.Interval{Start: start, End: end, Activity: "exercise", Movement: name, FormObservations: []workoutprogress.Observation{{Start: start + 1, End: start + 2, Evidence: "controlled"}}}, TargetConfirmed: true}}, "unassessed": []workoutprogress.Gap{}})
			Expect(mErr).NotTo(HaveOccurred())
			return "\n```workout_observations\n" + string(raw) + "\n```"
		}
		transport.New(geminiBaseURL).Post("/v1beta/models/"+gemini.ModelHydrogen4+":generateContent").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			MatchBodyContains(`"startOffset":"0s"`).MatchBodyContains(`"endOffset":"47.500s"`).
			Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": "워밍업 1차" + obsBlock("Power Snatch", 0, 45)}}}}}})
		transport.New(geminiBaseURL).Post("/v1beta/models/"+gemini.ModelHydrogen4+":generateContent").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			MatchBodyContains(`"startOffset":"47.500s"`).MatchBodyContains(`"endOffset":"90s"`).
			Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": "워밍업 2차" + obsBlock("Pull-up", 50, 90)}}}}}})
		transport.New(geminiBaseURL).Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			MatchBodyContains("workout_progress").
			Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": `{"overall":80,"form":80,"intensity":0,"consistency":80,"movements":{},"summary":"좋습니다."}`}}}}}})

		Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID: sessionID, ProfileID: profileID, FilePath: source, WorkoutType: WorkoutTypeWarmup,
		}))).To(Succeed())
		Expect(transport.Verify()).To(Succeed())

		segCalls := 0
		for _, req := range transport.Requests() {
			if strings.Contains(req.URL, ":generateContent") && strings.Contains(string(req.Body), `"videoMetadata"`) {
				segCalls++
				Expect(req.URL).To(ContainSubstring("/models/" + gemini.ModelHydrogen4 + ":generateContent"))
				Expect(req.URL).NotTo(ContainSubstring("/models/" + gemini.ModelCarbon4 + ":generateContent"))
				var body struct {
					Contents []struct {
						Parts []struct {
							VideoMetadata *struct {
								FPS *float64 `json:"fps"`
							} `json:"videoMetadata"`
						} `json:"parts"`
					} `json:"contents"`
				}
				Expect(json.Unmarshal(req.Body, &body)).To(Succeed())
				Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
				Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())
				Expect(*body.Contents[0].Parts[0].VideoMetadata.FPS).To(Equal(2.0))
			}
		}
		Expect(segCalls).To(Equal(2))
	})

	It("honors configured WarmupPass2FPS for WARMUP Pass 2 segments", func() {
		const sessionID = "WARMUP-20261201-01JWARMUPCUSTOMFPS000000"
		w.UseCache = false
		w.WarmupPass2FPS = 1.0
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profileID, WorkoutType: WorkoutTypeWarmup})
		seedChunks(sessionID, profileID)
		source := "gs://test-bucket/videos/" + sessionID + "/merged.mp4"
		testhelpers.MockGCSDownload(storageTransport, source)
		merged := fmt.Sprintf("videos/%d/%s/merged.mp4", profileID, sessionID)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", merged, []string{merged})

		transport := testhelpers.NewMockTransport()
		realClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:       geminiAPIKey,
			BaseURL:      geminiBaseURL,
			HTTPClient:   &http.Client{Transport: transport},
			PollInterval: time.Millisecond,
			Sleep:        func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())
		w.GeminiClient = realClient

		transport.New(geminiBaseURL).Post("/upload/v1beta/files").MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).Header("X-Goog-Upload-Url", geminiBaseURL+"/upload-session").JSON(map[string]any{})
		transport.New(geminiBaseURL).Post("/upload-session").MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).Header("X-Goog-Upload-Status", "final").
			JSON(map[string]any{"file": map[string]any{"name": "files/mock-warmup-custom", "uri": geminiBaseURL + "/files/mock-warmup-custom"}})
		transport.New(geminiBaseURL).Get("/v1beta/files/mock-warmup-custom").MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).JSON(map[string]any{"name": "files/mock-warmup-custom", "state": "ACTIVE", "videoMetadata": map[string]string{"videoDuration": "90s"}})

		obsBlock := func(name string, start, end float64) string {
			raw, mErr := json.Marshal(map[string]any{"intervals": []workoutObservationInterval{{Interval: workoutprogress.Interval{Start: start, End: end, Activity: "exercise", Movement: name, FormObservations: []workoutprogress.Observation{{Start: start + 1, End: start + 2, Evidence: "controlled"}}}, TargetConfirmed: true}}, "unassessed": []workoutprogress.Gap{}})
			Expect(mErr).NotTo(HaveOccurred())
			return "\n```workout_observations\n" + string(raw) + "\n```"
		}
		transport.New(geminiBaseURL).Post("/v1beta/models/"+gemini.ModelHydrogen4+":generateContent").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			MatchBodyContains(`"startOffset":"0s"`).MatchBodyContains(`"endOffset":"47.500s"`).
			Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": "워밍업 1차" + obsBlock("Power Snatch", 0, 45)}}}}}})
		transport.New(geminiBaseURL).Post("/v1beta/models/"+gemini.ModelHydrogen4+":generateContent").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			MatchBodyContains(`"startOffset":"47.500s"`).MatchBodyContains(`"endOffset":"90s"`).
			Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": "워밍업 2차" + obsBlock("Pull-up", 50, 90)}}}}}})
		transport.New(geminiBaseURL).Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			MatchBodyContains("workout_progress").
			Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": `{"overall":80,"form":80,"intensity":0,"consistency":80,"movements":{},"summary":"좋습니다."}`}}}}}})

		Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID: sessionID, ProfileID: profileID, FilePath: source, WorkoutType: WorkoutTypeWarmup,
		}))).To(Succeed())
		Expect(transport.Verify()).To(Succeed())

		segCalls := 0
		for _, req := range transport.Requests() {
			if strings.Contains(req.URL, ":generateContent") && strings.Contains(string(req.Body), `"videoMetadata"`) {
				segCalls++
				Expect(req.URL).To(ContainSubstring("/models/" + gemini.ModelHydrogen4 + ":generateContent"))
				var body struct {
					Contents []struct {
						Parts []struct {
							VideoMetadata *struct {
								FPS *float64 `json:"fps"`
							} `json:"videoMetadata"`
						} `json:"parts"`
					} `json:"contents"`
				}
				Expect(json.Unmarshal(req.Body, &body)).To(Succeed())
				Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
				Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())
				Expect(*body.Contents[0].Parts[0].VideoMetadata.FPS).To(Equal(1.0))
			}
		}
		Expect(segCalls).To(Equal(2))
	})

	It("keeps WOD Pass 2 segments on gemini-4-carbon at 5 FPS even when WarmupPass2FPS is configured", func() {
		const sessionID = "WOD-20261201-01JWODKEEP5FPS0000000000"
		w.UseCache = false
		w.WarmupPass2FPS = 2.0
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profileID, WorkoutType: WorkoutTypeWOD})
		seedChunks(sessionID, profileID)
		source := "gs://test-bucket/videos/" + sessionID + "/merged.mp4"
		testhelpers.MockGCSDownload(storageTransport, source)
		merged := fmt.Sprintf("videos/%d/%s/merged.mp4", profileID, sessionID)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", merged, []string{merged})

		transport := setupTwoPassTransport(analysisWithHighlights, false)
		Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID: sessionID, ProfileID: profileID, FilePath: source, WorkoutType: WorkoutTypeWOD,
		}))).To(Succeed())
		Expect(transport.Verify()).To(Succeed())

		segCalls := 0
		for _, req := range transport.Requests() {
			if strings.Contains(req.URL, ":generateContent") && strings.Contains(string(req.Body), `"videoMetadata"`) {
				segCalls++
				Expect(req.URL).To(ContainSubstring("/models/" + gemini.ModelCarbon4 + ":generateContent"))
				var body struct {
					Contents []struct {
						Parts []struct {
							VideoMetadata *struct {
								FPS *float64 `json:"fps"`
							} `json:"videoMetadata"`
						} `json:"parts"`
					} `json:"contents"`
				}
				Expect(json.Unmarshal(req.Body, &body)).To(Succeed())
				Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
				Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())
				Expect(*body.Contents[0].Parts[0].VideoMetadata.FPS).To(Equal(5.0))
			}
		}
		Expect(segCalls).To(Equal(2))
	})

	It("applies adaptive FPS per WOD Pass 2 segment (2 FPS for Row, 5 FPS for Snatch) on gemini-4-carbon", func() {
		const sessionID = "WOD-20261202-01JWODADAPTIVEFPS0000000"
		w.UseCache = false
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profileID, WorkoutType: WorkoutTypeWOD})

		s0, e0 := 0.0, 45.0
		rStart, rMid, rEnd := 45.0, 47.5, 50.0
		s1, e1 := 50.0, 90.0
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID: sessionID, ProfileID: profileID, FilePath: "gs://test-bucket/videos/" + sessionID + "/chunk_0.mp4",
			Status: "COMPLETED", ExerciseType: "Row", Output: "안정적인 로잉 페이스입니다",
			ObservedSignals: `{"movement":"Row","activity_state":"exercise"}`,
			StartSecs:       &s0, EndSecs: &e0, MediaStartSecs: &s0, MediaEndSecs: &e0,
		})
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID: sessionID, ProfileID: profileID, FilePath: "gs://test-bucket/videos/" + sessionID + "/chunk_walk_0.mp4",
			Status: "COMPLETED", ExerciseType: "Walking", Output: "이동 중",
			ObservedSignals: `{"movement":"Walking","activity_state":"walking"}`,
			StartSecs:       &rStart, EndSecs: &rMid, MediaStartSecs: &rStart, MediaEndSecs: &rMid,
		})
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID: sessionID, ProfileID: profileID, FilePath: "gs://test-bucket/videos/" + sessionID + "/chunk_walk_1.mp4",
			Status: "COMPLETED", ExerciseType: "Walking", Output: "이동 중",
			ObservedSignals: `{"movement":"Walking","activity_state":"walking"}`,
			StartSecs:       &rMid, EndSecs: &rEnd, MediaStartSecs: &rMid, MediaEndSecs: &rEnd,
		})
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID: sessionID, ProfileID: profileID, FilePath: "gs://test-bucket/videos/" + sessionID + "/chunk_1.mp4",
			Status: "COMPLETED", ExerciseType: "Snatch", Output: "좋은 스내치입니다",
			ObservedSignals: `{"movement":"Snatch","activity_state":"exercise"}`,
			StartSecs:       &s1, EndSecs: &e1, MediaStartSecs: &s1, MediaEndSecs: &e1,
		})

		source := "gs://test-bucket/videos/" + sessionID + "/merged.mp4"
		testhelpers.MockGCSDownload(storageTransport, source)
		merged := fmt.Sprintf("videos/%d/%s/merged.mp4", profileID, sessionID)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", merged, []string{merged})

		transport := testhelpers.NewMockTransport()
		realClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey: geminiAPIKey, BaseURL: geminiBaseURL, HTTPClient: &http.Client{Transport: transport},
			PollInterval: time.Millisecond, Sleep: func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())
		w.GeminiClient = realClient

		transport.New(geminiBaseURL).Post("/upload/v1beta/files").Reply(http.StatusOK).Header("X-Goog-Upload-Url", geminiBaseURL+"/upload-session").JSON(map[string]any{})
		transport.New(geminiBaseURL).Post("/upload-session").Reply(http.StatusOK).Header("X-Goog-Upload-Status", "final").
			JSON(map[string]any{"file": map[string]any{"name": "files/mock-adaptive", "uri": geminiBaseURL + "/files/mock-adaptive"}})
		transport.New(geminiBaseURL).Get("/v1beta/files/mock-adaptive").
			Reply(http.StatusOK).JSON(map[string]any{"name": "files/mock-adaptive", "state": "ACTIVE", "videoMetadata": map[string]string{"videoDuration": "90s"}})

		obsRow, err := json.Marshal(map[string]any{
			"intervals":  []workoutObservationInterval{{Interval: workoutprogress.Interval{Start: 0, End: 45, Activity: "exercise", Movement: "Row", RepEvents: []activity.Observation{{Movement: "Row", Unit: "seconds", Start: 0, End: 45, Complete: true, Evidence: "continuous rowing"}}}, TargetConfirmed: true}},
			"unassessed": []workoutprogress.Gap{},
		})
		Expect(err).NotTo(HaveOccurred())
		obsSnatch, err := json.Marshal(map[string]any{
			"intervals":  []workoutObservationInterval{{Interval: workoutprogress.Interval{Start: 50, End: 90, Activity: "exercise", Movement: "Power Snatch", RepEvents: []activity.Observation{{Movement: "Power Snatch", Unit: "reps", Start: 55, End: 57, Complete: true, Evidence: "snatch rep"}}}, TargetConfirmed: true}},
			"unassessed": []workoutprogress.Gap{},
		})
		Expect(err).NotTo(HaveOccurred())

		transport.New(geminiBaseURL).Post("/v1beta/models/"+gemini.ModelCarbon4+":generateContent").
			MatchBodyContains(`"startOffset":"0s"`).MatchBodyContains(`"endOffset":"47.500s"`).
			Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": "로잉 구간\n```workout_observations\n" + string(obsRow) + "\n```"}}}}}})
		transport.New(geminiBaseURL).Post("/v1beta/models/"+gemini.ModelCarbon4+":generateContent").
			MatchBodyContains(`"startOffset":"47.500s"`).MatchBodyContains(`"endOffset":"90s"`).
			Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": "스내치 구간\n```workout_observations\n" + string(obsSnatch) + "\n```"}}}}}})
		transport.New(geminiBaseURL).Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			MatchBodyContains("workout_progress").
			Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]string{"text": `{"overall":85,"form":85,"intensity":85,"consistency":85,"movements":{"Row":{"form":85,"intensity":85},"Power Snatch":{"form":85,"intensity":85}},"summary":"좋습니다."}`}}}}}})

		Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoAnalysisTask(VideoAnalysisPayload{
			SessionID: sessionID, ProfileID: profileID, FilePath: source, WorkoutType: WorkoutTypeWOD,
		}))).To(Succeed())
		Expect(transport.Verify()).To(Succeed())

		fpsByStart := map[string]float64{}
		for _, req := range transport.Requests() {
			if strings.Contains(req.URL, "/models/"+gemini.ModelCarbon4+":generateContent") && strings.Contains(string(req.Body), `"videoMetadata"`) {
				var body struct {
					Contents []struct {
						Parts []struct {
							VideoMetadata *struct {
								StartOffset string   `json:"startOffset"`
								FPS         *float64 `json:"fps"`
							} `json:"videoMetadata"`
						} `json:"parts"`
					} `json:"contents"`
				}
				Expect(json.Unmarshal(req.Body, &body)).To(Succeed())
				Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
				Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())
				fpsByStart[body.Contents[0].Parts[0].VideoMetadata.StartOffset] = *body.Contents[0].Parts[0].VideoMetadata.FPS
			}
		}
		Expect(fpsByStart).To(Equal(map[string]float64{
			"0s":      2.0,
			"47.500s": 5.0,
		}))
	})
})

var _ = Describe("resolvePass2SegmentOptions", func() {
	DescribeTable("assigns movement-aware adaptive FPS for WOD and keeps safe defaults",
		func(workoutType string, seg Segment, wantModel string, wantFPS float64) {
			w := &Worker{WarmupPass2FPS: 2.0}
			gotModel, gotFPS := w.resolvePass2SegmentOptions(workoutType, seg)
			Expect(gotModel).To(Equal(wantModel))
			Expect(gotFPS).To(Equal(wantFPS))
		},
		Entry("cyclic Row -> 2 FPS", WorkoutTypeWOD, Segment{Type: "Row"}, "", 2.0),
		Entry("cyclic alias rowing -> 2 FPS", WorkoutTypeWOD, Segment{Type: "rowing"}, "", 2.0),
		Entry("cyclic alias Assault Bike -> 2 FPS", WorkoutTypeWOD, Segment{Type: "Assault Bike"}, "", 2.0),
		Entry("cyclic Bike Erg -> 2 FPS", WorkoutTypeWOD, Segment{Type: "Bike Erg"}, "", 2.0),
		Entry("cyclic Skierg -> 2 FPS", WorkoutTypeWOD, Segment{Type: "Skierg"}, "", 2.0),
		Entry("cyclic Run -> 2 FPS", WorkoutTypeWOD, Segment{Type: "Run"}, "", 2.0),
		Entry("cyclic Shuttle Run -> 2 FPS", WorkoutTypeWOD, Segment{Type: "Shuttle Run"}, "", 2.0),
		Entry("cyclic Farmer's Carry -> 2 FPS", WorkoutTypeWOD, Segment{Type: "Farmer's Carry"}, "", 2.0),
		Entry("Yoga Plank Pose -> 2 FPS", WorkoutTypeWOD, Segment{Type: "Plank Pose"}, "", 2.0),
		Entry("slow Wall Walk -> 3 FPS", WorkoutTypeWOD, Segment{Type: "Wall Walk"}, "", 3.0),
		Entry("slow Handstand Walk -> 3 FPS", WorkoutTypeWOD, Segment{Type: "Handstand Walk"}, "", 3.0),
		Entry("slow Box Step-up -> 3 FPS", WorkoutTypeWOD, Segment{Type: "Box Step-up"}, "", 3.0),
		Entry("slow DB Box Step-over -> 3 FPS", WorkoutTypeWOD, Segment{Type: "DB Box Step-over"}, "", 3.0),
		Entry("mixed slow candidates Row + Wall Walk -> max 3 FPS", WorkoutTypeWOD, Segment{
			Type:        "Row",
			Description: "청크 후보 종목: Row, Wall Walk | 전환",
		}, "", 3.0),
		Entry("mixed cyclic + fast candidate Row + Thruster -> 5 FPS default (0)", WorkoutTypeWOD, Segment{
			Type:        "Row",
			Description: "청크 후보 종목: Row, Thruster | 혼합",
		}, "", 0.0),
		Entry("mixed slash compound Row / Burpee -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Row / Burpee"}, "", 0.0),
		Entry("mixed cyclic + ambiguous candidate Row + Squat -> 5 FPS default (0)", WorkoutTypeWOD, Segment{
			Type:        "Row",
			Description: "청크 후보 종목: Row, Squat | 혼합",
		}, "", 0.0),
		Entry("fast Snatch -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Snatch"}, "", 0.0),
		Entry("fast Power Clean -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Power Clean"}, "", 0.0),
		Entry("fast Clean & Jerk -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Clean & Jerk"}, "", 0.0),
		Entry("fast Double-under -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Double-under"}, "", 0.0),
		Entry("fast Single-under -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Single-under"}, "", 0.0),
		Entry("fast Box Jump -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Box Jump"}, "", 0.0),
		Entry("fast Bar-Facing Burpee -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Bar-Facing Burpee"}, "", 0.0),
		Entry("fast Handstand Push-up -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Handstand Push-up"}, "", 0.0),
		Entry("fast Pull-up -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Pull-up"}, "", 0.0),
		Entry("fast Thruster -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Thruster"}, "", 0.0),
		Entry("fast Deadlift -> 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Deadlift"}, "", 0.0),
		Entry("Unknown routes to Hydrogen at 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Unknown"}, gemini.ModelHydrogen4, 0.0),
		Entry("Full Video stays at 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Full Video"}, "", 0.0),
		Entry("empty type stays at 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: ""}, "", 0.0),
		Entry("unrecognized stays at 5 FPS default (0)", WorkoutTypeWOD, Segment{Type: "Custom Mystery Lift"}, "", 0.0),
		Entry("WARMUP routes Snatch to Hydrogen at WarmupPass2FPS", WorkoutTypeWarmup, Segment{Type: "Snatch"}, gemini.ModelHydrogen4, 2.0),
		Entry("WARMUP routes Row to Hydrogen at WarmupPass2FPS", WorkoutTypeWarmup, Segment{Type: "Row"}, gemini.ModelHydrogen4, 2.0),
	)
})

var _ = Describe("parseSegments", func() {
	It("extracts segments from JSON in code fence", func() {
		text := "Some text\n```json\n[{\"start\":\"0:30\",\"end\":\"1:00\",\"type\":\"Snatch\",\"description\":\"desc\"}]\n```\nMore text"
		segments := parseSegments(text)
		Expect(segments).To(HaveLen(1))
		Expect(segments[0].Type).To(Equal("Snatch"))
		Expect(segments[0].Start).To(Equal("0:30"))
	})

	It("returns empty for unparseable text", func() {
		segments := parseSegments("no json here")
		Expect(segments).To(BeEmpty())
	})
})

var _ = Describe("convertToSeconds", func() {
	It("parses MM:SS format", func() {
		Expect(convertToSeconds("1:30")).To(Equal(90 * time.Second))
		Expect(convertToSeconds("0:45")).To(Equal(45 * time.Second))
		Expect(convertToSeconds("10:00")).To(Equal(600 * time.Second))
	})

	It("handles plain seconds", func() {
		Expect(convertToSeconds("30s")).To(Equal(30 * time.Second))
		Expect(convertToSeconds("60")).To(Equal(60 * time.Second))
	})

	It("preserves fractional media timestamps", func() {
		Expect(convertToSeconds("0:12.250")).To(Equal(12250 * time.Millisecond))
		Expect(convertToSeconds("1:02.5")).To(Equal(62500 * time.Millisecond))
		Expect(convertToSeconds("1:00:00.125")).To(Equal(3600125 * time.Millisecond))
		Expect(convertToSeconds("12.25s")).To(Equal(12250 * time.Millisecond))
	})

	It("returns 0 for unparseable input", func() {
		Expect(convertToSeconds("invalid")).To(Equal(time.Duration(0)))
	})
})

var _ = Describe("formatSegmentTimestamp", func() {
	It("formats whole seconds without decimals", func() {
		Expect(formatSegmentTimestamp(0)).To(Equal("0:00"))
		Expect(formatSegmentTimestamp(30)).To(Equal("0:30"))
		Expect(formatSegmentTimestamp(90)).To(Equal("1:30"))
		Expect(formatSegmentTimestamp(600)).To(Equal("10:00"))
	})

	It("formats fractional seconds up to 2 decimal places", func() {
		Expect(formatSegmentTimestamp(12.25)).To(Equal("0:12.25"))
		Expect(formatSegmentTimestamp(12.5)).To(Equal("0:12.5"))
	})

	It("rounds long floats (like frame-rate fractions) to 2 decimal places", func() {
		Expect(formatSegmentTimestamp(380.0666665)).To(Equal("6:20.07"))
		Expect(formatSegmentTimestamp(410.0666665)).To(Equal("6:50.07"))
	})

	It("handles centisecond carry to next whole second/minute", func() {
		Expect(formatSegmentTimestamp(59.996)).To(Equal("1:00"))
		Expect(formatSegmentTimestamp(119.995)).To(Equal("2:00"))
		Expect(formatSegmentTimestamp(9.996)).To(Equal("0:10"))
	})

	It("handles negative, NaN, and Inf values safely", func() {
		Expect(formatSegmentTimestamp(-5)).To(Equal("0:00"))
		Expect(formatSegmentTimestamp(math.NaN())).To(Equal("0:00"))
		Expect(formatSegmentTimestamp(math.Inf(1))).To(Equal("0:00"))
		Expect(formatSegmentTimestamp(math.Inf(-1))).To(Equal("0:00"))
	})
})

// ---------------------------------------------------------------------------
// mergeSegmentsByMovement
// ---------------------------------------------------------------------------

var _ = Describe("mergeSegmentsByMovement", func() {
	It("merges consecutive segments with the same exercise type", func() {
		segments := []Segment{
			{Start: "0:00", End: "0:10", Type: "Snatch", Description: "rep 1"},
			{Start: "0:10", End: "0:20", Type: "Snatch", Description: "rep 2"},
			{Start: "0:20", End: "0:30", Type: "Snatch", Description: "rep 3"},
			{Start: "0:30", End: "0:40", Type: "Burpee", Description: "fast"},
			{Start: "0:40", End: "0:50", Type: "Burpee", Description: "slower"},
		}

		merged := mergeSegmentsByMovement(segments)
		Expect(merged).To(HaveLen(2))
		Expect(merged[0].Type).To(Equal("Snatch"))
		Expect(merged[0].Start).To(Equal("0:00"))
		Expect(merged[0].End).To(Equal("0:30"))
		Expect(merged[1].Type).To(Equal("Burpee"))
		Expect(merged[1].Start).To(Equal("0:30"))
		Expect(merged[1].End).To(Equal("0:50"))
	})

	It("handles alternating movement types", func() {
		segments := []Segment{
			{Start: "0:00", End: "0:10", Type: "Snatch", Description: "s1"},
			{Start: "0:10", End: "0:20", Type: "Burpee", Description: "b1"},
			{Start: "0:20", End: "0:30", Type: "Snatch", Description: "s2"},
		}

		merged := mergeSegmentsByMovement(segments)
		Expect(merged).To(HaveLen(3))
	})

	It("merges case-insensitively", func() {
		segments := []Segment{
			{Start: "0:00", End: "0:10", Type: "snatch", Description: "lower"},
			{Start: "0:10", End: "0:20", Type: "Snatch", Description: "upper"},
		}

		merged := mergeSegmentsByMovement(segments)
		Expect(merged).To(HaveLen(1))
		Expect(merged[0].End).To(Equal("0:20"))
	})

	It("preserves a rest gap between repeated movement labels", func() {
		segments := []Segment{
			{Start: "0:00", End: "0:10", Type: "Snatch"},
			{Start: "0:20", End: "0:30", Type: "Snatch"},
		}

		Expect(mergeSegmentsByMovement(segments)).To(HaveLen(2))
	})

	It("returns empty for empty input", func() {
		Expect(mergeSegmentsByMovement(nil)).To(BeNil())
	})

	It("merges adjacent segments that straddle centisecond rounding (10ms tolerance)", func() {
		// e.g. 12.0049s formats as "0:12" and 12.0051s formats as "0:12.01"
		segments := []Segment{
			{Start: "0:00", End: "0:12", Type: "Snatch", Description: "part 1"},
			{Start: "0:12.01", End: "0:25", Type: "Snatch", Description: "part 2"},
		}
		merged := mergeSegmentsByMovement(segments)
		Expect(merged).To(HaveLen(1))
		Expect(merged[0].Start).To(Equal("0:00"))
		Expect(merged[0].End).To(Equal("0:25"))
		Expect(merged[0].Description).To(Equal("part 1 | part 2"))
	})

	It("does not merge segments with a gap larger than 10ms tolerance", func() {
		segments := []Segment{
			{Start: "0:00", End: "0:12", Type: "Snatch"},
			{Start: "0:12.05", End: "0:25", Type: "Snatch"},
		}
		merged := mergeSegmentsByMovement(segments)
		Expect(merged).To(HaveLen(2))
	})

	It("returns single segment unchanged", func() {
		segments := []Segment{{Start: "0:00", End: "0:10", Type: "Snatch"}}
		merged := mergeSegmentsByMovement(segments)
		Expect(merged).To(HaveLen(1))
	})
})

// ---------------------------------------------------------------------------
// maxSegmentsForDuration
// ---------------------------------------------------------------------------

var _ = Describe("Workout progress observation windows", func() {
	It("tracks segments omitted by the triage budget without synthesizing between-set windows", func() {
		indexed := []Segment{{Start: "0:00", End: "0:10", Type: "Squat"}, {Start: "0:20", End: "0:30", Type: "Lunge"}, {Start: "0:40", End: "0:50", Type: "Squat"}, {Start: "1:00", End: "1:10", Type: "Squat"}}
		selected := []Segment{indexed[0], indexed[2], indexed[3]}
		omitted := omittedIndexedSegments(indexed, selected)
		Expect(omitted).To(Equal([]Segment{indexed[1]}))
	})

	It("retains exercise and Unknown segments while excluding explicit non-exercise segments", func() {
		raw := []Segment{
			{Start: "0:00", End: "0:15", Type: "Power Clean"},
			{Start: "0:15", End: "0:30", Type: "Rest"},
			{Start: "0:30", End: "0:45", Type: "Walking"},
			{Start: "0:45", End: "1:00", Type: "Unknown"},
			{Start: "1:00", End: "1:10", Type: "Setup"},
			{Start: "1:10", End: "1:30", Type: "Pull-up"},
		}
		kept, skipped := filterExerciseAndUnknownSegments(raw, WorkoutTypeWOD)
		Expect(kept).To(Equal([]Segment{
			{Start: "0:00", End: "0:15", Type: "Power Clean"},
			{Start: "0:45", End: "1:00", Type: "Unknown"},
			{Start: "1:10", End: "1:30", Type: "Pull-up"},
		}))
		Expect(skipped).To(Equal([]Segment{
			{Start: "0:15", End: "0:45", Type: "Rest"},
			{Start: "1:00", End: "1:10", Type: "Rest"},
		}))

		recoveryKept, recoverySkipped := filterExerciseAndUnknownSegments(raw, WorkoutTypeCooldown)
		Expect(recoveryKept).To(HaveLen(5), "recovery keeps rest/setup holds and skips only walking")
		Expect(recoverySkipped).To(Equal([]Segment{{Start: "0:30", End: "0:45", Type: "Rest"}}))
	})

	It("records only explicitly classified non-exercise chunks as skipped media", func() {
		chunk := func(movement, signals string) db.ChunkAnalysisResult {
			return db.ChunkAnalysisResult{ExerciseType: movement, ObservedSignals: signals}
		}
		isExplicitRest := func(c db.ChunkAnalysisResult, wt string) bool {
			class, _ := video_analysis.ClassifyChunkActivity(c, wt)
			return class == video_analysis.ChunkExplicitRest
		}
		Expect(isExplicitRest(chunk("", `{"activity_state":"rest_setup"}`), WorkoutTypeWOD)).To(BeTrue())
		Expect(isExplicitRest(chunk("Walking", `{}`), WorkoutTypeWOD)).To(BeTrue())
		Expect(isExplicitRest(chunk("", `{}`), WorkoutTypeWOD)).To(BeFalse(), "an unlabelled chunk is unclassified, not rest")
		Expect(isExplicitRest(chunk("", `{"activity_state":"unknown"}`), WorkoutTypeWOD)).To(BeFalse())
		Expect(isExplicitRest(chunk("Thruster", `{"activity_state":"exercise"}`), WorkoutTypeWOD)).To(BeFalse())
		Expect(isExplicitRest(chunk("Rest", `{"activity_state":"rest_setup"}`), WorkoutTypeCooldown)).To(BeFalse(), "recovery observes rest-labelled holds")
		Expect(isExplicitRest(chunk("Walking", `{}`), WorkoutTypeCooldown)).To(BeTrue())
	})

	It("subtracts observed segments from skipped non-exercise media", func() {
		gaps := skippedNonExerciseGaps(
			[]Segment{{Start: "0:10", End: "0:40", Type: "Rest"}},
			[]Segment{{Start: "0:00", End: "0:15"}, {Start: "0:20", End: "0:25"}},
		)
		Expect(gaps).To(Equal([]workoutprogress.Gap{
			{Start: 15, End: 20, Clock: "media", Reason: skippedNonExerciseReason},
			{Start: 25, End: 40, Clock: "media", Reason: skippedNonExerciseReason},
		}))
	})

	It("requires direct full-window rest evidence before omitting exercise scoring", func() {
		seg := Segment{Start: "0:20", End: "0:40"}
		rest := []workoutprogress.Interval{{Start: 20, End: 40, Activity: "rest"}}
		Expect(isFullyObservedRestWindow(seg, rest, nil)).To(BeTrue())
		Expect(isFullyObservedRestWindow(seg, nil, nil)).To(BeFalse())
		Expect(isFullyObservedRestWindow(seg, rest, []workoutprogress.Gap{{Start: 25, End: 30, Clock: "media", Reason: "target_not_visible"}})).To(BeFalse())
		Expect(isFullyObservedRestWindow(seg, []workoutprogress.Interval{{Start: 20, End: 35, Activity: "rest"}}, nil)).To(BeFalse())
		Expect(isFullyObservedRestWindow(seg, []workoutprogress.Interval{{Start: 20, End: 40, Activity: "unknown"}}, nil)).To(BeFalse())
	})

	It("reserves early and late warmup observations for progress comparisons within budget", func() {
		all := []Segment{{Start: "0:00", End: "0:10", Type: "Squat"}, {Start: "0:20", End: "0:30", Type: "Squat"}, {Start: "0:40", End: "0:50", Type: "Squat"}, {Start: "1:00", End: "1:10", Type: "Pigeon Pose"}}
		selected := []Segment{all[1], all[3]}
		got := preserveWarmupTrajectories(all, selected, 3)
		Expect(got).To(Equal([]Segment{all[0], all[2], all[3]}))
		Expect(preserveWarmupTrajectories(all, selected, 0)).To(BeEmpty())
	})
})

var _ = Describe("maxSegmentsForDuration", func() {
	It("returns 1 segment per 2 minutes", func() {
		Expect(maxSegmentsForDuration(10 * time.Minute)).To(Equal(5))
		Expect(maxSegmentsForDuration(30 * time.Minute)).To(Equal(15))
	})

	It("has a minimum of 3", func() {
		Expect(maxSegmentsForDuration(2 * time.Minute)).To(Equal(3))
		Expect(maxSegmentsForDuration(0)).To(Equal(3))
	})

	It("has a maximum of 20", func() {
		Expect(maxSegmentsForDuration(60 * time.Minute)).To(Equal(20))
	})
})

// ---------------------------------------------------------------------------
// parseTriagedSegments
// ---------------------------------------------------------------------------

var _ = Describe("parseTriagedSegments", func() {
	allSegments := []Segment{
		{Start: "0:00", End: "0:30", Type: "Snatch"},
		{Start: "0:30", End: "1:00", Type: "Burpee"},
		{Start: "1:00", End: "1:30", Type: "Pull-up"},
		{Start: "1:30", End: "2:00", Type: "Back Squat"},
	}

	It("selects segments by index and returns in chronological order", func() {
		output := "```json\n" +
			`[{"index": 3, "score": 9, "reason": "form"}, {"index": 0, "score": 8, "reason": "technique"}]` +
			"\n```"

		result := parseTriagedSegments(output, allSegments, 5)
		Expect(result).To(HaveLen(2))
		// Should be in chronological order (0, 3), not score order (3, 0)
		Expect(result[0].Type).To(Equal("Snatch"))
		Expect(result[1].Type).To(Equal("Back Squat"))
	})

	It("caps at maxSegs", func() {
		output := "```json\n" +
			`[{"index": 0, "score": 9}, {"index": 1, "score": 8}, {"index": 2, "score": 7}, {"index": 3, "score": 6}]` +
			"\n```"

		result := parseTriagedSegments(output, allSegments, 2)
		Expect(result).To(HaveLen(2))
	})

	It("ignores out-of-range indices", func() {
		output := "```json\n" +
			`[{"index": 99, "score": 9}, {"index": 1, "score": 8}]` +
			"\n```"

		result := parseTriagedSegments(output, allSegments, 5)
		Expect(result).To(HaveLen(1))
		Expect(result[0].Type).To(Equal("Burpee"))
	})

	It("returns nil for unparseable output", func() {
		result := parseTriagedSegments("not json", allSegments, 5)
		Expect(result).To(BeNil())
	})

	It("deduplicates repeated indices", func() {
		output := "```json\n" +
			`[{"index": 1, "score": 9}, {"index": 1, "score": 8}, {"index": 2, "score": 7}]` +
			"\n```"

		result := parseTriagedSegments(output, allSegments, 5)
		Expect(result).To(HaveLen(2))
	})
})

var _ = Describe("shouldSplitVideoForPass1", func() {
	DescribeTable("decides Pass 1 splitting using media-clock coverage and non-exercise chunks",
		func(segments, skipped []Segment, videoDuration, maxMediaEndSecs float64, want bool) {
			Expect(shouldSplitVideoForPass1(segments, skipped, videoDuration, maxMediaEndSecs)).To(Equal(want))
		},
		Entry("uploaded video with no chunks splits",
			nil, nil, 120.0, 0.0, true,
		),
		Entry("mobile session with full media_end_secs coverage does not split despite Pause",
			[]Segment{{Start: "0:00", End: "43:59", Type: "Exercise"}}, nil, 2639.3, 2639.3, false,
		),
		Entry("rest-only mobile session with verified skippedSegments does not re-split",
			nil, []Segment{{Start: "0:00", End: "0:30", Type: "Rest"}}, 30.0, 30.0, false,
		),
		Entry("session missing >10s of trailing media coverage triggers split",
			[]Segment{{Start: "0:00", End: "0:20", Type: "Exercise"}}, nil, 45.0, 20.0, true,
		),
		Entry("tiny muxer duration rounding (<10s) does not trigger split",
			[]Segment{{Start: "0:00", End: "43:59", Type: "Exercise"}}, nil, 2639.8, 2639.3, false,
		),
	)
})

func createDurationMP4Bytes(t GinkgoTInterface, durationSecs int) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), fmt.Sprintf("duration_%ds.mp4", durationSecs))
	out, err := exec.Command(
		"ffmpeg",
		"-v", "error",
		"-nostdin",
		"-f", "lavfi",
		"-i", "color=c=black:s=16x16:r=1/60",
		"-t", fmt.Sprintf("%d", durationSecs),
		"-c:v", "libx264",
		"-preset", "ultrafast",
		"-pix_fmt", "yuv420p",
		"-y", path,
	).CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), string(out))
	data, readErr := os.ReadFile(path)
	Expect(readErr).NotTo(HaveOccurred())
	return data
}
