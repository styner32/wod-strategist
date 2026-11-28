package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/oklog/ulid/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/testhelpers"
)

var _ = Describe("parseObservedSignals", func() {
	It("preserves unevaluated physiology while retaining visible form and timing", func() {
		input := "```observed_signals\n" +
			`{"movement":"Power Clean","activity_state":"exercise","rep_count":3,"avg_cadence_s":2.5,"exertion_estimate":"unknown","form_issues_seen":["캐치 순간 팔꿈치가 아래쪽을 향함"],"fatigue_visually_established":false,"fatigue_evidence_types":[],"fatigue_evidence":[]}` + "\n```"
		var signals map[string]any
		Expect(json.Unmarshal([]byte(parseObservedSignals(input)), &signals)).To(Succeed())
		Expect(signals).To(HaveKeyWithValue("exertion_estimate", "unknown"))
		Expect(signals).To(HaveKeyWithValue("fatigue_visually_established", false))
		Expect(signals).To(HaveKeyWithValue("rep_count", float64(3)))
		Expect(signals).To(HaveKeyWithValue("avg_cadence_s", 2.5))
		Expect(signals["form_issues_seen"]).To(ContainElement("캐치 순간 팔꿈치가 아래쪽을 향함"))
		Expect(signals["fatigue_evidence_types"]).To(BeEmpty())
		Expect(signals["fatigue_evidence"]).To(BeEmpty())
	})

	It("extracts JSON from ```observed_signals block", func() {
		input := "코칭 피드백\n```observed_signals\n{\"movement\": \"Deadlift\", \"rep_count\": 5}\n```"
		result := parseObservedSignals(input)
		Expect(result).To(ContainSubstring(`"movement"`))
		Expect(result).To(ContainSubstring(`"Deadlift"`))
	})

	It("extracts JSON from ```json block containing movement key", func() {
		input := "코칭 피드백\n```json\n{\"movement\": \"Snatch\", \"rep_count\": 3, \"exertion_estimate\": \"high\", \"form_issues_seen\": []}\n```"
		result := parseObservedSignals(input)
		Expect(result).To(ContainSubstring(`"Snatch"`))
	})

	It("extracts JSON from bare ``` block containing movement key", func() {
		input := "코칭 피드백\n```\n{\"movement\": \"Squat\", \"rep_count\": 8, \"avg_cadence_s\": 2.5, \"exertion_estimate\": \"moderate\", \"form_issues_seen\": [\"knee_valgus\"]}\n```"
		result := parseObservedSignals(input)
		Expect(result).To(ContainSubstring(`"Squat"`))
	})

	It("returns {} when no block is present", func() {
		result := parseObservedSignals("just coaching text, nothing else")
		Expect(result).To(Equal("{}"))
	})

	It("returns {} when JSON is invalid", func() {
		input := "```observed_signals\n{invalid json\n```"
		result := parseObservedSignals(input)
		Expect(result).To(Equal("{}"))
	})

	It("clears fatigue from a walking signal", func() {
		input := "```observed_signals\n" +
			`{"movement":"Walking","activity_state":"walking","fatigue_visually_established":true,"fatigue_evidence_types":["rep_slowdown"],"fatigue_evidence":["slow walking"]}` +
			"\n```"
		result := parseObservedSignals(input)

		var signals map[string]any
		Expect(json.Unmarshal([]byte(result), &signals)).To(Succeed())
		Expect(signals["fatigue_visually_established"]).To(BeFalse())
	})
})

var _ = Describe("stripObservedSignals", func() {
	It("removes ```observed_signals block and leaves coaching text", func() {
		input := "엉덩이를 더 내려주세요.\n```observed_signals\n{\"movement\": \"Deadlift\", \"rep_count\": 5}\n```"
		result := stripObservedSignals(input)
		Expect(result).To(Equal("엉덩이를 더 내려주세요."))
	})

	It("removes ```json block containing movement key", func() {
		input := "좋은 자세입니다.\n```json\n{\"movement\": \"Snatch\", \"rep_count\": 3, \"exertion_estimate\": \"high\", \"form_issues_seen\": []}\n```"
		result := stripObservedSignals(input)
		Expect(result).To(Equal("좋은 자세입니다."))
	})

	It("leaves text unchanged when no block is present", func() {
		result := stripObservedSignals("just coaching text")
		Expect(result).To(Equal("just coaching text"))
	})
})

var _ = Describe("NewChunkAnalysisTask", func() {
	It("includes timing fields in the payload", func() {
		task, err := NewChunkAnalysisTask(
			"session-1",
			"gs://bucket/chunk.mp4",
			"wod",
			[]string{"Deadlift"},
			nil,
			7,
			10.5,
			20.5,
			0,
			"",
			0.85,
		)
		Expect(err).NotTo(HaveOccurred())

		var payload VideoAnalysisPayload
		Expect(json.Unmarshal(task.Payload(), &payload)).To(Succeed())
		Expect(payload.SessionID).To(Equal("session-1"))
		Expect(payload.StartSecs).To(Equal(10.5))
		Expect(payload.EndSecs).To(Equal(20.5))
		Expect(payload.Movements).To(Equal([]string{"Deadlift"}))
		Expect(payload.ProfileID).To(Equal(uint(7)))
		Expect(payload.WorkoutConfidence).To(Equal(0.85))
	})
})

var _ = Describe("HandleChunkAnalysisTask", func() {
	const (
		geminiBaseURL   = "https://generativelanguage.googleapis.com"
		geminiAPIKey    = "test-api-key"
		chunkAnalysis   = "[EXERCISE: Deadlift]\n엉덩이를 더 내려주세요. 코어가 흔들리고 있습니다."
		chunkNoExercise = "[NO_EXERCISE]"
	)

	var (
		dbConn           *gorm.DB
		storageTransport *testhelpers.MockTransport
		queueClient      *asynq.Client
		w                *Worker
		profileID        uint
		sessionID        string
		gcsURI           string
	)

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
					"name": "files/mock-chunk",
					"uri":  geminiBaseURL + "/files/mock-chunk",
				},
			})

		transport.New(geminiBaseURL).
			Get("/v1beta/files/mock-chunk").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).
			JSON(map[string]any{"name": "files/mock-chunk", "state": "ACTIVE"})

		transport.New(geminiBaseURL).
			Post("/v1beta/models/"+gemini.ModelHydrogen4+":generateContent").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"parts": []map[string]any{{"text": generateContentText}},
					},
				}},
			})

		transport.New(geminiBaseURL).
			Delete("/v1beta/files/mock-chunk").
			MatchHeader("X-Goog-Api-Key", geminiAPIKey).
			Reply(http.StatusOK).
			JSON(map[string]any{})

		return transport
	}

	BeforeEach(func() {
		var err error
		dbConn, err = testhelpers.InitDB()
		Expect(err).NotTo(HaveOccurred())
		testhelpers.CleanupDB(dbConn)

		storageTransport = testhelpers.NewMockTransport()
		storageClient, sErr := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(sErr).NotTo(HaveOccurred())

		queueClient = testhelpers.NewQueueClient()

		w = &Worker{
			DB:            dbConn,
			StorageClient: storageClient,
			GeminiClient:  nil,
			QueueClient:   queueClient,
			MediaRunner:   media.NewRunner(true, zap.NewNop()),
			BucketName:    "test-bucket",
			logger:        zap.NewNop(),
		}

		p := testhelpers.CreateProfile(dbConn, &db.Profile{})
		profileID = p.ID

		sessionID = "WOD-20261124-" + ulid.Make().String()
		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID: sessionID,
			ProfileID: profileID,
		})

		gcsURI = "gs://test-bucket/chunks/" + sessionID + "/chunk_001.mp4"
	})

	It("persists a COMPLETED ChunkAnalysisResult", func() {
		testhelpers.MockGCSDownload(storageTransport, gcsURI)
		transport := setupGeminiTransport(chunkAnalysis)

		task, err := NewChunkAnalysisTask(
			sessionID,
			gcsURI,
			WorkoutTypeWOD,
			[]string{"Deadlift"},
			nil,
			profileID,
			0.0, 10.0,
			0,
			"",
			0.75,
		)
		Expect(err).NotTo(HaveOccurred())

		Expect(w.HandleChunkAnalysisTask(context.Background(), task)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(5))

		var result db.ChunkAnalysisResult
		Expect(dbConn.Where("session_id = ?", sessionID).First(&result).Error).
			NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("COMPLETED"))
		// Exercise type is now detected from the model response, not from user input
		Expect(result.ExerciseType).To(Equal("Deadlift"))
		// Output should be stripped of the exercise tag
		Expect(result.Output).To(Equal("엉덩이를 더 내려주세요. 코어가 흔들리고 있습니다."))
		Expect(result.StartSecs).NotTo(BeNil())
		Expect(*result.StartSecs).To(BeNumerically("~", 0.0))
		Expect(result.EndSecs).NotTo(BeNil())
		Expect(*result.EndSecs).To(BeNumerically("~", 10.0))
		Expect(result.WorkoutConfidence).To(Equal(0.75))
	})

	It("returns an error and saves no record when Gemini returns empty candidates", func() {
		testhelpers.MockGCSDownload(storageTransport, gcsURI)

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
			Reply(http.StatusOK).
			Header("X-Goog-Upload-Url", geminiBaseURL+"/upload-session").
			JSON(map[string]any{})

		transport.New(geminiBaseURL).
			Post("/upload-session").
			Reply(http.StatusOK).
			Header("X-Goog-Upload-Status", "final").
			JSON(map[string]any{
				"file": map[string]any{
					"name": "files/mock-chunk",
					"uri":  geminiBaseURL + "/files/mock-chunk",
				},
			})

		transport.New(geminiBaseURL).
			Get("/v1beta/files/mock-chunk").
			Reply(http.StatusOK).
			JSON(map[string]any{"name": "files/mock-chunk", "state": "ACTIVE"})

		transport.New(geminiBaseURL).
			Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{"candidates": []map[string]any{}})

		// geminiFile IS set so defer delete runs
		transport.New(geminiBaseURL).
			Delete("/v1beta/files/mock-chunk").
			Reply(http.StatusOK).
			JSON(map[string]any{})

		task, err := NewChunkAnalysisTask(
			sessionID,
			gcsURI,
			WorkoutTypeWOD,
			nil, nil, profileID, 0, 10,
			0,
			"",
			0.0,
		)
		Expect(err).NotTo(HaveOccurred())

		err = w.HandleChunkAnalysisTask(context.Background(), task)
		Expect(err).To(HaveOccurred())
		Expect(transport.Verify()).To(Succeed())

		var count int64
		dbConn.Model(&db.ChunkAnalysisResult{}).Where("session_id = ?", sessionID).Count(&count)
		Expect(count).To(BeZero())
	})

	It("returns SkipRetry immediately when file path is not a GCS URI", func() {
		task, err := NewChunkAnalysisTask(
			sessionID,
			"/local/path/chunk.mp4",
			WorkoutTypeWOD,
			nil, nil, profileID, 0, 10,
			0,
			"",
			0.0,
		)
		Expect(err).NotTo(HaveOccurred())

		err = w.HandleChunkAnalysisTask(context.Background(), task)
		Expect(err).To(MatchError(ContainSubstring("invalid file path")))
	})

	It("marks chunk as FAILED and returns SkipRetry when retry count reaches 3", func() {
		task, err := NewChunkAnalysisTask(
			sessionID,
			gcsURI,
			WorkoutTypeWOD,
			nil, nil, profileID, 5.0, 15.0,
			0,
			"",
			0.75,
		)
		Expect(err).NotTo(HaveOccurred())

		ctx := WithRetryCount(context.Background(), 3)
		err = w.HandleChunkAnalysisTask(ctx, task)
		Expect(err).To(Equal(asynq.SkipRetry))

		var result db.ChunkAnalysisResult
		Expect(dbConn.Where("session_id = ? AND file_path = ?", sessionID, gcsURI).First(&result).Error).
			NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("FAILED"))
		Expect(result.Output).To(Equal("Chunk analysis failed after max retries."))
		Expect(result.WorkoutConfidence).To(Equal(0.75))
		Expect(result.StartSecs).NotTo(BeNil())
		Expect(*result.StartSecs).To(Equal(5.0))
		Expect(result.EndSecs).NotTo(BeNil())
		Expect(*result.EndSecs).To(Equal(15.0))
		Expect(w.HandleChunkAnalysisTask(ctx, task)).To(Equal(asynq.SkipRetry))
		var count int64
		Expect(dbConn.Model(&db.ChunkAnalysisResult{}).Where("session_id = ? AND file_path = ?", result.SessionID, result.FilePath).Count(&count).Error).To(Succeed())
		Expect(count).To(Equal(int64(1)))

	})

	It("removes the temporary chunk file when GCS download fails", func() {
		tmpDir := GinkgoT().TempDir()
		GinkgoT().Setenv("TMPDIR", tmpDir)

		storageTransport.New(testhelpers.GCSBaseURL).
			Get("/test-bucket/chunks/" + sessionID + "/chunk_001.mp4").
			Reply(http.StatusNotFound).
			BodyString("not found")

		task, err := NewChunkAnalysisTask(
			sessionID,
			gcsURI,
			WorkoutTypeWOD,
			nil, nil,
			profileID,
			0.0, 10.0,
			0,
			"",
			0.0,
		)
		Expect(err).NotTo(HaveOccurred())

		err = w.HandleChunkAnalysisTask(context.Background(), task)
		Expect(err).To(MatchError(ContainSubstring("failed to download chunk file from GCS")))
		Expect(storageTransport.Verify()).To(Succeed())

		matches, globErr := filepath.Glob(filepath.Join(tmpDir, "chunk-*.mp4"))
		Expect(globErr).NotTo(HaveOccurred())
		Expect(matches).To(BeEmpty())
	})

	It("downloads the pinned GCS generation when SourceGeneration is set", func() {
		storageTransport.New(testhelpers.GCSBaseURL).
			Get("/test-bucket/chunks/" + sessionID + "/chunk_001.mp4?generation=42").
			Reply(http.StatusOK).
			Body([]byte{0x00})
		transport := setupGeminiTransport(chunkAnalysis)

		raw, err := json.Marshal(VideoAnalysisPayload{
			SessionID:        sessionID,
			FilePath:         gcsURI,
			WorkoutType:      WorkoutTypeWOD,
			ProfileID:        profileID,
			StartSecs:        0,
			EndSecs:          10,
			SourceGeneration: 42,
		})
		Expect(err).NotTo(HaveOccurred())

		Expect(w.HandleChunkAnalysisTask(context.Background(), asynq.NewTask(TypeChunkAnalysis, raw))).To(Succeed())
		Expect(storageTransport.Verify()).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
	})

	It("resumes a completed live chunk without re-invoking GCS or Gemini", func() {
		w.ActivityCountingEnabled = true
		resumeSID := sessionID
		chunkURI := gcsURI
		start, end := 0.0, 10.0
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:            resumeSID,
			ProfileID:            profileID,
			FilePath:             chunkURI,
			Status:               "COMPLETED",
			StartSecs:            &start,
			EndSecs:              &end,
			MovementObservations: liveTestObservations(1, 3),
		})

		raw, err := json.Marshal(VideoAnalysisPayload{
			SessionID:   resumeSID,
			FilePath:    chunkURI,
			WorkoutType: WorkoutTypeWOD,
			ProfileID:   profileID,
			StartSecs:   start,
			EndSecs:     end,
		})
		Expect(err).NotTo(HaveOccurred())

		Expect(w.HandleChunkAnalysisTask(context.Background(), asynq.NewTask(TypeChunkAnalysis, raw))).To(Succeed())
		Expect(storageTransport.Requests()).To(BeEmpty())

		var reloaded db.Session
		Expect(dbConn.Where("session_id = ? AND profile_id = ?", resumeSID, profileID).First(&reloaded).Error).To(Succeed())
		Expect(strings.TrimSpace(string(reloaded.ActivitySummary))).NotTo(BeEmpty())
		Expect(strings.TrimSpace(string(reloaded.ActivitySummary))).NotTo(Equal("null"))
	})
})
