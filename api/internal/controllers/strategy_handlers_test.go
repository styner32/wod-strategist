package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"go.uber.org/zap"

	"github.com/gin-gonic/gin"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/controllers"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/fatigue"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/wodeval"
	"github.com/wod-strategist/api/internal/workoutprogress"
)

type mockTextParser struct {
	response string
	err      error
}

func (m *mockTextParser) ParseText(ctx context.Context, prompt string) (string, *gemini.TokenUsage, error) {
	if m.err != nil {
		return "", nil, m.err
	}
	return m.response, &gemini.TokenUsage{TotalTokens: 100}, nil
}

var _ = Describe("POST /api/v1/strategies/pre-wod-advice", func() {
	var (
		router  *gin.Engine
		profile db.Profile
		user    db.User
	)

	BeforeEach(func() {
		ensureTestDB()
		testhelpers.CleanupDB(dbConn)
		testhelpers.FlushRedis()

		profile = testhelpers.CreateProfile(dbConn, &db.Profile{
			FitnessLevel: "advanced",
		})
		Expect(dbConn.First(&user, profile.UserID).Error).NotTo(HaveOccurred())
	})

	It("returns 400 when profile_id is missing", func() {
		router = newTestRouterWithAuthService(controllers.Config{})
		reqBody := []byte(`{"wod_description":"Fran"}`)
		req, _ := http.NewRequest(http.MethodPost, "/api/v1/strategies/pre-wod-advice", bytes.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer "+generateValidToken(user))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusBadRequest))
	})

	It("returns 403 when user does not own profile", func() {
		router = newTestRouterWithAuthService(controllers.Config{})
		otherUser := testhelpers.CreateUser(dbConn, &db.User{Username: "other-user"})
		token := generateValidToken(otherUser)

		reqBody := []byte(fmt.Sprintf(`{"profile_id":%d,"wod_description":"Fran"}`, profile.ID))
		req, _ := http.NewRequest(http.MethodPost, "/api/v1/strategies/pre-wod-advice", bytes.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusForbidden))
	})

	It("returns deterministic fallback advice when Gemini is not configured and evidence is complete", func() {
		router = newTestRouterWithAuthService(controllers.Config{})
		now := time.Now().UTC()
		workoutTime := now.Add(-10 * time.Hour)
		source := "session_ulid"

		// Add recent past session with reliable workout_at
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:       "WOD-20260901-01PASTSESSION0001",
			ProfileID:       profile.ID,
			Status:          "COMPLETED",
			AnalysisType:    db.AnalysisTypeWOD,
			SessionScore:    `{"intensity":85,"movements":{"Push Jerk":{"reps":30},"Thruster":{"reps":45}}}`,
			WorkoutAt:       &workoutTime,
			WorkoutAtSource: &source,
			CreatedAt:       workoutTime,
		})

		reqBody := []byte(fmt.Sprintf(`{"profile_id":%d,"wod_description":"21-15-9 Thrusters and Pull-ups","movements":["Thruster","Pull-up"]}`, profile.ID))
		req, _ := http.NewRequest(http.MethodPost, "/api/v1/strategies/pre-wod-advice", bytes.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer "+generateValidToken(user))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusOK))

		var resp controllers.PreWODAdviceResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
		Expect(resp.ProfileID).To(Equal(profile.ID))
		Expect(resp.EvidenceStatus).To(Equal("complete"))
		Expect(resp.MuscleReadiness).To(HaveLen(len(fatigue.AllMuscleGroups)))
		Expect(resp.OverallFatigueScore).NotTo(BeNil())
		Expect(*resp.OverallFatigueScore).To(BeNumerically(">", 0))
		Expect(resp.TargetRPE).NotTo(BeNil())
		Expect(resp.TargetRPE.Score).To(BeNumerically(">=", 1))
		Expect(resp.OverallSummary).NotTo(BeEmpty())
	})

	It("records strategy usage when Gemini fails to produce an answer", func() {
		now := time.Now().UTC().Add(-time.Hour)
		source := "session_ulid"
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{SessionID: "WOD-20260928-STRATEGYCOST", ProfileID: profile.ID, Status: "COMPLETED", WorkoutAt: &now, WorkoutAtSource: &source, SessionScore: `{"intensity":85,"movements":{"Push Jerk":{"reps":30},"Thruster":{"reps":45}}}`})
		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{APIKey: "test", HTTPClient: &http.Client{Transport: transport}})
		Expect(err).NotTo(HaveOccurred())
		transport.New("https://generativelanguage.googleapis.com").Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").Reply(200).Body([]byte(`{"usageMetadata":{"promptTokenCount":15,"thoughtsTokenCount":8,"totalTokenCount":23}}`))
		router = newTestRouterWithAuthService(controllers.Config{TextParser: client})
		req := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/strategies/pre-wod-advice", fmt.Sprintf(`{"profile_id":%d,"wod_description":"Fran"}`, profile.ID), &user)
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		Expect(resp.Code).To(Equal(http.StatusOK))
		var records []db.TokenUsage
		Expect(dbConn.Find(&records).Error).To(Succeed())
		Expect(records).To(HaveLen(1))
		Expect(records[0].ProfileID).To(Equal(profile.ID))
		Expect(records[0].TotalTokens).To(Equal(int64(23)))
		Expect(transport.Verify()).To(Succeed())
	})

	It("uses Gemini generated output when textParser is configured and evidence is complete", func() {
		mockGemini := &mockTextParser{
			response: `{
				"muscle_readiness": [
					{
						"group": "shoulders_push",
						"name_ko": "어깨 / 상체 밀기",
						"fatigue_score": 75,
						"state": "fatigued",
						"state_ko": "피로 주의",
						"note": "어깨 피로 누적"
					}
				],
				"target_rpe": {
					"score": 7,
					"label": "RPE 7 (조절된 페이스)",
					"pacing_strategy": "초반 페이스를 80%로 조절하세요."
				},
				"scaling_advice": [
					{
						"movement": "Thruster",
						"recommendation": "중량 조절 추천",
						"detail": "처방 무게의 80%로 조절 권장"
					}
				],
				"mobility_warmup": [
					{
						"title": "Thoracic Extension",
						"target_area": "Upper Back",
						"duration": "2분",
						"reason": "흉추 가동성 확보"
					}
				],
				"overall_summary": "어깨 피로에 주의하여 템포를 조절하세요."
			}`,
		}

		router = newTestRouterWithAuthService(controllers.Config{
			TextParser: mockGemini,
		})

		now := time.Now().UTC()
		workoutTime := now.Add(-10 * time.Hour)
		source := "session_ulid"
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:       "WOD-20260901-01PASTSESSION0002",
			ProfileID:       profile.ID,
			Status:          "COMPLETED",
			AnalysisType:    db.AnalysisTypeWOD,
			SessionScore:    `{"intensity":85,"movements":{"Push Jerk":{"reps":30},"Thruster":{"reps":45}}}`,
			WorkoutAt:       &workoutTime,
			WorkoutAtSource: &source,
			CreatedAt:       workoutTime,
		})

		reqBody := []byte(fmt.Sprintf(`{"profile_id":%d,"wod_description":"Fran","movements":["Thruster","Pull-up"]}`, profile.ID))
		req, _ := http.NewRequest(http.MethodPost, "/api/v1/strategies/pre-wod-advice", bytes.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer "+generateValidToken(user))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusOK))

		var resp controllers.PreWODAdviceResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
		Expect(resp.TargetRPE).NotTo(BeNil())
		Expect(resp.TargetRPE.Score).To(Equal(7))
		Expect(resp.ScalingAdvice).To(HaveLen(1))
		Expect(resp.ScalingAdvice[0].Movement).To(Equal("Thruster"))
		Expect(resp.OverallSummary).To(Equal("어깨 피로에 주의하여 템포를 조절하세요."))
	})

	It("enforces null TargetRPE and standard text when history has no sessions (no_history)", func() {
		router = newTestRouterWithAuthService(controllers.Config{})
		reqBody := []byte(fmt.Sprintf(`{"profile_id":%d,"wod_description":"Fran"}`, profile.ID))
		req, _ := http.NewRequest(http.MethodPost, "/api/v1/strategies/pre-wod-advice", bytes.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer "+generateValidToken(user))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusOK))

		var resp controllers.PreWODAdviceResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
		Expect(resp.EvidenceStatus).To(Equal("no_history"))
		Expect(resp.OverallFatigueScore).To(BeNil())
		Expect(resp.TargetRPE).To(BeNil())
		Expect(resp.AdviceCode).To(Equal("check_condition"))
		Expect(resp.OverallSummary).To(ContainSubstring("판단할 수 없습니다"))
		Expect(resp.EffortReflection).To(BeNil())
	})

	It("injects recent 3 WODs Effort, confirmed duration, movements, and verified v3 hybrid sensor summary without guessing missing values", func() {
		now := time.Now().UTC()
		source := "session_ulid"

		// Session 1 (most recent): manual Effort 9 + confirmed 8m15s duration + verified v3 hybrid sensor (82.0)
		t1 := now.Add(-12 * time.Hour)
		s1 := "WOD-20261024-01RECENTWOD001"
		effort9 := 9
		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:            s1,
			ProfileID:            profile.ID,
			WorkoutType:          "wod",
			WODEvaluationVersion: wodeval.Version,
			Effort:               &effort9,
		})
		start1, end1 := 10.0, 505.0 // 495s = 8m 15s
		score1, _ := json.Marshal(map[string]any{
			"evaluation_version": 1,
			"intensity":          80,
			"movements":          map[string]any{"Thruster": map[string]int{"form": 80}, "Pull-up": map[string]int{"form": 85}},
			"wod_start":          wodeval.Start{Seconds: &start1, EndSeconds: &end1, Status: "confirmed"},
		})
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:        s1,
			ProfileID:        profile.ID,
			Status:           "COMPLETED",
			AnalysisType:     db.AnalysisTypeWOD,
			SessionScore:     string(score1),
			WorkoutAt:        &t1,
			WorkoutAtSource:  &source,
			SensorState:      db.SensorStateCompleted,
			SensorVersion:    1,
			SensorProcessing: db.JSONDocument(`{"request_id":"req-1","target_generation":"77","calculation_inputs":{"calculation_version":3}}`),
			SensorSummary: db.JSONDocument(`{
				"version":1,
				"request_id":"req-1",
				"source_generation":"77",
				"calculation_version":3,
				"calculation_inputs":{"calibration_version":"bootstrap_chest_v1","enmo_rest_g":0.01,"enmo_ref_g":0.30},
				"quality":{"valid_hr":true,"is_complete":true},
				"metrics":{
					"hr":{"weighted_mean_bpm":158,"coverage":0.95,"valid_seconds":470},
					"hybrid":{
						"heart_intensity":0.82,
						"motion_intensity":0.82,
						"hybrid_intensity":82.0,
						"hybrid_load_au":5.4,
						"valid_hybrid_seconds":470,
						"valid_acc_seconds":470,
						"data_coverage":0.95,
						"calibration_version":"bootstrap_chest_v1",
						"algorithm_version":"hybrid-0.75-0.25-gamma2"
					}
				}
			}`),
		})

		// Session 2 (second recent): unrated Effort + unresolved wod_start -> must remain nil without guessing
		t2 := now.Add(-36 * time.Hour)
		s2 := "WOD-20261023-01RECENTWOD002"
		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:            s2,
			ProfileID:            profile.ID,
			WorkoutType:          "wod",
			WODEvaluationVersion: wodeval.Version,
		})
		score2, _ := json.Marshal(map[string]any{
			"evaluation_version": 1,
			"intensity":          65,
			"movements":          map[string]any{"Deadlift": map[string]int{"form": 85}},
			"wod_start":          wodeval.Start{Status: "unresolved"},
		})
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:       s2,
			ProfileID:       profile.ID,
			Status:          "COMPLETED",
			AnalysisType:    db.AnalysisTypeWOD,
			SessionScore:    string(score2),
			WorkoutAt:       &t2,
			WorkoutAtSource: &source,
		})

		// Warmup session must be excluded from recent WOD feedback list
		tWarm := now.Add(-6 * time.Hour)
		sWarm := "WARMUP-20261024-01WARMUP001"
		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:   sWarm,
			ProfileID:   profile.ID,
			WorkoutType: "warmup",
		})
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:       sWarm,
			ProfileID:       profile.ID,
			Status:          "COMPLETED",
			AnalysisType:    db.AnalysisTypeWOD,
			SessionScore:    `{"intensity":40,"movements":{"Air Squat":{"reps":20}}}`,
			WorkoutAt:       &tWarm,
			WorkoutAtSource: &source,
		})

		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		geminiPayload := `{"candidates":[{"content":{"parts":[{"text":"{\"target_rpe\":{\"score\":7,\"label\":\"RPE 7 (조절된 페이스)\",\"pacing_strategy\":\"초반 세트를 나누어 호흡을 안정시키세요.\"},\"effort_reflection_reason\":\"직전 Pull-up·Thruster WOD(8분 15초)를 Effort 9/10으로 소화했으므로 초반 오버페이스를 막기 위해 목표 RPE를 7로 낮췄습니다.\",\"scaling_advice\":[],\"mobility_warmup\":[],\"overall_summary\":\"최근 고강도 수행을 반영해 템포를 조절하세요.\"}"}]}}],"usageMetadata":{"promptTokenCount":50,"totalTokenCount":90}}`
		transport.New("https://generativelanguage.googleapis.com").
			Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			MatchBodyContains("자기보고 Effort 9/10").
			MatchBodyContains("수행시간 8분 15초").
			MatchBodyContains("하이브리드 활동강도 82/100").
			MatchBodyContains("자기보고 Effort 미입력 (추측 금지)").
			Reply(http.StatusOK).
			BodyString(geminiPayload)

		router = newTestRouterWithAuthService(controllers.Config{TextParser: client})
		req := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/strategies/pre-wod-advice", fmt.Sprintf(`{"profile_id":%d,"wod_description":"Cindy","movements":["Pull-up","Push-up","Air Squat"]}`, profile.ID), &user)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusOK))
		Expect(transport.Verify()).To(Succeed())

		var resp controllers.PreWODAdviceResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
		Expect(resp.EffortReflectionReason).To(BeEmpty())
		Expect(resp.EffortReflection).NotTo(BeNil())
		Expect(resp.EffortReflection.Applied).To(BeTrue())
		Expect(resp.EffortReflection.RatedCount).To(Equal(1))
		Expect(resp.EffortReflection.SensorCount).To(Equal(1))
		Expect(resp.EffortReflection.TotalRecent).To(Equal(2))
		Expect(resp.EffortReflection.Reason).To(ContainSubstring("Effort 9/10"))
		Expect(resp.EffortReflection.RecentWorkouts).To(HaveLen(2))
		Expect(resp.EffortReflection.RecentWorkouts[0].SessionID).To(Equal(s1))
		Expect(resp.EffortReflection.RecentWorkouts[0].DurationSeconds).To(HaveValue(Equal(495)))
		Expect(resp.EffortReflection.RecentWorkouts[0].Effort).To(HaveValue(Equal(9)))
		Expect(resp.EffortReflection.RecentWorkouts[0].HybridSensor).NotTo(BeNil())
		Expect(resp.EffortReflection.RecentWorkouts[0].HybridSensor.HybridIntensity).To(Equal(82.0))
		Expect(resp.EffortReflection.RecentWorkouts[1].SessionID).To(Equal(s2))
		Expect(resp.EffortReflection.RecentWorkouts[1].DurationSeconds).To(BeNil())
		Expect(resp.EffortReflection.RecentWorkouts[1].Effort).To(BeNil())
		Expect(resp.EffortReflection.RecentWorkouts[1].HybridSensor).To(BeNil())
	})

	It("caps TargetRPE at 6 when 6-muscle fatigue is >= 60 even if recent WOD had low Effort and low hybrid sensor intensity", func() {
		router = newTestRouterWithAuthService(controllers.Config{})
		now := time.Now().UTC()
		source := "session_ulid"

		for i := 0; i < 3; i++ {
			ts := now.Add(-time.Duration(i+1) * 2 * time.Hour)
			sid := fmt.Sprintf("WOD-20261025-01HEAVYFATIGUE%d", i)
			lowEffort := 3
			testhelpers.CreateSession(dbConn, &db.Session{
				SessionID:            sid,
				ProfileID:            profile.ID,
				WorkoutType:          "wod",
				WODEvaluationVersion: wodeval.Version,
				Effort:               &lowEffort,
			})
			testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
				SessionID:       sid,
				ProfileID:       profile.ID,
				Status:          "COMPLETED",
				AnalysisType:    db.AnalysisTypeWOD,
				SessionScore:    `{"intensity":100,"movements":{"Thruster":{"reps":45},"Deadlift":{"reps":45},"Pull-up":{"reps":45},"Burpee":{"reps":45}}}`,
				WorkoutAt:       &ts,
				WorkoutAtSource: &source,
			})
		}

		req := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/strategies/pre-wod-advice", fmt.Sprintf(`{"profile_id":%d,"wod_description":"Heavy DT"}`, profile.ID), &user)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusOK))

		var resp controllers.PreWODAdviceResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
		Expect(resp.OverallFatigueScore).NotTo(BeNil())
		Expect(*resp.OverallFatigueScore).To(BeNumerically(">=", 60))
		Expect(resp.TargetRPE).NotTo(BeNil())
		Expect(resp.TargetRPE.Score).To(BeNumerically("<=", 6))
		Expect(resp.EffortReflection).NotTo(BeNil())
		Expect(resp.EffortReflection.Applied).To(BeTrue())
		Expect(resp.EffortReflection.Reason).To(ContainSubstring("회복 완료로 단정하지 않고"))
	})
})

type countingTextParser struct {
	calls int
}

func (c *countingTextParser) ParseText(ctx context.Context, prompt string) (string, *gemini.TokenUsage, error) {
	c.calls++
	return `{}`, &gemini.TokenUsage{TotalTokens: 50}, nil
}

var _ = Describe("GET /api/v1/strategies/readiness", func() {
	var (
		router  *gin.Engine
		profile db.Profile
		user    db.User
	)

	BeforeEach(func() {
		ensureTestDB()
		testhelpers.CleanupDB(dbConn)
		testhelpers.FlushRedis()

		profile = testhelpers.CreateProfile(dbConn, &db.Profile{
			FitnessLevel: "intermediate",
		})
		Expect(dbConn.First(&user, profile.UserID).Error).NotTo(HaveOccurred())
	})

	It("returns 400 when profile_id query parameter is missing or invalid", func() {
		router = newTestRouterWithAuthService(controllers.Config{})
		req, _ := http.NewRequest(http.MethodGet, "/api/v1/strategies/readiness", nil)
		req.Header.Set("Authorization", "Bearer "+generateValidToken(user))
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusBadRequest))
	})

	It("returns 403 when user does not own the profile", func() {
		router = newTestRouterWithAuthService(controllers.Config{})
		otherUser := testhelpers.CreateUser(dbConn, &db.User{Username: "readiness-other-user"})
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/strategies/readiness?profile_id=%d", profile.ID), nil)
		req.Header.Set("Authorization", "Bearer "+generateValidToken(otherUser))
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusForbidden))
	})

	It("returns no_history state when profile has no completed workouts", func() {
		router = newTestRouterWithAuthService(controllers.Config{})
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/strategies/readiness?profile_id=%d", profile.ID), nil)
		req.Header.Set("Authorization", "Bearer "+generateValidToken(user))
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusOK))

		var resp controllers.ProfileReadinessResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
		Expect(resp.ProfileID).To(Equal(profile.ID))
		Expect(resp.EvidenceStatus).To(Equal("no_history"))
		Expect(resp.OverallFatigueScore).To(BeNil())
		Expect(resp.MuscleReadiness).To(BeEmpty())
	})

	It("returns 6-muscle readiness and recent workouts without calling Gemini", func() {
		parser := &countingTextParser{}
		router = newTestRouterWithAuthService(controllers.Config{
			TextParser: parser,
		})

		now := time.Now().UTC()
		workoutTime := now.Add(-6 * time.Hour)
		source := "session_ulid"
		sid := "WOD-20261027-01READINESSSESS001"
		effort := 8

		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:            sid,
			ProfileID:            profile.ID,
			WorkoutType:          "wod",
			WODEvaluationVersion: wodeval.Version,
			Effort:               &effort,
		})
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:       sid,
			ProfileID:       profile.ID,
			Status:          "COMPLETED",
			AnalysisType:    db.AnalysisTypeWOD,
			SessionScore:    `{"intensity":85,"movements":{"Thruster":{"reps":45},"Pull-up":{"reps":45}},"wod_start":{"seconds":10,"end_seconds":430,"status":"confirmed"}}`,
			WorkoutAt:       &workoutTime,
			WorkoutAtSource: &source,
			CreatedAt:       workoutTime,
		})

		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/strategies/readiness?profile_id=%d", profile.ID), nil)
		req.Header.Set("Authorization", "Bearer "+generateValidToken(user))
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusOK))
		Expect(parser.calls).To(Equal(0))

		var resp controllers.ProfileReadinessResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
		Expect(resp.ProfileID).To(Equal(profile.ID))
		Expect(resp.EvidenceStatus).To(Equal("complete"))
		Expect(resp.OverallFatigueScore).NotTo(BeNil())
		Expect(*resp.OverallFatigueScore).To(BeNumerically(">", 0))
		Expect(resp.MuscleReadiness).To(HaveLen(len(fatigue.AllMuscleGroups)))
		Expect(resp.LastWorkoutAt).NotTo(BeNil())
		Expect(resp.RecentWorkouts).To(HaveLen(1))
		Expect(resp.RecentWorkouts[0].SessionID).To(Equal(sid))
		Expect(resp.RecentWorkouts[0].Effort).To(HaveValue(Equal(8)))
	})

	It("includes partial-evidence WOD with confirmed performance_records and WARMUP via observation-based v3 loads", func() {
		router = newTestRouterWithAuthService(controllers.Config{})

		now := time.Now().UTC()
		wodTime := now.Add(-2 * time.Hour)
		warmupTime := now.Add(-3 * time.Hour)
		source := "session_ulid"

		wodSID := "WOD-20261209-01READINESSV3WOD01"
		scEvents := make([]activity.Observation, 0, 15)
		for i := 0; i < 15; i++ {
			scEvents = append(scEvents, activity.Observation{
				Movement: "Squat Clean", Unit: "reps", Start: float64(i * 3), End: float64(i*3 + 3),
				Complete: true, Evidence: fmt.Sprintf("rep %d", i+1),
			})
		}
		wodProg := workoutprogress.Build([]workoutprogress.Interval{
			{ID: "interval-1", Start: 0, End: 60, Activity: "exercise", Movement: "Squat Clean", RepEvents: scEvents},
		}, nil, "readiness-wod-src")
		wodProgRaw, err := json.Marshal(wodProg)
		Expect(err).NotTo(HaveOccurred())

		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:            wodSID,
			ProfileID:            profile.ID,
			WorkoutType:          "wod",
			WODEvaluationVersion: wodeval.Version,
		})
		wodAnalysis := testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:       wodSID,
			ProfileID:       profile.ID,
			Status:          "COMPLETED",
			AnalysisType:    db.AnalysisTypeWOD,
			WorkoutProgress: db.NullableJSONDocument(wodProgRaw),
			SessionScore:    `{"evaluation_version":1,"intensity":null,"movements":{"Squat Clean":{"form":82}}}`,
			WorkoutAt:       &wodTime,
			WorkoutAtSource: &source,
			CreatedAt:       wodTime,
		})
		testhelpers.CreatePerformanceRecord(dbConn, &db.PerformanceRecord{
			ProfileID:     profile.ID,
			AnalysisID:    wodAnalysis.ID,
			SessionID:     wodSID,
			IntervalID:    "interval-1",
			SourceVersion: wodProg.SourceVersion,
			Status:        "confirmed",
			Outcome:       "completed",
			Movement:      "Squat Clean",
			StartSecs:     0,
			EndSecs:       60,
			Reps:          workoutprogress.IntPtr(22),
			LoadKG:        workoutprogress.Float64Ptr(61.2),
			LoadValue:     workoutprogress.Float64Ptr(135),
			LoadUnit:      workoutprogress.StringPtr("lb"),
			LoadBasis:     workoutprogress.StringPtr("total"),
		})

		warmupSID := "WARMUP-20261209-01READINESSV3WM1"
		pcEvents := make([]activity.Observation, 0, 8)
		for i := 0; i < 8; i++ {
			pcEvents = append(pcEvents, activity.Observation{
				Movement: "Power Clean", Unit: "reps", Start: float64(i * 3), End: float64(i*3 + 3),
				Complete: true, Evidence: fmt.Sprintf("rep %d", i+1),
			})
		}
		warmupProg := workoutprogress.Build([]workoutprogress.Interval{
			{ID: "interval-1", Start: 0, End: 30, Activity: "exercise", Movement: "Power Clean", RepEvents: pcEvents},
			{ID: "interval-2", Start: 35, End: 52, Activity: "exercise", Movement: "Runner's Lunge", RepEvents: []activity.Observation{}},
		}, nil, "readiness-warmup-src")
		warmupProgRaw, err := json.Marshal(warmupProg)
		Expect(err).NotTo(HaveOccurred())

		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:   warmupSID,
			ProfileID:   profile.ID,
			WorkoutType: "warmup",
		})
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:       warmupSID,
			ProfileID:       profile.ID,
			Status:          "COMPLETED",
			AnalysisType:    db.AnalysisTypeWOD,
			WorkoutProgress: db.NullableJSONDocument(warmupProgRaw),
			SessionScore:    `{"intensity":0,"movements":{"Power Clean":{"form":92},"Runner's Lunge":{"form":90}}}`,
			WorkoutAt:       &warmupTime,
			WorkoutAtSource: &source,
			CreatedAt:       warmupTime,
		})

		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/strategies/readiness?profile_id=%d", profile.ID), nil)
		req.Header.Set("Authorization", "Bearer "+generateValidToken(user))
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusOK))

		var resp controllers.ProfileReadinessResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
		Expect(resp.EvidenceStatus).To(Equal("complete"))
		Expect(resp.Evidence.TotalSessions).To(Equal(2))
		Expect(resp.Evidence.ValidSessions).To(Equal(2))
		Expect(resp.Evidence.ExcludedSessions).To(Equal(0))
		Expect(resp.OverallFatigueScore).NotTo(BeNil())
		Expect(*resp.OverallFatigueScore).To(BeNumerically(">", 0))
		Expect(resp.MuscleReadiness).To(HaveLen(len(fatigue.AllMuscleGroups)))

		scores := make(map[string]int, len(resp.MuscleReadiness))
		for _, m := range resp.MuscleReadiness {
			scores[m.Group] = m.FatigueScore
		}
		Expect(scores[fatigue.GroupPosteriorChain]).To(BeNumerically(">", scores[fatigue.GroupUpperPullGrip]))
		Expect(scores[fatigue.GroupQuadsSquat]).To(BeNumerically(">", scores[fatigue.GroupUpperPullGrip]))
	})
})
