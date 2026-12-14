package video_analysis

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	chunkTestGeminiBaseURL = "https://generativelanguage.googleapis.com"
	chunkTestGeminiAPIKey  = "test-api-key"
)

func newTestChunkGeminiClient(transport http.RoundTripper) *gemini.Client {
	client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
		APIKey:       chunkTestGeminiAPIKey,
		BaseURL:      chunkTestGeminiBaseURL,
		HTTPClient:   &http.Client{Transport: transport},
		PollInterval: time.Millisecond,
		Sleep:        func(time.Duration) {},
	})
	Expect(err).NotTo(HaveOccurred())
	return client
}

func mockChunkGeminiFlow(transport *testhelpers.MockTransport, fileID, text string, totalTokens int) {
	fileName := "files/" + fileID
	transport.New(chunkTestGeminiBaseURL).
		Post("/upload/v1beta/files").
		MatchHeader("X-Goog-Api-Key", chunkTestGeminiAPIKey).
		Reply(http.StatusOK).
		Header("X-Goog-Upload-Url", chunkTestGeminiBaseURL+"/upload-session-"+fileID).
		JSON(map[string]any{})

	transport.New(chunkTestGeminiBaseURL).
		Post("/upload-session-"+fileID).
		MatchHeader("X-Goog-Api-Key", chunkTestGeminiAPIKey).
		Reply(http.StatusOK).
		Header("X-Goog-Upload-Status", "final").
		JSON(map[string]any{
			"file": map[string]any{
				"name": fileName,
				"uri":  chunkTestGeminiBaseURL + "/" + fileName,
			},
		})

	transport.New(chunkTestGeminiBaseURL).
		Get("/v1beta/"+fileName).
		MatchHeader("X-Goog-Api-Key", chunkTestGeminiAPIKey).
		Reply(http.StatusOK).
		JSON(map[string]any{"name": fileName, "state": "ACTIVE"})

	respPayload := map[string]any{
		"candidates": []map[string]any{{
			"content": map[string]any{
				"parts": []map[string]any{{"text": text}},
			},
		}},
	}
	if totalTokens > 0 {
		respPayload["usageMetadata"] = map[string]any{
			"promptTokenCount":     totalTokens / 2,
			"candidatesTokenCount": totalTokens - (totalTokens / 2),
			"totalTokenCount":      totalTokens,
		}
	}

	transport.New(chunkTestGeminiBaseURL).
		Post("/v1beta/models/"+gemini.ModelHydrogen4+":generateContent").
		MatchHeader("X-Goog-Api-Key", chunkTestGeminiAPIKey).
		Reply(http.StatusOK).
		JSON(respPayload)

	transport.New(chunkTestGeminiBaseURL).
		Delete("/v1beta/"+fileName).
		MatchHeader("X-Goog-Api-Key", chunkTestGeminiAPIKey).
		Reply(http.StatusOK).
		JSON(map[string]any{})
}

func decodeLastGenerateContentBody(transport *testhelpers.MockTransport) map[string]any {
	var body []byte
	for _, r := range transport.Requests() {
		if strings.Contains(r.URL, ":generateContent") {
			body = r.Body
		}
	}
	Expect(body).NotTo(BeEmpty())
	var payload map[string]any
	Expect(json.Unmarshal(body, &payload)).To(Succeed())
	return payload
}

var _ = Describe("ValidateChunkData", func() {
	var (
		ctx      context.Context
		database *gorm.DB
		profile  db.Profile
		other    db.Profile
		sess     db.Session
	)

	BeforeEach(func() {
		ctx = context.Background()
		database = ensureVideoAnalysisTestDB()
		testhelpers.CleanupDB(database)
		profile = testhelpers.CreateProfile(database, &db.Profile{Name: "Athlete"})
		other = testhelpers.CreateProfile(database, &db.Profile{Name: "Other"})
		sess = testhelpers.CreateSession(database, &db.Session{
			SessionID:   "WOD-20261201-01VAVALIDATESESS000000001",
			ProfileID:   profile.ID,
			WorkoutType: "wod",
		})
	})

	It("rejects invalid file paths, missing entities, and profile mismatches, and returns valid records", func() {
		_, _, err := ValidateChunkData(ctx, database, profile.ID, sess.SessionID, "/local/chunk.mp4")
		Expect(err).To(MatchError(ErrInvalidFilePath))

		_, _, err = ValidateChunkData(ctx, database, profile.ID+9999, sess.SessionID, "gs://b/videos/1/s/c.mp4")
		Expect(err).To(MatchError(ErrProfileNotFound))

		_, _, err = ValidateChunkData(ctx, database, profile.ID, "WOD-20261201-01VAMISSINGSESS000000001", "gs://b/videos/1/s/c.mp4")
		Expect(err).To(MatchError(ErrSessionNotFound))

		_, _, err = ValidateChunkData(ctx, database, other.ID, sess.SessionID, "gs://b/videos/1/s/c.mp4")
		Expect(err).To(MatchError(ErrInvalidSessionProfile))

		gotProfile, gotSess, err := ValidateChunkData(ctx, database, profile.ID, sess.SessionID, "gs://b/videos/1/s/c.mp4")
		Expect(err).NotTo(HaveOccurred())
		Expect(gotProfile.ID).To(Equal(profile.ID))
		Expect(gotSess.SessionID).To(Equal(sess.SessionID))
	})
})

var _ = Describe("AnalyzeChunkVideo", func() {
	var (
		ctx      context.Context
		database *gorm.DB
		profile  db.Profile
		sess     db.Session
		runner   *media.Runner
	)

	BeforeEach(func() {
		ctx = context.Background()
		database = ensureVideoAnalysisTestDB()
		testhelpers.CleanupDB(database)
		profile = testhelpers.CreateProfile(database, &db.Profile{Name: "Athlete", FitnessLevel: "intermediate"})
		sess = testhelpers.CreateSession(database, &db.Session{
			SessionID:   "WOD-20261201-01VAANALYZESESS0000000001",
			ProfileID:   profile.ID,
			WorkoutType: "wod",
		})
		runner = media.NewRunner(false, zap.NewNop())
	})

	It("returns wrapped download errors without invoking Gemini", func() {
		storageTransport := testhelpers.NewMockTransport()
		storageTransport.New(testhelpers.GCSBaseURL).
			Get("/test-bucket/missing.mp4?generation=42").
			Reply(http.StatusNotFound).
			BodyString("not found")
		storageClient, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(err).NotTo(HaveOccurred())

		geminiTransport := testhelpers.NewMockTransport()
		gemClient := newTestChunkGeminiClient(geminiTransport)
		localPath := filepath.Join(GinkgoT().TempDir(), "chunk.mp4")

		_, _, _, err = AnalyzeChunkVideo(ctx, database, runner, storageClient, gemClient, &profile, &sess, localPath, "gs://test-bucket/missing.mp4", 42, 0, 0, ChunkAnalysisOptions{})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to download chunk file from GCS"))
		Expect(storageTransport.Verify()).To(Succeed())
		Expect(geminiTransport.Requests()).To(BeEmpty())
	})

	It("uses AnalyzeChunkVideo without prior refs, cleans up geminiFile, and tolerates motion probe failure on non-video bytes", func() {
		gcsURI := "gs://test-bucket/videos/chunk_000.mp4"
		storageTransport := testhelpers.NewMockTransport()
		storageTransport.New(testhelpers.GCSBaseURL).
			Get("/test-bucket/videos/chunk_000.mp4?generation=7").
			Reply(http.StatusOK).
			BodyString("not-a-real-mp4")
		storageClient, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(err).NotTo(HaveOccurred())

		geminiTransport := testhelpers.NewMockTransport()
		mockChunkGeminiFlow(geminiTransport, "gemini-chunk-000", "[EXERCISE: Air Squat]\n무릎 정렬이 좋습니다.", 120)
		gemClient := newTestChunkGeminiClient(geminiTransport)
		localPath := filepath.Join(GinkgoT().TempDir(), "chunk.mp4")

		analysis, motionScore, usage, err := AnalyzeChunkVideo(ctx, database, runner, storageClient, gemClient, &profile, &sess, localPath, gcsURI, 7, 0, 145, ChunkAnalysisOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(analysis).To(ContainSubstring("Air Squat"))
		Expect(motionScore).To(BeNil())
		Expect(usage).NotTo(BeNil())
		Expect(usage.TotalTokens).To(Equal(int32(120)))
		Expect(storageTransport.Verify()).To(Succeed())
		Expect(geminiTransport.Verify()).To(Succeed())

		reqBody := decodeLastGenerateContentBody(geminiTransport)
		contents := reqBody["contents"].([]any)
		parts := contents[0].(map[string]any)["parts"].([]any)
		for _, rawPart := range parts {
			Expect(rawPart.(map[string]any)).NotTo(HaveKey("inlineData"))
		}
	})

	It("returns ErrChunkAnalysisEmpty and deletes geminiFile when Gemini returns empty or whitespace output", func() {
		for _, emptyText := range []string{"", "  \n\t "} {
			gcsURI := "gs://test-bucket/videos/chunk_empty.mp4"
			storageTransport := testhelpers.NewMockTransport()
			testhelpers.MockGCSDownloadWithBody(storageTransport, gcsURI, []byte("not-a-real-mp4"))
			storageClient, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
			Expect(err).NotTo(HaveOccurred())

			geminiTransport := testhelpers.NewMockTransport()
			mockChunkGeminiFlow(geminiTransport, "gemini-empty", emptyText, 10)
			gemClient := newTestChunkGeminiClient(geminiTransport)
			localPath := filepath.Join(GinkgoT().TempDir(), "chunk.mp4")

			_, _, usage, err := AnalyzeChunkVideo(ctx, database, runner, storageClient, gemClient, &profile, &sess, localPath, gcsURI, 0, 0, 0, ChunkAnalysisOptions{})
			Expect(errors.Is(err, ErrChunkAnalysisEmpty)).To(BeTrue())
			Expect(usage).NotTo(BeNil())
			Expect(storageTransport.Verify()).To(Succeed())
			Expect(geminiTransport.Verify()).To(Succeed())
		}
	})

	It("attaches prior tracking reference images to AnalyzeChunkVideo when continuity is enabled", func() {
		refObj := "videos/1/s/tracking/ref_0.jpg"
		cuesRaw, err := json.Marshal(TargetPersonOutput{
			MatchedCues:    []string{"black hoodie"},
			Confidence:     0.94,
			FrameRegion:    "center",
			Station:        "barbell",
			ReferenceImage: refObj,
		})
		Expect(err).NotTo(HaveOccurred())

		start0, end0 := 0.0, 10.0
		testhelpers.CreateChunkAnalysisResult(database, &db.ChunkAnalysisResult{
			SessionID:        sess.SessionID,
			ProfileID:        profile.ID,
			FilePath:         "gs://test-bucket/videos/chunk_000.mp4",
			Status:           "COMPLETED",
			ExerciseType:     "Deadlift",
			StartSecs:        &start0,
			EndSecs:          &end0,
			TargetConfidence: 0.94,
			TargetCues:       string(cuesRaw),
		})

		chunkURI := "gs://test-bucket/videos/chunk_010.mp4"
		storageTransport := testhelpers.NewMockTransport()
		storageTransport.New(testhelpers.GCSBaseURL).
			Get("/test-bucket/videos/chunk_010.mp4?generation=11").
			Reply(http.StatusOK).
			BodyString("not-a-real-mp4")
		testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+refObj, []byte("jpeg-ref-bytes"))
		storageClient, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(err).NotTo(HaveOccurred())

		geminiTransport := testhelpers.NewMockTransport()
		mockChunkGeminiFlow(geminiTransport, "gemini-chunk-010", "[EXERCISE: Deadlift]\n좋은 유지입니다.", 80)
		gemClient := newTestChunkGeminiClient(geminiTransport)
		localPath := filepath.Join(GinkgoT().TempDir(), "chunk_010.mp4")

		analysis, _, _, err := AnalyzeChunkVideo(ctx, database, runner, storageClient, gemClient, &profile, &sess, localPath, chunkURI, 11, 10.0, 0, ChunkAnalysisOptions{
			TrackingContinuityEnabled: true,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(analysis).To(ContainSubstring("Deadlift"))
		Expect(storageTransport.Verify()).To(Succeed())
		Expect(geminiTransport.Verify()).To(Succeed())

		reqBody := decodeLastGenerateContentBody(geminiTransport)
		contents := reqBody["contents"].([]any)
		parts := contents[0].(map[string]any)["parts"].([]any)
		Expect(parts).To(HaveLen(3))
		Expect(parts[0].(map[string]any)).To(HaveKey("fileData"))
		inline := parts[1].(map[string]any)["inlineData"].(map[string]any)
		Expect(inline["data"]).To(Equal(base64.StdEncoding.EncodeToString([]byte("jpeg-ref-bytes"))))
	})

	It("attaches the default structured response schema to the Gemini context", func() {
		gcsURI := "gs://test-bucket/videos/chunk_schema_default.mp4"
		storageTransport := testhelpers.NewMockTransport()
		storageTransport.New(testhelpers.GCSBaseURL).
			Get("/test-bucket/videos/chunk_schema_default.mp4?generation=1").
			Reply(http.StatusOK).
			BodyString("not-a-real-mp4")
		storageClient, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(err).NotTo(HaveOccurred())

		geminiTransport := testhelpers.NewMockTransport()
		mockChunkGeminiFlow(geminiTransport, "gemini-chunk-schema", `{"has_exercise":true,"exercise_type":"Air Squat","coaching_feedback":"좋습니다."}`, 50)
		gemClient := newTestChunkGeminiClient(geminiTransport)
		localPath := filepath.Join(GinkgoT().TempDir(), "chunk_schema.mp4")

		_, _, _, err = AnalyzeChunkVideo(ctx, database, runner, storageClient, gemClient, &profile, &sess, localPath, gcsURI, 1, 0, 0, ChunkAnalysisOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(storageTransport.Verify()).To(Succeed())
		Expect(geminiTransport.Verify()).To(Succeed())

		reqBody := decodeLastGenerateContentBody(geminiTransport)
		genCfg := reqBody["generationConfig"].(map[string]any)
		Expect(genCfg["responseMimeType"]).To(Equal("application/json"))
		Expect(genCfg["maxOutputTokens"]).To(BeNumerically("==", ChunkMaxOutputTokens))
		schema := genCfg["responseSchema"].(map[string]any)
		props := schema["properties"].(map[string]any)
		Expect(props).To(HaveKey("has_exercise"))
		Expect(props).To(HaveKey("observed_signals"))
		Expect(props).To(HaveKey("target_person"))
		Expect(props).NotTo(HaveKey("capture_assessment"))
		Expect(props).NotTo(HaveKey("movement_observations"))
		targetProps := props["target_person"].(map[string]any)["properties"].(map[string]any)
		Expect(targetProps).NotTo(HaveKey("boxes"))
	})

	It("attaches feature-gated response schema sections and reference images to AnalyzeChunkVideo when options are enabled", func() {
		refObj := "videos/1/s/tracking/ref_schema_0.jpg"
		cuesRaw, err := json.Marshal(TargetPersonOutput{
			MatchedCues:    []string{"black hoodie"},
			Confidence:     0.94,
			FrameRegion:    "center",
			Station:        "barbell",
			ReferenceImage: refObj,
		})
		Expect(err).NotTo(HaveOccurred())

		start0, end0 := 0.0, 10.0
		testhelpers.CreateChunkAnalysisResult(database, &db.ChunkAnalysisResult{
			SessionID:        sess.SessionID,
			ProfileID:        profile.ID,
			FilePath:         "gs://test-bucket/videos/chunk_000.mp4",
			Status:           "COMPLETED",
			ExerciseType:     "Deadlift",
			StartSecs:        &start0,
			EndSecs:          &end0,
			TargetConfidence: 0.94,
			TargetCues:       string(cuesRaw),
		})

		chunkURI := "gs://test-bucket/videos/chunk_010_schema.mp4"
		storageTransport := testhelpers.NewMockTransport()
		storageTransport.New(testhelpers.GCSBaseURL).
			Get("/test-bucket/videos/chunk_010_schema.mp4?generation=11").
			Reply(http.StatusOK).
			BodyString("not-a-real-mp4")
		testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+refObj, []byte("jpeg-ref-bytes"))
		storageClient, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(err).NotTo(HaveOccurred())

		geminiTransport := testhelpers.NewMockTransport()
		mockChunkGeminiFlow(geminiTransport, "gemini-chunk-010-schema", `{"has_exercise":true,"exercise_type":"Deadlift","coaching_feedback":"좋습니다."}`, 90)
		gemClient := newTestChunkGeminiClient(geminiTransport)
		localPath := filepath.Join(GinkgoT().TempDir(), "chunk_010_schema.mp4")

		_, _, _, err = AnalyzeChunkVideo(ctx, database, runner, storageClient, gemClient, &profile, &sess, localPath, chunkURI, 11, 10.0, 0, ChunkAnalysisOptions{
			TrackingContinuityEnabled: true,
			CaptureFeedbackEnabled:    true,
			ActivityCountingEnabled:   true,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(storageTransport.Verify()).To(Succeed())
		Expect(geminiTransport.Verify()).To(Succeed())

		reqBody := decodeLastGenerateContentBody(geminiTransport)
		contents := reqBody["contents"].([]any)
		parts := contents[0].(map[string]any)["parts"].([]any)
		Expect(parts).To(HaveLen(3))
		inline := parts[1].(map[string]any)["inlineData"].(map[string]any)
		Expect(inline["data"]).To(Equal(base64.StdEncoding.EncodeToString([]byte("jpeg-ref-bytes"))))

		genCfg := reqBody["generationConfig"].(map[string]any)
		Expect(genCfg["maxOutputTokens"]).To(BeNumerically("==", ChunkMaxOutputTokens))
		schema := genCfg["responseSchema"].(map[string]any)
		props := schema["properties"].(map[string]any)
		Expect(props).To(HaveKey("capture_assessment"))
		Expect(props).To(HaveKey("movement_observations"))
		targetProps := props["target_person"].(map[string]any)["properties"].(map[string]any)
		Expect(targetProps).To(HaveKey("boxes"))
	})
})

var _ = Describe("buildChunkPromptInput", func() {
	It("decodes hints, injuries, profile summary, and prior traveling movement", func() {
		injuries := "right shoulder"
		male := "male"
		profile := &db.Profile{
			Gender:       &male,
			FitnessLevel: "advanced",
		}
		sess := &db.Session{
			SessionID:      "WOD-20261201-01VAPROMPTINPUT00000001",
			WorkoutType:    "wod",
			WODDescription: "For Time: 21-15-9",
			MovementHints:  db.JSONDocument(`[" Thruster ", "thruster", "Pull-up"]`),
		}
		profile.Injuries = &injuries

		in := buildChunkPromptInput(
			context.Background(),
			nil,
			profile,
			sess,
			[]db.ChunkAnalysisResult{{ID: 1, ExerciseType: "Walking Lunge"}},
			162,
			ChunkAnalysisOptions{
				TrackingContinuityEnabled: true,
				CaptureFeedbackEnabled:    true,
				ActivityCountingEnabled:   true,
			},
			"\nTRACKING",
		)

		Expect(in.MovementHints).To(Equal([]string{"Thruster", "Pull-up"}))
		Expect(in.Injuries).To(Equal([]string{"right shoulder"}))
		Expect(in.PersonalProfile).To(Equal("성별: 남, 피트니스 레벨: 고급"))
		Expect(in.HasPriorTravelingMovement).To(BeTrue())
		Expect(in.HeartRateBPM).To(Equal(162))
		Expect(in.TrackingPrompt).To(Equal("\nTRACKING"))
	})
})
