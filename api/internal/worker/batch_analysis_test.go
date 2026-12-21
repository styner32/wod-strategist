package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/config"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/openai"
	"github.com/wod-strategist/api/internal/storage"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/workoutprogress"
	"go.uber.org/zap"
	"google.golang.org/genai"
	"gorm.io/gorm"
)

var _ = Describe("partitionActivityReviewBatchItems", func() {
	It("splits indices respecting both maxRawBytes and maxItems", func() {
		sizes := []int{3_000_000, 3_000_000, 3_000_000, 9_500_000, 1_000_000, 1_000_000, 1_000_000}
		groups := partitionActivityReviewBatchItems(len(sizes), func(i int) int { return sizes[i] }, 8*1024*1024, 2)
		Expect(groups).To(Equal([][]int{
			{0, 1},
			{2},
			{3},
			{4, 5},
			{6},
		}))
	})

	It("packs two 5 MiB windows into one sub-batch and splits three 5 MiB windows under activityReviewBatchMaxRawBytes", func() {
		twoFiveMiB := []int{5 * 1024 * 1024, 5 * 1024 * 1024}
		Expect(partitionActivityReviewBatchItems(len(twoFiveMiB), func(i int) int { return twoFiveMiB[i] }, activityReviewBatchMaxRawBytes, activityReviewBatchMaxItems)).To(Equal([][]int{
			{0, 1},
		}))

		threeFiveMiB := []int{5 * 1024 * 1024, 5 * 1024 * 1024, 5 * 1024 * 1024}
		Expect(partitionActivityReviewBatchItems(len(threeFiveMiB), func(i int) int { return threeFiveMiB[i] }, activityReviewBatchMaxRawBytes, activityReviewBatchMaxItems)).To(Equal([][]int{
			{0, 1},
			{2},
		}))
	})

	It("returns nil when item count is non-positive", func() {
		Expect(partitionActivityReviewBatchItems(0, func(int) int { return 1 }, 100, 10)).To(BeNil())
	})
})

var _ = Describe("partitionInlineBatchIndices", func() {
	It("splits sub-batches by maxRawBytes and maxItems while routing oversized items to sync", func() {
		sizes := []int{5_000_000, 15_000_000, 5_000_000, 9_500_000, 1_000_000, 1_000_000, 1_000_000}
		batches, oversized := partitionInlineBatchIndices(sizes, 8*1024*1024, 14*1024*1024, 2)
		Expect(oversized).To(Equal([]int{1}))
		Expect(batches).To(Equal([][]int{
			{0},
			{2},
			{3},
			{4, 5},
			{6},
		}))
	})

	It("returns nil batches when every item exceeds maxSingleRawBytes", func() {
		batches, oversized := partitionInlineBatchIndices([]int{16_000_000, 15_000_000}, 8*1024*1024, 14*1024*1024, 10)
		Expect(batches).To(BeNil())
		Expect(oversized).To(Equal([]int{0, 1}))
	})
})

var _ = Describe("Batch API task gating and timeout", func() {
	It("gates segment and frame-grid batch clients per task and preserves gating through scopedSessionWorker", func() {
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey: "test-key",
		})
		Expect(err).NotTo(HaveOccurred())

		baseWorker := &Worker{
			GeminiClient:       client,
			GeminiBatchEnabled: true,
		}
		_, segOK := baseWorker.segmentBatchClient()
		_, fgOK := baseWorker.frameGridBatchClient()
		Expect(segOK).To(BeTrue())
		Expect(fgOK).To(BeTrue())

		// Master switch disabled -> both off regardless of allow-list.
		disabledWorker := &Worker{
			GeminiClient:            client,
			GeminiBatchEnabled:      false,
			GeminiBatchEnabledTasks: map[string]bool{GeminiBatchTaskVideoSegment: true, GeminiBatchTaskActivityReview: true},
		}
		_, segOK = disabledWorker.segmentBatchClient()
		_, fgOK = disabledWorker.frameGridBatchClient()
		Expect(segOK).To(BeFalse())
		Expect(fgOK).To(BeFalse())

		// Only video:segment enabled (preserved across scopedSessionWorker).
		segOnlyWorker := (&Worker{
			GeminiClient:            client,
			GeminiBatchEnabled:      true,
			GeminiBatchEnabledTasks: map[string]bool{GeminiBatchTaskVideoSegment: true},
		}).scopedSessionWorker(context.Background())
		_, segOK = segOnlyWorker.segmentBatchClient()
		_, fgOK = segOnlyWorker.frameGridBatchClient()
		Expect(segOK).To(BeTrue())
		Expect(fgOK).To(BeFalse())

		// Only activity:review enabled (preserved across scopedSessionWorker).
		actOnlyWorker := (&Worker{
			GeminiClient:            client,
			GeminiBatchEnabled:      true,
			GeminiBatchEnabledTasks: map[string]bool{GeminiBatchTaskActivityReview: true},
		}).scopedSessionWorker(context.Background())
		_, segOK = actOnlyWorker.segmentBatchClient()
		_, fgOK = actOnlyWorker.frameGridBatchClient()
		Expect(segOK).To(BeFalse())
		Expect(fgOK).To(BeTrue())

		// Empty non-nil map ("none") -> both disabled.
		noneWorker := &Worker{
			GeminiClient:            client,
			GeminiBatchEnabled:      true,
			GeminiBatchEnabledTasks: map[string]bool{},
		}
		_, segOK = noneWorker.segmentBatchClient()
		_, fgOK = noneWorker.frameGridBatchClient()
		Expect(segOK).To(BeFalse())
		Expect(fgOK).To(BeFalse())
	})

	It("bypasses Gemini frame-grid batch when OpenAI Frame-Grid is enabled for activity:review while keeping batch polling active", func() {
		gemClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey: "test-key",
		})
		Expect(err).NotTo(HaveOccurred())

		oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
			APIKey: "sk-test",
		})
		Expect(err).NotTo(HaveOccurred())

		switchedWorker := (&Worker{
			GeminiClient:         gemClient,
			OpenAIClient:         oaClient,
			GeminiBatchEnabled:   true,
			OpenAIFrameGridTasks: map[string]bool{config.OpenAIFrameGridTaskActivityReview: true},
		}).scopedSessionWorker(context.Background())
		_, segOK := switchedWorker.segmentBatchClient()
		_, fgOK := switchedWorker.frameGridBatchClient()
		_, pollOK := switchedWorker.activityReviewBatchPoller()
		Expect(segOK).To(BeTrue())
		Expect(fgOK).To(BeFalse())
		Expect(pollOK).To(BeTrue())

		// Without an active OpenAIClient, Gemini Batch stays enabled.
		noOpenAIWorker := &Worker{
			GeminiClient:         gemClient,
			GeminiBatchEnabled:   true,
			OpenAIFrameGridTasks: map[string]bool{config.OpenAIFrameGridTaskActivityReview: true},
		}
		_, fgNoOA := noOpenAIWorker.frameGridBatchClient()
		Expect(fgNoOA).To(BeTrue())
	})

	It("defaults geminiBatchTimeout to 20m and honours explicit positive durations", func() {
		Expect((&Worker{}).geminiBatchTimeout()).To(Equal(20 * time.Minute))
		Expect((&Worker{GeminiBatchTimeout: 10 * time.Minute}).geminiBatchTimeout()).To(Equal(10 * time.Minute))
	})

	It("caps Pass 2 batch timeout with fallback headroom and splits across remaining groups", func() {
		ctx15m, cancel15 := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel15()
		d, ok := pass2BatchTimeout(ctx15m, 20*time.Minute, 1)
		Expect(ok).To(BeTrue())
		Expect(d).To(BeNumerically(">", 4*time.Minute))
		Expect(d).To(BeNumerically("<=", 5*time.Minute))

		dSplit, ok := pass2BatchTimeout(ctx15m, 20*time.Minute, 2)
		Expect(ok).To(BeTrue())
		Expect(dSplit).To(BeNumerically("<=", 2*time.Minute+31*time.Second))

		ctx9m, cancel9 := context.WithTimeout(context.Background(), 9*time.Minute)
		defer cancel9()
		_, ok = pass2BatchTimeout(ctx9m, 20*time.Minute, 1)
		Expect(ok).To(BeFalse())
	})

	It("packs 12 small Pass 2 segments into one batch under videoSegmentBatchMaxItems and computes remaining parallel waves", func() {
		Expect(videoSegmentBatchMaxItems).To(Equal(25))
		Expect(maxConcurrentPass2Batches).To(Equal(4))

		sizes := make([]int, 12)
		for i := range sizes {
			sizes[i] = 200 * 1024
		}
		batches, oversized := partitionInlineBatchIndices(
			sizes,
			videoSegmentBatchMaxRawBytes,
			videoSegmentBatchMaxSingleRawBytes,
			videoSegmentBatchMaxItems,
		)
		Expect(oversized).To(BeEmpty())
		Expect(batches).To(HaveLen(1))
		Expect(batches[0]).To(HaveLen(12))

		for idx := 0; idx < 4; idx++ {
			Expect(pass2BatchRemainingWaves(idx, 4, 4)).To(Equal(1))
		}
		Expect(pass2BatchRemainingWaves(0, 5, 4)).To(Equal(2))
		Expect(pass2BatchRemainingWaves(3, 5, 4)).To(Equal(2))
		Expect(pass2BatchRemainingWaves(4, 5, 4)).To(Equal(1))

		Expect(pass2BatchRemainingWaves(0, 9, 4)).To(Equal(3))
		Expect(pass2BatchRemainingWaves(4, 9, 4)).To(Equal(2))
		Expect(pass2BatchRemainingWaves(8, 9, 4)).To(Equal(1))
	})

	It("classifies transient BatchItemError gRPC codes as retryable and non-transient ones as fatal", func() {
		ctx := context.Background()
		Expect(isRetryableActivityReviewAIError(ctx, &gemini.BatchItemError{Index: 0, Code: 8, Message: "resource exhausted"})).To(BeTrue())
		Expect(isRetryableActivityReviewAIError(ctx, &gemini.BatchItemError{Index: 0, Code: 14, Message: "unavailable"})).To(BeTrue())
		Expect(isRetryableActivityReviewAIError(ctx, &gemini.BatchItemError{Index: 0, Code: 10, Message: "aborted"})).To(BeTrue())
		Expect(isRetryableActivityReviewAIError(ctx, &gemini.BatchItemError{Index: 0, Code: 4, Message: "deadline exceeded"})).To(BeTrue())
		Expect(isRetryableActivityReviewAIError(ctx, &gemini.BatchItemError{Index: 0, Code: 3, Message: "invalid argument"})).To(BeFalse())
		Expect(isRetryableActivityReviewAIError(ctx, &gemini.BatchItemError{Index: 0, Code: 12, Message: "unimplemented"})).To(BeFalse())
	})

	It("treats only 404/410 and nil as terminal batch cancel errors and retains 403/401/400/409/429/5xx", func() {
		Expect(isTerminalBatchCancelError(nil)).To(BeTrue())
		Expect(isTerminalBatchCancelError(genai.APIError{Code: http.StatusNotFound, Message: "not found"})).To(BeTrue())
		Expect(isTerminalBatchCancelError(genai.APIError{Code: http.StatusGone, Message: "gone"})).To(BeTrue())

		for _, code := range []int{
			http.StatusBadRequest,
			http.StatusUnauthorized,
			http.StatusForbidden,
			http.StatusRequestTimeout,
			http.StatusConflict,
			http.StatusTooManyRequests,
			http.StatusInternalServerError,
			http.StatusServiceUnavailable,
		} {
			Expect(isTerminalBatchCancelError(genai.APIError{Code: code, Message: "err"})).To(BeFalse(), "expected HTTP %d not to be treated as terminal cancel", code)
		}
		Expect(isTerminalBatchCancelError(errors.New("network dial failure"))).To(BeFalse())
	})
})

var _ = Describe("HandleVideoAnalysisTask (Batch API)", Ordered, ContinueOnFailure, func() {
	var (
		dbConn           *gorm.DB
		storageTransport *testhelpers.MockTransport
		storageClient    *storage.Client
		queueClient      *asynq.Client
		inspector        *asynq.Inspector
		w                *Worker
		profile          db.Profile
	)

	BeforeAll(func() {
		var err error
		dbConn = ensureWorkerTestDB()
		storageTransport = testhelpers.NewMockTransport()
		storageClient, err = testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(err).NotTo(HaveOccurred())
		queueClient = testhelpers.NewQueueClient()
		inspector = testhelpers.NewQueueInspector()
	})

	AfterAll(func() {
		if queueClient != nil {
			Expect(queueClient.Close()).To(Succeed())
		}
		if inspector != nil {
			Expect(inspector.Close()).To(Succeed())
		}
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(dbConn)
		testhelpers.FlushRedis()
		storageTransport.Reset()

		w = NewWorker(dbConn, storageClient, "test-bucket", nil, queueClient, zap.NewNop())
		w.GeminiBatchEnabled = true
		w.GeminiBatchTimeout = 5 * time.Second
		w.WarmupPass2FPS = 2.0
		w.MediaRunner = media.NewRunner(true, zap.NewNop())
		w.activityReviewSleep = func(context.Context, time.Duration) error { return nil }

		profile = testhelpers.CreateProfile(dbConn, &db.Profile{Name: "Batch Athlete"})
	})

	attachGeminiClient := func(rt http.RoundTripper) {
		w.GeminiClient = newTestGeminiClient(rt)
	}

	seedPass2Chunks := func(sessionID string) {
		s0, e0 := 0.0, 45.0
		rStart, rMid, rEnd := 45.0, 47.5, 50.0
		s1, e1 := 50.0, 90.0

		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       sessionID,
			ProfileID:       profile.ID,
			FilePath:        "gs://test-bucket/videos/" + sessionID + "/chunk_0.mp4",
			Status:          "COMPLETED",
			ExerciseType:    "Snatch",
			Output:          "good snatch",
			ObservedSignals: `{"movement":"Snatch","activity_state":"exercise","fatigue_visually_established":false}`,
			StartSecs:       &s0,
			EndSecs:         &e0,
			MediaStartSecs:  &s0,
			MediaEndSecs:    &e0,
		})
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       sessionID,
			ProfileID:       profile.ID,
			FilePath:        "gs://test-bucket/videos/" + sessionID + "/chunk_walk_0.mp4",
			Status:          "COMPLETED",
			ExerciseType:    "Walking",
			ObservedSignals: `{"movement":"Walking","activity_state":"walking"}`,
			StartSecs:       &rStart,
			EndSecs:         &rMid,
			MediaStartSecs:  &rStart,
			MediaEndSecs:    &rMid,
		})
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       sessionID,
			ProfileID:       profile.ID,
			FilePath:        "gs://test-bucket/videos/" + sessionID + "/chunk_walk_1.mp4",
			Status:          "COMPLETED",
			ExerciseType:    "Walking",
			ObservedSignals: `{"movement":"Walking","activity_state":"walking"}`,
			StartSecs:       &rMid,
			EndSecs:         &rEnd,
			MediaStartSecs:  &rMid,
			MediaEndSecs:    &rEnd,
		})
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       sessionID,
			ProfileID:       profile.ID,
			FilePath:        "gs://test-bucket/videos/" + sessionID + "/chunk_1.mp4",
			Status:          "COMPLETED",
			ExerciseType:    "Pull-up",
			Output:          "good pull-up",
			ObservedSignals: `{"movement":"Pull-up","activity_state":"exercise","fatigue_visually_established":false}`,
			StartSecs:       &s1,
			EndSecs:         &e1,
			MediaStartSecs:  &s1,
			MediaEndSecs:    &e1,
		})
	}

	mockFileUploadAndSource := func(sessionID string) {
		source := "gs://test-bucket/videos/" + sessionID + "/merged.mp4"
		testhelpers.MockGCSDownload(storageTransport, source)
		merged := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, sessionID)
		testhelpers.MockGCSListObjects(storageTransport, "test-bucket", merged, []string{merged})
	}

	mockGeminiUpload := func(transport *testhelpers.MockTransport) {
		mockGeminiFileUpload(transport, "files/mock-batch-video", "90s")
	}

	observationText := func(movement string, start, end float64) string {
		in := workoutObservationInterval{
			Interval: workoutprogress.Interval{
				Start:    start,
				End:      end,
				Activity: "exercise",
				Movement: movement,
				RepEvents: []activity.Observation{{
					Movement: movement, Unit: "reps", Start: start + 1, End: start + 2, Complete: true, Evidence: "clear rep",
				}},
				FormObservations: []workoutprogress.Observation{
					{Start: start + 1, End: start + 2, Evidence: "early control"},
					{Start: end - 3, End: end - 1, Evidence: "late control"},
				},
				ROMObservations:  []workoutprogress.Observation{},
				PaceObservations: []workoutprogress.Observation{},
			},
			TargetConfirmed: true,
		}
		raw, err := json.Marshal(map[string]any{
			"intervals":  []workoutObservationInterval{in},
			"unassessed": []workoutprogress.Gap{},
		})
		Expect(err).NotTo(HaveOccurred())
		return "Good segment\n```workout_observations\n" + string(raw) + "\n```"
	}

	mockFinalAssessment := func(transport *testhelpers.MockTransport) {
		mockGeminiGenerateContent(
			transport,
			gemini.ModelHelium,
			`{"overall":85,"form":85,"intensity":80,"consistency":85,"movements":{"Power Snatch":{"form":85,"intensity":80},"Pull-up":{"form":85,"intensity":80}},"summary":"batch final summary"}`,
		).MatchBodyContains("workout_progress")
	}

	makeVideoTask := func(sessionID, workoutType string) *asynq.Task {
		payload, err := json.Marshal(VideoAnalysisPayload{
			SessionID:   sessionID,
			ProfileID:   profile.ID,
			FilePath:    "gs://test-bucket/videos/" + sessionID + "/merged.mp4",
			WorkoutType: workoutType,
		})
		Expect(err).NotTo(HaveOccurred())
		return asynq.NewTask(TypeVideoAnalysis, payload)
	}

	seedPass2ChunksWithTracking := func(sessionID, ref0Obj, ref1Obj string) {
		s0, e0 := 0.0, 45.0
		rStart, rMid, rEnd := 45.0, 47.5, 50.0
		s1, e1 := 50.0, 90.0

		cues0, err := json.Marshal(map[string]any{
			"matched_cues":    []string{"black tee"},
			"ambiguous":       false,
			"confidence":      0.95,
			"station":         "left floor",
			"frame_region":    "left",
			"reference_image": ref0Obj,
		})
		Expect(err).NotTo(HaveOccurred())
		cues1, err := json.Marshal(map[string]any{
			"matched_cues":    []string{"black tee"},
			"ambiguous":       false,
			"confidence":      0.95,
			"station":         "rig",
			"frame_region":    "right",
			"reference_image": ref1Obj,
		})
		Expect(err).NotTo(HaveOccurred())

		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:        sessionID,
			ProfileID:        profile.ID,
			FilePath:         "gs://test-bucket/videos/" + sessionID + "/chunk_0.mp4",
			Status:           "COMPLETED",
			ExerciseType:     "Snatch",
			Output:           "good snatch",
			ObservedSignals:  `{"movement":"Snatch","activity_state":"exercise","fatigue_visually_established":false}`,
			TargetConfidence: 0.95,
			TargetCues:       string(cues0),
			StartSecs:        &s0,
			EndSecs:          &e0,
			MediaStartSecs:   &s0,
			MediaEndSecs:     &e0,
		})
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       sessionID,
			ProfileID:       profile.ID,
			FilePath:        "gs://test-bucket/videos/" + sessionID + "/chunk_walk_0.mp4",
			Status:          "COMPLETED",
			ExerciseType:    "Walking",
			ObservedSignals: `{"movement":"Walking","activity_state":"walking"}`,
			StartSecs:       &rStart,
			EndSecs:         &rMid,
			MediaStartSecs:  &rStart,
			MediaEndSecs:    &rMid,
		})
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       sessionID,
			ProfileID:       profile.ID,
			FilePath:        "gs://test-bucket/videos/" + sessionID + "/chunk_walk_1.mp4",
			Status:          "COMPLETED",
			ExerciseType:    "Walking",
			ObservedSignals: `{"movement":"Walking","activity_state":"walking"}`,
			StartSecs:       &rMid,
			EndSecs:         &rEnd,
			MediaStartSecs:  &rMid,
			MediaEndSecs:    &rEnd,
		})
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:        sessionID,
			ProfileID:        profile.ID,
			FilePath:         "gs://test-bucket/videos/" + sessionID + "/chunk_1.mp4",
			Status:           "COMPLETED",
			ExerciseType:     "Pull-up",
			Output:           "good pull-up",
			ObservedSignals:  `{"movement":"Pull-up","activity_state":"exercise","fatigue_visually_established":false}`,
			TargetConfidence: 0.95,
			TargetCues:       string(cues1),
			StartSecs:        &s1,
			EndSecs:          &e1,
			MediaStartSecs:   &s1,
			MediaEndSecs:     &e1,
		})
	}

	prepareParallelPass2 := func(sessionID string) *testhelpers.MockTransport {
		ref0Obj := fmt.Sprintf("videos/%d/%s/tracking/ref_0.jpg", profile.ID, sessionID)
		ref1Obj := fmt.Sprintf("videos/%d/%s/tracking/ref_1.jpg", profile.ID, sessionID)
		testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profile.ID, WorkoutType: WorkoutTypeWarmup})
		seedPass2ChunksWithTracking(sessionID, ref0Obj, ref1Obj)
		mockFileUploadAndSource(sessionID)

		ref0Bytes := bytes.Repeat([]byte{0xFF}, 4*1024*1024+512*1024)
		ref1Bytes := bytes.Repeat([]byte{0xEE}, 4*1024*1024+512*1024)
		testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref0Obj, ref0Bytes)
		testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref1Obj, ref1Bytes)
		testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref0Obj, ref0Bytes)

		transport := testhelpers.NewMockTransport()
		mockGeminiUpload(transport)
		transport.New(testGeminiBaseURL).
			Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
			MatchBodyContains(`"startOffset":"0s"`).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/parallel-0",
				"metadata": map[string]any{
					"state": "JOB_STATE_SUCCEEDED",
					"output": map[string]any{
						"inlinedResponses": map[string]any{
							"inlinedResponses": []any{
								map[string]any{
									"response": map[string]any{
										"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Power Snatch", 0, 45)}}}}},
										"usageMetadata": map[string]any{"promptTokenCount": 510, "candidatesTokenCount": 90, "totalTokenCount": 600},
									},
								},
							},
						},
					},
				},
			})
		return transport
	}

	Context("single-batch and fallback routing", func() {
		It("routes Warmup Pass 2 through Batch API at 2 FPS with Helium and records video:segment:batch", func() {
			const sessionID = "WARMUP-20261201-01JBATCHWARMUPTEST0000000"
			testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profile.ID, WorkoutType: WorkoutTypeWarmup})
			seedPass2Chunks(sessionID)
			mockFileUploadAndSource(sessionID)

			transport := testhelpers.NewMockTransport()
			mockGeminiUpload(transport)
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains(`"fps":2`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/warmup-job-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Power Snatch", 0, 45)}}}}},
											"usageMetadata": map[string]any{"promptTokenCount": 500, "candidatesTokenCount": 100, "totalTokenCount": 600},
										},
									},
									map[string]any{
										"response": map[string]any{
											"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Pull-up", 50, 90)}}}}},
											"usageMetadata": map[string]any{"promptTokenCount": 400, "candidatesTokenCount": 80, "totalTokenCount": 480},
										},
									},
								},
							},
						},
					},
				})
			mockFinalAssessment(transport)
			attachGeminiClient(transport)

			Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoTask(sessionID, WorkoutTypeWarmup))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())

			var result db.AnalysisResult
			Expect(dbConn.Where("session_id = ?", sessionID).First(&result).Error).To(Succeed())
			Expect(result.Status).To(Equal("COMPLETED"))

			var batchUsages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "video:segment:batch").Find(&batchUsages).Error).To(Succeed())
			Expect(batchUsages).To(HaveLen(2))
			Expect(batchUsages[0].Model).To(Equal(gemini.ModelHelium))
		})

		It("falls back to synchronous Pass 2 when batch job submission fails", func() {
			const sessionID = "WOD-20261201-01JBATCHFALLBACKTEST000000"
			testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profile.ID, WorkoutType: WorkoutTypeWOD})
			seedPass2Chunks(sessionID)
			mockFileUploadAndSource(sessionID)

			transport := testhelpers.NewMockTransport()
			mockGeminiUpload(transport)
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelCarbon4 + ":batchGenerateContent").
				Reply(http.StatusInternalServerError).
				JSON(map[string]any{"error": map[string]any{"code": 500, "message": "batch backend down"}})

			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelCarbon4 + ":generateContent").
				MatchBodyContains(`"startOffset":"0s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Power Snatch", 0, 45)}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 300, "candidatesTokenCount": 50, "totalTokenCount": 350},
				})
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelCarbon4 + ":generateContent").
				MatchBodyContains(`"startOffset":"47.500s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Pull-up", 50, 90)}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 320, "candidatesTokenCount": 60, "totalTokenCount": 380},
				})
			mockFinalAssessment(transport)
			attachGeminiClient(transport)

			Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoTask(sessionID, WorkoutTypeWOD))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())

			var result db.AnalysisResult
			Expect(dbConn.Where("session_id = ?", sessionID).First(&result).Error).To(Succeed())
			Expect(result.Status).To(Equal("COMPLETED"))

			var syncUsages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "video:segment").Find(&syncUsages).Error).To(Succeed())
			Expect(syncUsages).To(HaveLen(2))
		})

		It("skips Pass 2 batch directly to synchronous analysis when remaining parent deadline is within fallback headroom", func() {
			const sessionID = "WARMUP-20261201-01JBATCHHEADROOMTEST0000"
			testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profile.ID, WorkoutType: WorkoutTypeWarmup})
			seedPass2Chunks(sessionID)
			mockFileUploadAndSource(sessionID)

			transport := testhelpers.NewMockTransport()
			mockGeminiUpload(transport)
			// Only :generateContent expectations are registered; calling :batchGenerateContent would fail Verify/RoundTrip.
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains(`"startOffset":"0s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Power Snatch", 0, 45)}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 310, "candidatesTokenCount": 50, "totalTokenCount": 360},
				})
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains(`"startOffset":"47.500s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Pull-up", 50, 90)}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 320, "candidatesTokenCount": 55, "totalTokenCount": 375},
				})
			mockFinalAssessment(transport)
			attachGeminiClient(transport)

			shortCtx, cancel := context.WithTimeout(context.Background(), 9*time.Minute)
			defer cancel()
			Expect(w.HandleVideoAnalysisTask(shortCtx, makeVideoTask(sessionID, WorkoutTypeWarmup))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())

			var syncUsages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "video:segment").Find(&syncUsages).Error).To(Succeed())
			Expect(syncUsages).To(HaveLen(2))
		})
	})

	Context("multi-batch chunking and parallel execution", func() {
		It("chunks Pass 2 batch requests when tracking reference images exceed 8 MiB raw", func() {
			const sessionID = "WARMUP-20261201-01JBATCHPASS2CHUNKED00"
			ref0Obj := fmt.Sprintf("videos/%d/%s/tracking/ref_0.jpg", profile.ID, sessionID)
			ref1Obj := fmt.Sprintf("videos/%d/%s/tracking/ref_1.jpg", profile.ID, sessionID)
			testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profile.ID, WorkoutType: WorkoutTypeWarmup})
			seedPass2ChunksWithTracking(sessionID, ref0Obj, ref1Obj)
			mockFileUploadAndSource(sessionID)

			ref0Bytes := bytes.Repeat([]byte{0xFF}, 4*1024*1024+512*1024) // 4.5 MiB
			ref1Bytes := bytes.Repeat([]byte{0xEE}, 4*1024*1024+512*1024) // 4.5 MiB
			// Seg 0 downloads ref_0; Seg 1 downloads ref_1 + anchor ref_0 (total 9 MiB, combined > 8 MiB).
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref0Obj, ref0Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref1Obj, ref1Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref0Obj, ref0Bytes)

			transport := testhelpers.NewMockTransport()
			mockGeminiUpload(transport)
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains(`"startOffset":"0s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/warmup-chunk-0",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Power Snatch", 0, 45)}}}}},
											"usageMetadata": map[string]any{"promptTokenCount": 510, "candidatesTokenCount": 90, "totalTokenCount": 600},
										},
									},
								},
							},
						},
					},
				})
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains(`"startOffset":"47.500s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/warmup-chunk-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Pull-up", 50, 90)}}}}},
											"usageMetadata": map[string]any{"promptTokenCount": 610, "candidatesTokenCount": 95, "totalTokenCount": 705},
										},
									},
								},
							},
						},
					},
				})
			mockFinalAssessment(transport)
			attachGeminiClient(transport)

			Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoTask(sessionID, WorkoutTypeWarmup))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var result db.AnalysisResult
			Expect(dbConn.Where("session_id = ?", sessionID).First(&result).Error).To(Succeed())
			Expect(result.Status).To(Equal("COMPLETED"))

			var batchUsages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "video:segment:batch").Find(&batchUsages).Error).To(Succeed())
			Expect(batchUsages).To(HaveLen(2))
		})

		It("submits and polls multiple Pass 2 sub-batches concurrently", func() {
			const sessionID = "WARMUP-20261201-01JBATCHPASS2PARALLEL000"
			transport := prepareParallelPass2(sessionID)
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains(`"startOffset":"47.500s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/parallel-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Pull-up", 50, 90)}}}}},
											"usageMetadata": map[string]any{"promptTokenCount": 610, "candidatesTokenCount": 95, "totalTokenCount": 705},
										},
									},
								},
							},
						},
					},
				})
			mockFinalAssessment(transport)

			var arrived atomic.Int32
			bothArrived := make(chan struct{})
			var closeOnce sync.Once
			parallelRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost && strings.Contains(req.URL.Path, ":batchGenerateContent") {
					if arrived.Add(1) == 2 {
						closeOnce.Do(func() { close(bothArrived) })
					}
					select {
					case <-bothArrived:
					case <-time.After(3 * time.Second):
						return nil, errors.New("timed out waiting for concurrent Pass 2 batch requests")
					}
				}
				return transport.RoundTrip(req)
			})
			attachGeminiClient(parallelRT)

			Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoTask(sessionID, WorkoutTypeWarmup))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var result db.AnalysisResult
			Expect(dbConn.Where("session_id = ?", sessionID).First(&result).Error).To(Succeed())
			Expect(result.Status).To(Equal("COMPLETED"))

			var batchUsages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "video:segment:batch").Find(&batchUsages).Error).To(Succeed())
			Expect(batchUsages).To(HaveLen(2))
		})

		It("records a completed Pass 2 sub-batch exactly once before its sibling is cancelled", func() {
			const sessionID = "WARMUP-20261201-01JBATCHPASS2PARTIAL00000"
			transport := prepareParallelPass2(sessionID)
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains(`"startOffset":"47.500s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":     "batches/pending",
					"metadata": map[string]any{"state": "JOB_STATE_RUNNING"},
				})
			transport.New(testGeminiBaseURL).Post("/v1beta/batches/pending:cancel").Reply(http.StatusOK).JSON(map[string]any{})
			mockGeminiFileDelete(transport, "files/mock-batch-video")
			polling := make(chan struct{})
			var pollOnce sync.Once
			attachGeminiClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet && req.URL.Path == "/v1beta/batches/pending" {
					pollOnce.Do(func() { close(polling) })
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				return transport.RoundTrip(req)
			}))

			runCtx, cancel := context.WithCancel(context.Background())
			task := makeVideoTask(sessionID, WorkoutTypeWarmup)
			done := make(chan error, 1)
			go func() {
				defer close(done)
				done <- w.HandleVideoAnalysisTask(runCtx, task)
			}()
			defer func() {
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
				}
			}()
			Eventually(polling, 5*time.Second).Should(BeClosed())
			loadUsage := func() []db.TokenUsage {
				var rows []db.TokenUsage
				Expect(dbConn.Where("session_id = ? AND task_type IN ?", sessionID, []string{"video:segment", "video:segment:batch"}).Find(&rows).Error).To(Succeed())
				return rows
			}
			Eventually(loadUsage, 3*time.Second).Should(HaveLen(1))
			cancel()
			Eventually(done, 5*time.Second).Should(Receive(MatchError(context.Canceled)))
			usage := loadUsage()
			Expect(usage).To(HaveLen(1))
			Expect(usage[0].TaskType).To(Equal("video:segment:batch"))
			Expect(usage[0].TotalTokens).To(BeNumerically("==", 600))
			Expect(transport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())
		})

		It("falls back synchronously only for failed Pass 2 sub-batches while preserving completed sub-batches", func() {
			const sessionID = "WARMUP-20261201-01JBATCHPASS2PARTIAL000"
			ref0Obj := fmt.Sprintf("videos/%d/%s/tracking/ref_0.jpg", profile.ID, sessionID)
			ref1Obj := fmt.Sprintf("videos/%d/%s/tracking/ref_1.jpg", profile.ID, sessionID)
			testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profile.ID, WorkoutType: WorkoutTypeWarmup})
			seedPass2ChunksWithTracking(sessionID, ref0Obj, ref1Obj)
			mockFileUploadAndSource(sessionID)

			ref0Bytes := bytes.Repeat([]byte{0xFF}, 4*1024*1024+512*1024)
			ref1Bytes := bytes.Repeat([]byte{0xEE}, 4*1024*1024+512*1024)
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref0Obj, ref0Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref1Obj, ref1Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref0Obj, ref0Bytes)

			transport := testhelpers.NewMockTransport()
			mockGeminiUpload(transport)
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains(`"startOffset":"0s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/partial-ok-0",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Power Snatch", 0, 45)}}}}},
											"usageMetadata": map[string]any{"promptTokenCount": 510, "candidatesTokenCount": 90, "totalTokenCount": 600},
										},
									},
								},
							},
						},
					},
				})
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains(`"startOffset":"47.500s"`).
				Reply(http.StatusInternalServerError).
				JSON(map[string]any{"error": map[string]any{"code": 500, "message": "sub-batch 1 failed"}})
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains(`"startOffset":"47.500s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Pull-up", 50, 90)}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 610, "candidatesTokenCount": 95, "totalTokenCount": 705},
				})
			mockFinalAssessment(transport)
			attachGeminiClient(transport)

			Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoTask(sessionID, WorkoutTypeWarmup))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var result db.AnalysisResult
			Expect(dbConn.Where("session_id = ?", sessionID).First(&result).Error).To(Succeed())
			Expect(result.Status).To(Equal("COMPLETED"))

			var batchUsages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "video:segment:batch").Find(&batchUsages).Error).To(Succeed())
			Expect(batchUsages).To(HaveLen(1))

			var syncUsages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "video:segment").Find(&syncUsages).Error).To(Succeed())
			Expect(syncUsages).To(HaveLen(1))
		})

		It("propagates cancellation across concurrent Pass 2 sub-batches and skips synchronous fallback", func() {
			const sessionID = "WARMUP-20261201-01JBATCHPASS2CANCEL0000"
			ref0Obj := fmt.Sprintf("videos/%d/%s/tracking/ref_0.jpg", profile.ID, sessionID)
			ref1Obj := fmt.Sprintf("videos/%d/%s/tracking/ref_1.jpg", profile.ID, sessionID)
			testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profile.ID, WorkoutType: WorkoutTypeWarmup})
			seedPass2ChunksWithTracking(sessionID, ref0Obj, ref1Obj)
			mockFileUploadAndSource(sessionID)

			ref0Bytes := bytes.Repeat([]byte{0xFF}, 4*1024*1024+512*1024)
			ref1Bytes := bytes.Repeat([]byte{0xEE}, 4*1024*1024+512*1024)
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref0Obj, ref0Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref1Obj, ref1Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref0Obj, ref0Bytes)

			transport := testhelpers.NewMockTransport()
			mockGeminiUpload(transport)
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains(`"startOffset":"0s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":     "batches/cancel-par-0",
					"metadata": map[string]any{"state": "JOB_STATE_RUNNING"},
				})
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains(`"startOffset":"47.500s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":     "batches/cancel-par-1",
					"metadata": map[string]any{"state": "JOB_STATE_RUNNING"},
				})
			transport.New(testGeminiBaseURL).
				Get("/v1beta/batches/cancel-par-0").
				SetOptional().
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":     "batches/cancel-par-0",
					"metadata": map[string]any{"state": "JOB_STATE_RUNNING"},
				})
			transport.New(testGeminiBaseURL).
				Get("/v1beta/batches/cancel-par-1").
				SetOptional().
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":     "batches/cancel-par-1",
					"metadata": map[string]any{"state": "JOB_STATE_RUNNING"},
				})
			transport.New(testGeminiBaseURL).
				Post("/v1beta/batches/cancel-par-0:cancel").
				Reply(http.StatusOK).
				JSON(map[string]any{})
			transport.New(testGeminiBaseURL).
				Post("/v1beta/batches/cancel-par-1:cancel").
				Reply(http.StatusOK).
				JSON(map[string]any{})
			mockGeminiFileDelete(transport, "files/mock-batch-video")

			runCtx, cancelRun := context.WithCancel(context.Background())
			defer cancelRun()

			var createArrived atomic.Int32
			bothCreatesArrived := make(chan struct{})
			var closeCreateOnce sync.Once
			var pollArrived atomic.Int32
			bothPollsArrived := make(chan struct{})
			var closePollOnce sync.Once

			parallelRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost && strings.Contains(req.URL.Path, ":batchGenerateContent") {
					if createArrived.Add(1) == 2 {
						closeCreateOnce.Do(func() { close(bothCreatesArrived) })
					}
					select {
					case <-bothCreatesArrived:
					case <-time.After(3 * time.Second):
						return nil, errors.New("timed out waiting for concurrent Pass 2 batch creates")
					}
				}
				if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/v1beta/batches/") {
					if pollArrived.Add(1) == 2 {
						cancelRun()
						closePollOnce.Do(func() { close(bothPollsArrived) })
					}
					select {
					case <-bothPollsArrived:
					case <-time.After(3 * time.Second):
						return nil, errors.New("timed out waiting for concurrent Pass 2 batch polls")
					}
				}
				return transport.RoundTrip(req)
			})
			attachGeminiClient(parallelRT)

			err := w.HandleVideoAnalysisTask(runCtx, makeVideoTask(sessionID, WorkoutTypeWarmup))
			Expect(err).To(MatchError(context.Canceled))
			Expect(transport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var segUsages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type IN ?", sessionID, []string{"video:segment", "video:segment:batch"}).Find(&segUsages).Error).To(Succeed())
			Expect(segUsages).To(BeEmpty())
		})

		It("routes a Pass 2 segment with inline tracking references over 14 MiB raw directly to synchronous analysis", func() {
			const sessionID = "WARMUP-20261201-01JBATCHPASS2OVERSIZE0"
			ref0Obj := fmt.Sprintf("videos/%d/%s/tracking/ref_0.jpg", profile.ID, sessionID)
			ref1Obj := fmt.Sprintf("videos/%d/%s/tracking/ref_1.jpg", profile.ID, sessionID)
			testhelpers.CreateSession(dbConn, &db.Session{SessionID: sessionID, ProfileID: profile.ID, WorkoutType: WorkoutTypeWarmup})
			seedPass2ChunksWithTracking(sessionID, ref0Obj, ref1Obj)
			mockFileUploadAndSource(sessionID)

			ref0Bytes := bytes.Repeat([]byte{0xFF}, 5*1024*1024)  // 5 MiB -> Seg 0 = 5 MiB (batches)
			ref1Bytes := bytes.Repeat([]byte{0xEE}, 10*1024*1024) // 10 MiB -> Seg 1 = ref1 + anchor ref0 = 15 MiB (> 14 MiB, sync)
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref0Obj, ref0Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref1Obj, ref1Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+ref0Obj, ref0Bytes)

			transport := testhelpers.NewMockTransport()
			mockGeminiUpload(transport)
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains(`"startOffset":"0s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/warmup-small-0",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Power Snatch", 0, 45)}}}}},
											"usageMetadata": map[string]any{"promptTokenCount": 510, "candidatesTokenCount": 90, "totalTokenCount": 600},
										},
									},
								},
							},
						},
					},
				})
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains(`"startOffset":"47.500s"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": observationText("Pull-up", 50, 90)}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 610, "candidatesTokenCount": 95, "totalTokenCount": 705},
				})
			mockFinalAssessment(transport)
			attachGeminiClient(transport)

			Expect(w.HandleVideoAnalysisTask(context.Background(), makeVideoTask(sessionID, WorkoutTypeWarmup))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var result db.AnalysisResult
			Expect(dbConn.Where("session_id = ?", sessionID).First(&result).Error).To(Succeed())
			Expect(result.Status).To(Equal("COMPLETED"))

			var batchUsages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "video:segment:batch").Find(&batchUsages).Error).To(Succeed())
			Expect(batchUsages).To(HaveLen(1))

			var syncUsages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "video:segment").Find(&syncUsages).Error).To(Succeed())
			Expect(syncUsages).To(HaveLen(1))
		})
	})
})

var _ = Describe("HandleActivityReviewTask (Batch API)", Ordered, ContinueOnFailure, func() {
	var (
		dbConn           *gorm.DB
		storageTransport *testhelpers.MockTransport
		storageClient    *storage.Client
		queueClient      *asynq.Client
		inspector        *asynq.Inspector
		w                *Worker
		profile          db.Profile
	)

	BeforeAll(func() {
		var err error
		dbConn = ensureWorkerTestDB()
		storageTransport = testhelpers.NewMockTransport()
		storageClient, err = testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(err).NotTo(HaveOccurred())
		queueClient = testhelpers.NewQueueClient()
		inspector = testhelpers.NewQueueInspector()
	})

	AfterAll(func() {
		if queueClient != nil {
			Expect(queueClient.Close()).To(Succeed())
		}
		if inspector != nil {
			Expect(inspector.Close()).To(Succeed())
		}
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(dbConn)
		testhelpers.FlushRedis()
		storageTransport.Reset()

		w = NewWorker(dbConn, storageClient, "test-bucket", nil, queueClient, zap.NewNop())
		w.GeminiBatchEnabled = true
		w.GeminiBatchTimeout = 5 * time.Second
		w.WarmupPass2FPS = 2.0
		w.MediaRunner = media.NewRunner(true, zap.NewNop())
		w.activityReviewSleep = func(context.Context, time.Duration) error { return nil }

		profile = testhelpers.CreateProfile(dbConn, &db.Profile{Name: "Batch Athlete"})
	})

	attachGeminiClient := func(rt http.RoundTripper) {
		w.GeminiClient = newTestGeminiClient(rt)
	}

	seedActivityReviewSession := func(sessionID string) ([]db.ChunkAnalysisResult, string, string) {
		sess := testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:   sessionID,
			ProfileID:   profile.ID,
			WorkoutType: "wod",
			Status:      db.SessionStatusStarted,
		})
		refObject := fmt.Sprintf("videos/%d/%s/tracking/ref_10.jpg", profile.ID, sess.SessionID)
		refURI := "gs://test-bucket/" + refObject
		cuesJSON, err := json.Marshal(map[string]any{
			"matched_cues":    []string{"black tee"},
			"ambiguous":       false,
			"confidence":      0.95,
			"station":         "center floor",
			"frame_region":    "center",
			"reference_image": refObject,
		})
		Expect(err).NotTo(HaveOccurred())

		s0, e0 := 0.0, 15.0
		obs0, err := json.Marshal(activity.Observations{
			Version:       1,
			DurationSecs:  15,
			TargetState:   "identified",
			ActivityState: "exercise",
			Events: []activity.Observation{
				{Movement: "Air Squat", Unit: "reps", Start: 2, End: 5, Complete: true, Evidence: "live rep"},
			},
			Unassessed: []activity.Interval{},
		})
		Expect(err).NotTo(HaveOccurred())
		c0 := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			ProfileID:            profile.ID,
			SessionID:            sess.SessionID,
			FilePath:             fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_0.mp4", profile.ID, sess.SessionID),
			Status:               "COMPLETED",
			ExerciseType:         "Air Squat",
			ObservedSignals:      "{}",
			TargetConfidence:     0.95,
			TargetCues:           string(cuesJSON),
			StartSecs:            &s0,
			EndSecs:              &e0,
			MediaStartSecs:       &s0,
			MediaEndSecs:         &e0,
			MovementObservations: obs0,
		})
		rows := activity.CanonicalChunks([]db.ChunkAnalysisResult{c0})
		return rows, fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, sess.SessionID), refURI
	}

	Context("submission, polling, and sync fallback", func() {
		It("completes activity review via Batch API and records activity:review:batch", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTBATCHSUCCESSTEST000"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)

			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, createRealTestMP4Bytes(GinkgoT(), 16))
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, createTinyTestJPEGBytes())

			winDoc, err := json.Marshal(activity.Observations{
				Version:       1,
				DurationSecs:  15,
				TargetState:   "identified",
				ActivityState: "exercise",
				Events: []activity.Observation{
					{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "batch rep 1"},
					{Movement: "Air Squat", Unit: "reps", Start: 6, End: 8, Complete: true, Evidence: "batch rep 2"},
				},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())

			transport := testhelpers.NewMockTransport()
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-job-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(winDoc) + "\n```"}}}}},
											"usageMetadata": map[string]any{"promptTokenCount": 700, "candidatesTokenCount": 90, "totalTokenCount": 790},
										},
									},
								},
							},
						},
					},
				})
			attachGeminiClient(transport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var updated db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&updated).Error).To(Succeed())
			Expect(string(updated.ActivitySummary)).To(ContainSubstring(`"Air Squat"`))
			Expect(string(updated.ActivitySummary)).To(ContainSubstring(`"count": 2`))
			Expect(string(updated.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))

			var usages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "activity:review:batch").Find(&usages).Error).To(Succeed())
			Expect(usages).To(HaveLen(1))
		})

		It("falls back to synchronous activity review reusing pre-extracted grids when batch fails", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTBATCHFALLBACKTEST00"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)

			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, createRealTestMP4Bytes(GinkgoT(), 16))
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, createTinyTestJPEGBytes())

			winDoc, err := json.Marshal(activity.Observations{
				Version:       1,
				DurationSecs:  15,
				TargetState:   "identified",
				ActivityState: "exercise",
				Events: []activity.Observation{
					{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "sync fallback rep"},
				},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())

			transport := testhelpers.NewMockTransport()
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusInternalServerError).
				JSON(map[string]any{"error": map[string]any{"code": 500, "message": "batch failed"}})

			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(winDoc) + "\n```"}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 650, "candidatesTokenCount": 70, "totalTokenCount": 720},
				})
			attachGeminiClient(transport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var updated db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&updated).Error).To(Succeed())
			Expect(string(updated.ActivitySummary)).To(ContainSubstring(`"Air Squat"`))
			Expect(string(updated.ActivitySummary)).To(ContainSubstring(`"count": 1`))

			var usages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "activity:review").Find(&usages).Error).To(Succeed())
			Expect(usages).To(HaveLen(1))
			Expect(string(updated.ActivitySummary)).To(ContainSubstring("review_state"))
		})

		It("submits async batch, schedules delayed ProcessIn polls without re-downloading media, and completes cleanly", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTASYNCPOLLTEST000000"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.GeminiBatchTimeout = 5 * time.Minute
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			// Turn 1 (Submit): downloads merged.mp4 + ref_10.jpg once and gets JOB_STATE_RUNNING.
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, createRealTestMP4Bytes(GinkgoT(), 16))
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, createTinyTestJPEGBytes())

			submitTransport := testhelpers.NewMockTransport()
			submitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-async-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(submitTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(submitTransport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var mid1 db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&mid1).Error).To(Succeed())
			Expect(string(mid1.ActivitySummary)).To(ContainSubstring(`"review_state": "running"`))
			var ledger1 activityReviewWindowLedger
			Expect(json.Unmarshal(mid1.ActivityReviewAttempts, &ledger1)).To(Succeed())
			Expect(ledger1.BatchJobs).To(HaveLen(1))
			Expect(ledger1.BatchJobs[0].JobName).To(Equal("batches/act-async-1"))
			Expect(ledger1.BatchJobs[0].Model).To(Equal(gemini.ModelHelium))
			Expect(ledger1.BatchJobs[0].PollCount).To(Equal(0))

			scheduled1, err := inspector.ListScheduledTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(scheduled1).To(HaveLen(1))
			Expect(scheduled1[0].Type).To(Equal(TypeActivityReview))
			Expect(scheduled1[0].NextProcessAt).To(BeTemporally(">", time.Now().Add(30*time.Second)))

			// Turn 2 (Poll #1 - still running): zero GCS downloads, reschedules poll #2.
			pollTransport1 := testhelpers.NewMockTransport()
			pollTransport1.New(testGeminiBaseURL).
				Get("/v1beta/batches/act-async-1").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-async-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(pollTransport1)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(pollTransport1.Verify()).To(Succeed())

			var mid2 db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&mid2).Error).To(Succeed())
			Expect(string(mid2.ActivitySummary)).To(ContainSubstring(`"review_state": "running"`))
			var ledger2 activityReviewWindowLedger
			Expect(json.Unmarshal(mid2.ActivityReviewAttempts, &ledger2)).To(Succeed())
			Expect(ledger2.BatchJobs).To(HaveLen(1))
			Expect(ledger2.BatchJobs[0].PollCount).To(Equal(1))
			Expect(ledger2.BatchPollSeq).To(Equal(2))

			scheduled2, err := inspector.ListScheduledTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(scheduled2).To(HaveLen(2))

			// Turn 3 (Poll #2 - succeeded): zero GCS downloads, finalizes summary and records activity:review:batch.
			winDoc, err := json.Marshal(activity.Observations{
				Version:       1,
				DurationSecs:  15,
				TargetState:   "identified",
				ActivityState: "exercise",
				Events: []activity.Observation{
					{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "async rep 1"},
					{Movement: "Air Squat", Unit: "reps", Start: 6, End: 8, Complete: true, Evidence: "async rep 2"},
				},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())

			pollTransport2 := testhelpers.NewMockTransport()
			pollTransport2.New(testGeminiBaseURL).
				Get("/v1beta/batches/act-async-1").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-async-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(winDoc) + "\n```"}}}}},
											"usageMetadata": map[string]any{"promptTokenCount": 710, "candidatesTokenCount": 95, "totalTokenCount": 805},
										},
									},
								},
							},
						},
					},
				})
			attachGeminiClient(pollTransport2)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(pollTransport2.Verify()).To(Succeed())
			Expect(storageTransport.Requests()).To(HaveLen(2), "merged.mp4 and ref_10.jpg should only be downloaded once on submit")

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"count": 2`))
			var doneLedger activityReviewWindowLedger
			Expect(json.Unmarshal(done.ActivityReviewAttempts, &doneLedger)).To(Succeed())
			Expect(doneLedger.BatchJobs).To(BeEmpty())

			var usages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "activity:review:batch").Find(&usages).Error).To(Succeed())
			Expect(usages).To(HaveLen(1))
			Expect(usages[0].Model).To(Equal(gemini.ModelHelium))
		})

		It("cancels timed-out async batch job on poll and falls back to synchronous execution", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTASYNCTIMEOUT00000"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			mp4Bytes := createRealTestMP4Bytes(GinkgoT(), 16)
			refBytes := createTinyTestJPEGBytes()
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			submitTransport := testhelpers.NewMockTransport()
			submitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-timeout-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(submitTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(submitTransport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			// Backdate submitted_at so the poll triggers geminiBatchTimeout().
			var mid db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&mid).Error).To(Succeed())
			var ledger activityReviewWindowLedger
			Expect(json.Unmarshal(mid.ActivityReviewAttempts, &ledger)).To(Succeed())
			Expect(ledger.BatchJobs).To(HaveLen(1))
			ledger.BatchJobs[0].SubmittedAt = time.Now().UTC().Add(-10 * time.Second)
			rawLedger, err := json.Marshal(ledger)
			Expect(err).NotTo(HaveOccurred())
			Expect(dbConn.Model(&mid).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error).To(Succeed())

			// Turn 2: Poll returns RUNNING -> timeout cancels batch -> downloads media once for sync fallback.
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			winDoc, err := json.Marshal(activity.Observations{
				Version:       1,
				DurationSecs:  15,
				TargetState:   "identified",
				ActivityState: "exercise",
				Events: []activity.Observation{
					{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "timeout fallback rep"},
				},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())

			timeoutTransport := testhelpers.NewMockTransport()
			timeoutTransport.New(testGeminiBaseURL).
				Get("/v1beta/batches/act-timeout-1").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-timeout-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			timeoutTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-timeout-1:cancel").
				Reply(http.StatusOK).
				JSON(map[string]any{})
			timeoutTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(winDoc) + "\n```"}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 640, "candidatesTokenCount": 75, "totalTokenCount": 715},
				})
			attachGeminiClient(timeoutTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(timeoutTransport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"count": 1`))
			var doneLedger activityReviewWindowLedger
			Expect(json.Unmarshal(done.ActivityReviewAttempts, &doneLedger)).To(Succeed())
			Expect(doneLedger.BatchJobs).To(BeEmpty())

			var usages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "activity:review").Find(&usages).Error).To(Succeed())
			Expect(usages).To(HaveLen(1))
			Expect(usages[0].Model).To(Equal(gemini.ModelHelium))
		})

		It("drains an existing Hydrogen job and preserves its usage model even when Batch is disabled mid-flight", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTASYNCDRAINTEST000"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, createRealTestMP4Bytes(GinkgoT(), 16))
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, createTinyTestJPEGBytes())

			submitTransport := testhelpers.NewMockTransport()
			submitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-drain-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(submitTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(submitTransport.Verify()).To(Succeed())

			// Simulate a pre-deployment Hydrogen job. Its recorded model must
			// survive the switch to Helium and disabling new Batch submissions.
			var pending db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&pending).Error).To(Succeed())
			var ledger activityReviewWindowLedger
			Expect(json.Unmarshal(pending.ActivityReviewAttempts, &ledger)).To(Succeed())
			Expect(ledger.BatchJobs).To(HaveLen(1))
			ledger.BatchJobs[0].Model = gemini.ModelHydrogen4
			Expect(dbConn.Model(&pending).Update("activity_review_attempts", recordingJSON(ledger)).Error).To(Succeed())

			w.GeminiBatchEnabled = false

			winDoc, err := json.Marshal(activity.Observations{
				Version:       1,
				DurationSecs:  15,
				TargetState:   "identified",
				ActivityState: "exercise",
				Events: []activity.Observation{
					{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "drained rep"},
				},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())

			pollTransport := testhelpers.NewMockTransport()
			pollTransport.New(testGeminiBaseURL).
				Get("/v1beta/batches/act-drain-1").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-drain-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(winDoc) + "\n```"}}}}},
											"usageMetadata": map[string]any{"promptTokenCount": 700, "candidatesTokenCount": 80, "totalTokenCount": 780},
										},
									},
								},
							},
						},
					},
				})
			attachGeminiClient(pollTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(pollTransport.Verify()).To(Succeed())

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"count": 1`))

			var usages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "activity:review:batch").Find(&usages).Error).To(Succeed())
			Expect(usages).To(HaveLen(1))
			Expect(usages[0].Model).To(Equal(gemini.ModelHydrogen4))
		})

		It("retries a transient per-item BatchItemError synchronously instead of permanently failing on attempt 1", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTBATCHITEMRETRY0000"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)

			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, createRealTestMP4Bytes(GinkgoT(), 16))
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, createTinyTestJPEGBytes())

			winDoc, err := json.Marshal(activity.Observations{
				Version:       1,
				DurationSecs:  15,
				TargetState:   "identified",
				ActivityState: "exercise",
				Events: []activity.Observation{
					{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "retried sync rep"},
				},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())

			transport := testhelpers.NewMockTransport()
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-item-transient-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"error": map[string]any{
											"code":    14,
											"message": "temporary backend unavailable",
										},
									},
								},
							},
						},
					},
				})
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(winDoc) + "\n```"}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 600, "candidatesTokenCount": 70, "totalTokenCount": 670},
				})
			attachGeminiClient(transport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"count": 1`))
		})

		It("falls back immediately to synchronous execution when PollBatchJob returns non-retryable 404", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTPOLL404FALLBACK00"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.GeminiBatchTimeout = 5 * time.Minute
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			mp4Bytes := createRealTestMP4Bytes(GinkgoT(), 16)
			refBytes := createTinyTestJPEGBytes()
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			submitTransport := testhelpers.NewMockTransport()
			submitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-missing-404",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(submitTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(submitTransport.Verify()).To(Succeed())

			// Turn 2: Poll returns 404 Not Found -> no :cancel, immediate GCS download + sync :generateContent.
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			winDoc, err := json.Marshal(activity.Observations{
				Version:       1,
				DurationSecs:  15,
				TargetState:   "identified",
				ActivityState: "exercise",
				Events: []activity.Observation{
					{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "404 immediate fallback rep"},
				},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())

			fallbackTransport := testhelpers.NewMockTransport()
			fallbackTransport.New(testGeminiBaseURL).
				Get("/v1beta/batches/act-missing-404").
				Reply(http.StatusNotFound).
				JSON(map[string]any{"error": map[string]any{"code": 404, "message": "batch job not found"}})
			fallbackTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(winDoc) + "\n```"}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 610, "candidatesTokenCount": 70, "totalTokenCount": 680},
				})
			attachGeminiClient(fallbackTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(fallbackTransport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"count": 1`))
			var doneLedger activityReviewWindowLedger
			Expect(json.Unmarshal(done.ActivityReviewAttempts, &doneLedger)).To(Succeed())
			Expect(doneLedger.BatchJobs).To(BeEmpty())

			var syncUsages []db.TokenUsage
			Expect(dbConn.Where("session_id = ? AND task_type = ?", sessionID, "activity:review").Find(&syncUsages).Error).To(Succeed())
			Expect(syncUsages).To(HaveLen(1))
		})
	})

	Context("lease coordination and archive or generation cancellation", func() {
		It("reschedules a delayed ProcessIn poll when an external worker holds the batch poll lease", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTRESCHEDULELEASE00"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.GeminiBatchTimeout = 5 * time.Minute
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, createRealTestMP4Bytes(GinkgoT(), 16))
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, createTinyTestJPEGBytes())

			submitTransport := testhelpers.NewMockTransport()
			submitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-lease-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(submitTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())

			// Simulate another worker actively holding the poll lease on that pending window.
			var mid db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&mid).Error).To(Succeed())
			var ledger activityReviewWindowLedger
			Expect(json.Unmarshal(mid.ActivityReviewAttempts, &ledger)).To(Succeed())
			Expect(ledger.BatchJobs).To(HaveLen(1))
			extExp := time.Now().UTC().Add(20 * time.Second)
			for i := range ledger.Windows {
				if ledger.Windows[i].BatchJobName == "batches/act-lease-1" {
					ledger.Windows[i].LeaseToken = "crashed-worker-token"
					ledger.Windows[i].LeaseExpiresAt = &extExp
				}
			}
			rawLedger, err := json.Marshal(ledger)
			Expect(err).NotTo(HaveOccurred())
			Expect(dbConn.Model(&mid).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error).To(Succeed())

			// With zero Gemini/GCS mocks configured, handling the task while leased must NOT drop the job:
			// it reschedules another delayed poll after LeaseExpiresAt.
			noCallTransport := testhelpers.NewMockTransport()
			attachGeminiClient(noCallTransport)
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(noCallTransport.Verify()).To(Succeed())

			scheduled, err := inspector.ListScheduledTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(scheduled).To(HaveLen(2))
			var afterLeaseFound bool
			for _, taskInfo := range scheduled {
				if !taskInfo.NextProcessAt.Before(extExp.Add(-time.Second)) {
					afterLeaseFound = true
				}
			}
			Expect(afterLeaseFound).To(BeTrue(), "expected follow-up poll scheduled after external lease expiration")
		})

		It("cancels pending activity review batch jobs when session is archived before polling", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTARCHIVEBATCH0000"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.GeminiBatchTimeout = 5 * time.Minute
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, createRealTestMP4Bytes(GinkgoT(), 16))
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, createTinyTestJPEGBytes())

			submitTransport := testhelpers.NewMockTransport()
			submitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-archived-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(submitTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(submitTransport.Verify()).To(Succeed())

			// Archive the session while batch poll is pending.
			now := time.Now().UTC()
			testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
				SessionID:                      sessionID,
				ProfileID:                      profile.ID,
				Status:                         "CANCELLED",
				ArchivedAt:                     &now,
				AutomaticProcessingCancelledAt: &now,
			})

			cancelTransport := testhelpers.NewMockTransport()
			cancelTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-archived-1:cancel").
				Reply(http.StatusOK).
				JSON(map[string]any{})
			attachGeminiClient(cancelTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(cancelTransport.Verify()).To(Succeed())

			var updated db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&updated).Error).To(Succeed())
			Expect(string(updated.ActivitySummary)).NotTo(ContainSubstring(`"completed"`))
			var updatedLedger activityReviewWindowLedger
			Expect(json.Unmarshal(updated.ActivityReviewAttempts, &updatedLedger)).To(Succeed())
			Expect(updatedLedger.BatchJobs).To(BeEmpty())
		})

		It("reschedules a delayed ProcessIn wakeup when a sync-fallback window holds an active external lease", func() {
			const sessionID = "WOD-20261201-01JACTSYNCEXTLEASE0000"
			rows, mergedObject, _ := seedActivityReviewSession(sessionID)

			var sess db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&sess).Error).To(Succeed())

			extExp := time.Now().UTC().Add(35 * time.Second)
			s0, e0 := 0.0, 15.0
			ledger := activityReviewWindowLedger{
				SourceVersion:   activity.SourceVersion(rows),
				MediaGeneration: 1,
				ReviewVersion:   activity.Version,
				Windows: []activityReviewWindowSlot{{
					Key:              fmt.Sprintf("%s:1:%d:%.6f:%.6f:%.6f:%.6f", activity.SourceVersion(rows), activity.Version, s0, e0, s0, e0),
					ChunkIDs:         []uint{1},
					Indices:          []int{0},
					WinStart:         s0,
					WinEnd:           e0,
					CoreStart:        s0,
					CoreEnd:          e0,
					Valid:            true,
					State:            "pending",
					ReservedAttempts: 1,
					LeaseToken:       "crashed-sync-worker",
					LeaseExpiresAt:   &extExp,
				}},
			}
			rawLedger, err := json.Marshal(ledger)
			Expect(err).NotTo(HaveOccurred())
			Expect(dbConn.Model(&sess).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error).To(Succeed())

			noCallTransport := testhelpers.NewMockTransport()
			attachGeminiClient(noCallTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(noCallTransport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			scheduled, err := inspector.ListScheduledTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(scheduled).To(HaveLen(1))
			Expect(scheduled[0].Type).To(Equal(TypeActivityReview))
			Expect(scheduled[0].NextProcessAt).To(BeTemporally(">=", extExp.Add(-time.Second)))
		})

		It("cancels obsolete generation batch jobs when merged.mp4 generation is replaced", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTREPLACEGEN000000"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.GeminiBatchTimeout = 5 * time.Minute
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			mp4Bytes := createRealTestMP4Bytes(GinkgoT(), 16)
			refBytes := createTinyTestJPEGBytes()
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			gen1Transport := testhelpers.NewMockTransport()
			gen1Transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-gen1-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(gen1Transport)

			gen1Payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, gen1Payload))).To(Succeed())
			Expect(gen1Transport.Verify()).To(Succeed())

			// Newer merged.mp4 generation 2 arrives: replaces ledger, cancels batches/act-gen1-1, submits batches/act-gen2-1.
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			gen2Transport := testhelpers.NewMockTransport()
			gen2Transport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-gen1-1:cancel").
				Reply(http.StatusOK).
				JSON(map[string]any{})
			gen2Transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-gen2-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(gen2Transport)

			gen2Payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    2,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, gen2Payload))).To(Succeed())
			Expect(gen2Transport.Verify()).To(Succeed())

			var updated db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&updated).Error).To(Succeed())
			var ledger activityReviewWindowLedger
			Expect(json.Unmarshal(updated.ActivityReviewAttempts, &ledger)).To(Succeed())
			Expect(ledger.MediaGeneration).To(Equal(int64(2)))
			Expect(ledger.BatchJobs).To(HaveLen(1))
			Expect(ledger.BatchJobs[0].JobName).To(Equal("batches/act-gen2-1"))
		})

		It("retains batch job IDs when archive cancel transiently fails and clears them on retry", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTARCHIVERETRY0000"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.GeminiBatchTimeout = 5 * time.Minute
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, createRealTestMP4Bytes(GinkgoT(), 16))
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, createTinyTestJPEGBytes())

			submitTransport := testhelpers.NewMockTransport()
			submitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-archive-retry-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(submitTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())

			now := time.Now().UTC()
			testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
				SessionID:                      sessionID,
				ProfileID:                      profile.ID,
				Status:                         "CANCELLED",
				ArchivedAt:                     &now,
				AutomaticProcessingCancelledAt: &now,
			})

			// Retry 1: Cancel returns 503 -> HandleActivityReviewTask returns error and retains job ID in ledger.
			failCancelTransport := testhelpers.NewMockTransport()
			failCancelTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-archive-retry-1:cancel").
				Reply(http.StatusServiceUnavailable).
				JSON(map[string]any{"error": map[string]any{"code": 503, "message": "cancel unavailable"}})
			attachGeminiClient(failCancelTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(HaveOccurred())
			Expect(failCancelTransport.Verify()).To(Succeed())

			var mid db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&mid).Error).To(Succeed())
			var midLedger activityReviewWindowLedger
			Expect(json.Unmarshal(mid.ActivityReviewAttempts, &midLedger)).To(Succeed())
			Expect(midLedger.BatchJobs).To(HaveLen(1))
			Expect(midLedger.BatchJobs[0].JobName).To(Equal("batches/act-archive-retry-1"))

			// Retry 2: Cancel succeeds -> returns nil and clears batch_jobs from ledger.
			okCancelTransport := testhelpers.NewMockTransport()
			okCancelTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-archive-retry-1:cancel").
				Reply(http.StatusOK).
				JSON(map[string]any{})
			attachGeminiClient(okCancelTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(okCancelTransport.Verify()).To(Succeed())

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			var doneLedger activityReviewWindowLedger
			Expect(json.Unmarshal(done.ActivityReviewAttempts, &doneLedger)).To(Succeed())
			Expect(doneLedger.BatchJobs).To(BeEmpty())
		})

		It("schedules a delayed ProcessIn wakeup for remaining externally-leased windows even when recovering another window in the same turn", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTPARTIALLEASEWAKEUP"
			sess := testhelpers.CreateSession(dbConn, &db.Session{
				SessionID:   sessionID,
				ProfileID:   profile.ID,
				WorkoutType: "wod",
				Status:      db.SessionStatusStarted,
			})
			makeObs := func(mv string, start, end float64) db.NullableJSONDocument {
				raw, err := json.Marshal(activity.Observations{
					Version:       1,
					DurationSecs:  10,
					TargetState:   "identified",
					ActivityState: "exercise",
					Events:        []activity.Observation{{Movement: mv, Unit: "reps", Start: start + 1, End: start + 3, Complete: true, Evidence: "live"}},
					Unassessed:    []activity.Interval{},
				})
				Expect(err).NotTo(HaveOccurred())
				return db.NullableJSONDocument(raw)
			}
			s1, e1 := 0.0, 10.0
			c1 := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
				ProfileID: profile.ID, SessionID: sess.SessionID,
				FilePath: fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_0.mp4", profile.ID, sess.SessionID),
				Status:   "COMPLETED", ExerciseType: "Air Squat", ObservedSignals: "{}", TargetConfidence: 0.95,
				StartSecs: &s1, EndSecs: &e1, MediaStartSecs: &s1, MediaEndSecs: &e1,
				MovementObservations: makeObs("Air Squat", s1, e1),
			})
			s2, e2 := 20.0, 30.0
			c2 := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
				ProfileID: profile.ID, SessionID: sess.SessionID,
				FilePath: fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_20.mp4", profile.ID, sess.SessionID),
				Status:   "COMPLETED", ExerciseType: "Wallball Shot", ObservedSignals: "{}", TargetConfidence: 0.95,
				StartSecs: &s2, EndSecs: &e2, MediaStartSecs: &s2, MediaEndSecs: &e2,
				MovementObservations: makeObs("Wallball Shot", s2, e2),
			})
			rows := activity.CanonicalChunks([]db.ChunkAnalysisResult{c1, c2})
			sv := activity.SourceVersion(rows)
			mergedObject := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, sess.SessionID)

			// Window 1 (SyncOnly, unleased -> claimed & completed by this worker).
			// Window 2 (actively leased by another worker until extExp -> must be scheduled for wakeup).
			extExp := time.Now().UTC().Add(30 * time.Second)
			ledger := activityReviewWindowLedger{
				SourceVersion:   sv,
				MediaGeneration: 1,
				ReviewVersion:   activity.Version,
				Windows: []activityReviewWindowSlot{
					{
						Key:      fmt.Sprintf("%s:1:%d:%.6f:%.6f:%.6f:%.6f", sv, activity.Version, s1, e1, s1, e1),
						ChunkIDs: []uint{c1.ID}, Indices: []int{0},
						WinStart: s1, WinEnd: e1, CoreStart: s1, CoreEnd: e1,
						Valid: true, State: "pending", SyncOnly: true,
					},
					{
						Key:      fmt.Sprintf("%s:1:%d:%.6f:%.6f:%.6f:%.6f", sv, activity.Version, s2, e2, s2, e2),
						ChunkIDs: []uint{c2.ID}, Indices: []int{1},
						WinStart: s2, WinEnd: e2, CoreStart: s2, CoreEnd: e2,
						Valid: true, State: "pending", ReservedAttempts: 1,
						LeaseToken: "other-crashed-worker", LeaseExpiresAt: &extExp,
					},
				},
			}
			rawLedger, err := json.Marshal(ledger)
			Expect(err).NotTo(HaveOccurred())
			Expect(dbConn.Model(&sess).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error).To(Succeed())

			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, createRealTestMP4Bytes(GinkgoT(), 32))
			win1Doc, err := json.Marshal(activity.Observations{
				Version: 1, DurationSecs: 10, TargetState: "identified", ActivityState: "exercise",
				Events:     []activity.Observation{{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "recovered w1"}},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())
			transport := testhelpers.NewMockTransport()
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains("(0.000000, 10.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(win1Doc) + "\n```"}}}}}})
			attachGeminiClient(transport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID: sessionID, ProfileID: profile.ID, SourceVersion: sv, Object: mergedObject, Generation: 1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())

			scheduled, err := inspector.ListScheduledTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(scheduled).To(HaveLen(1))
			Expect(scheduled[0].Type).To(Equal(TypeActivityReview))
			Expect(scheduled[0].NextProcessAt).To(BeTemporally(">=", extExp.Add(-time.Second)))
		})

		It("keeps windows switched to synchronous fallback in SyncOnly mode across worker restarts", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTSYNCONLYRESTART00"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.GeminiBatchTimeout = 5 * time.Minute
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			mp4Bytes := createRealTestMP4Bytes(GinkgoT(), 16)
			refBytes := createTinyTestJPEGBytes()
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			// Turn 1: Submit async batch.
			submitTransport := testhelpers.NewMockTransport()
			submitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{"name": "batches/act-to-sync-1", "metadata": map[string]any{"state": "JOB_STATE_RUNNING"}})
			attachGeminiClient(submitTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID: sessionID, ProfileID: profile.ID, SourceVersion: activity.SourceVersion(rows), Object: mergedObject, Generation: 1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(submitTransport.Verify()).To(Succeed())

			// Turn 2: Poll returns 404 -> marks SyncOnly=true; then sync call hits fatal error (400 -> wait: 503 with retry/fail or cancel).
			// Here simulate 503 retry backoff followed by worker restart before completing: sync returns 503 then ctx cancels.
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)
			ctx2, cancel2 := context.WithCancel(context.Background())
			w.activityReviewSleep = func(context.Context, time.Duration) error {
				cancel2() // simulate worker restart/shutdown during retry sleep
				return context.Canceled
			}
			poll404Transport := testhelpers.NewMockTransport()
			poll404Transport.New(testGeminiBaseURL).
				Get("/v1beta/batches/act-to-sync-1").
				Reply(http.StatusNotFound).
				JSON(map[string]any{"error": map[string]any{"code": 404, "message": "not found"}})
			poll404Transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				Reply(http.StatusServiceUnavailable).
				JSON(map[string]any{"error": map[string]any{"code": 503, "message": "transient sync error"}})
			attachGeminiClient(poll404Transport)

			Expect(w.HandleActivityReviewTask(ctx2, asynq.NewTask(TypeActivityReview, payload))).To(HaveOccurred())
			Expect(poll404Transport.Verify()).To(Succeed())

			var mid db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&mid).Error).To(Succeed())
			var midLedger activityReviewWindowLedger
			Expect(json.Unmarshal(mid.ActivityReviewAttempts, &midLedger)).To(Succeed())
			Expect(midLedger.Windows).To(HaveLen(1))
			Expect(midLedger.Windows[0].SyncOnly).To(BeTrue())

			// Clear backoff delay & restart Turn 3: ONLY :generateContent is registered; calling :batchGenerateContent would fail!
			midLedger.Windows[0].NextAttemptAt = nil
			rawMid, err := json.Marshal(midLedger)
			Expect(err).NotTo(HaveOccurred())
			Expect(dbConn.Model(&mid).Update("activity_review_attempts", db.NullableJSONDocument(rawMid)).Error).To(Succeed())

			w.activityReviewSleep = func(context.Context, time.Duration) error { return nil }
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			winDoc, err := json.Marshal(activity.Observations{
				Version: 1, DurationSecs: 15, TargetState: "identified", ActivityState: "exercise",
				Events:     []activity.Observation{{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "sync only restart rep"}},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())
			restartTransport := testhelpers.NewMockTransport()
			restartTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(winDoc) + "\n```"}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 590, "candidatesTokenCount": 65, "totalTokenCount": 655},
				})
			attachGeminiClient(restartTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(restartTransport.Verify()).To(Succeed())

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"count": 1`))
		})

		It("does not block a newer video generation when cancelling obsolete batch IDs transiently fails", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTGENREPLACECANCEL00"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.GeminiBatchTimeout = 5 * time.Minute
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			mp4Bytes := createRealTestMP4Bytes(GinkgoT(), 16)
			refBytes := createTinyTestJPEGBytes()
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			gen1Transport := testhelpers.NewMockTransport()
			gen1Transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{"name": "batches/act-gen1-durable", "metadata": map[string]any{"state": "JOB_STATE_RUNNING"}})
			attachGeminiClient(gen1Transport)

			gen1Payload, err := json.Marshal(activityReviewPayload{
				SessionID: sessionID, ProfileID: profile.ID, SourceVersion: activity.SourceVersion(rows), Object: mergedObject, Generation: 1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, gen1Payload))).To(Succeed())
			Expect(gen1Transport.Verify()).To(Succeed())

			// Gen 2 Turn 1: Cancel of gen-1 fails with 503 -> must NOT stall Gen 2!
			// Retains "batches/act-gen1-durable" in PendingCancelJobs AND proceeds to submit Gen 2 batch.
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			gen2SubmitTransport := testhelpers.NewMockTransport()
			gen2SubmitTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-gen1-durable:cancel").
				Reply(http.StatusServiceUnavailable).
				JSON(map[string]any{"error": map[string]any{"code": 503, "message": "cancel unavailable"}})
			gen2SubmitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{"name": "batches/act-gen2-durable", "metadata": map[string]any{"state": "JOB_STATE_RUNNING"}})
			attachGeminiClient(gen2SubmitTransport)

			gen2Payload, err := json.Marshal(activityReviewPayload{
				SessionID: sessionID, ProfileID: profile.ID, SourceVersion: activity.SourceVersion(rows), Object: mergedObject, Generation: 2,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, gen2Payload))).To(Succeed())
			Expect(gen2SubmitTransport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var mid db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&mid).Error).To(Succeed())
			var midLedger activityReviewWindowLedger
			Expect(json.Unmarshal(mid.ActivityReviewAttempts, &midLedger)).To(Succeed())
			Expect(midLedger.MediaGeneration).To(Equal(int64(2)))
			Expect(midLedger.PendingCancelJobs).To(Equal([]string{"batches/act-gen1-durable"}))
			Expect(midLedger.BatchJobs).To(HaveLen(1))
			Expect(midLedger.BatchJobs[0].JobName).To(Equal("batches/act-gen2-durable"))

			// Gen 2 Turn 2 (poll): Cancel of gen-1 now succeeds (200) -> clears PendingCancelJobs
			// AND polls gen-2 batch to completion!
			winDoc, err := json.Marshal(activity.Observations{
				Version:       1,
				DurationSecs:  15,
				TargetState:   "identified",
				ActivityState: "exercise",
				Events: []activity.Observation{
					{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "gen2 completed rep"},
				},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())

			okTransport := testhelpers.NewMockTransport()
			okTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-gen1-durable:cancel").
				Reply(http.StatusOK).
				JSON(map[string]any{})
			okTransport.New(testGeminiBaseURL).
				Get("/v1beta/batches/act-gen2-durable").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-gen2-durable",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(winDoc) + "\n```"}}}}},
											"usageMetadata": map[string]any{"promptTokenCount": 600, "candidatesTokenCount": 70, "totalTokenCount": 670},
										},
									},
								},
							},
						},
					},
				})
			attachGeminiClient(okTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, gen2Payload))).To(Succeed())
			Expect(okTransport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"count": 1`))
			var doneLedger activityReviewWindowLedger
			Expect(json.Unmarshal(done.ActivityReviewAttempts, &doneLedger)).To(Succeed())
			Expect(doneLedger.PendingCancelJobs).To(BeEmpty())
			Expect(doneLedger.BatchJobs).To(BeEmpty())
		})
	})

	Context("cancel cleanup retry and structured parse recovery", func() {
		It("retains batch job ID when timeout cancel fails, completes review synchronously, and cancels on delayed cleanup poll", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTTIMEOUTCANCEL0000"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			mp4Bytes := createRealTestMP4Bytes(GinkgoT(), 16)
			refBytes := createTinyTestJPEGBytes()
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			submitTransport := testhelpers.NewMockTransport()
			submitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-timeout-cancel-durable",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(submitTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(submitTransport.Verify()).To(Succeed())

			// Backdate submitted_at past GeminiBatchTimeout (5s) and flush Turn 1's scheduled task.
			var mid db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&mid).Error).To(Succeed())
			var midLedger activityReviewWindowLedger
			Expect(json.Unmarshal(mid.ActivityReviewAttempts, &midLedger)).To(Succeed())
			Expect(midLedger.BatchJobs).To(HaveLen(1))
			midLedger.BatchJobs[0].SubmittedAt = time.Now().UTC().Add(-10 * time.Second)
			rawMid, err := json.Marshal(midLedger)
			Expect(err).NotTo(HaveOccurred())
			Expect(dbConn.Model(&mid).Update("activity_review_attempts", db.NullableJSONDocument(rawMid)).Error).To(Succeed())
			testhelpers.FlushRedis()

			// Turn 2: Poll still RUNNING -> timed out -> :cancel fails (503) -> retains ID in PendingCancelJobs,
			// completes review synchronously, and schedules a delayed cleanup poll.
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			winDoc, err := json.Marshal(activity.Observations{
				Version:       1,
				DurationSecs:  15,
				TargetState:   "identified",
				ActivityState: "exercise",
				Events: []activity.Observation{
					{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "timeout sync fallback rep"},
				},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())

			timeoutTransport := testhelpers.NewMockTransport()
			timeoutTransport.New(testGeminiBaseURL).
				Get("/v1beta/batches/act-timeout-cancel-durable").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-timeout-cancel-durable",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			timeoutTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-timeout-cancel-durable:cancel").
				Reply(http.StatusServiceUnavailable).
				JSON(map[string]any{"error": map[string]any{"code": 503, "message": "cancel transiently unavailable"}})
			timeoutTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(winDoc) + "\n```"}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 630, "candidatesTokenCount": 75, "totalTokenCount": 705},
				})
			attachGeminiClient(timeoutTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(timeoutTransport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var completedSession db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&completedSession).Error).To(Succeed())
			Expect(string(completedSession.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			Expect(string(completedSession.ActivitySummary)).To(ContainSubstring(`"count": 1`))
			var afterTimeoutLedger activityReviewWindowLedger
			Expect(json.Unmarshal(completedSession.ActivityReviewAttempts, &afterTimeoutLedger)).To(Succeed())
			Expect(afterTimeoutLedger.BatchJobs).To(BeEmpty())
			Expect(afterTimeoutLedger.PendingCancelJobs).To(Equal([]string{"batches/act-timeout-cancel-durable"}))

			scheduled, err := inspector.ListScheduledTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(scheduled).To(HaveLen(1))
			Expect(scheduled[0].Type).To(Equal(TypeActivityReview))

			// Turn 3 (delayed cleanup poll): retries :cancel (200) with zero media downloads and clears PendingCancelJobs.
			cleanupTransport := testhelpers.NewMockTransport()
			cleanupTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-timeout-cancel-durable:cancel").
				Reply(http.StatusOK).
				JSON(map[string]any{})
			attachGeminiClient(cleanupTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, scheduled[0].Payload))).To(Succeed())
			Expect(cleanupTransport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			var doneLedger activityReviewWindowLedger
			Expect(json.Unmarshal(done.ActivityReviewAttempts, &doneLedger)).To(Succeed())
			Expect(doneLedger.PendingCancelJobs).To(BeEmpty())
			Expect(doneLedger.BatchJobs).To(BeEmpty())
		})

		It("retains batch job ID and returns error when CancelBatchJob responds with 403 Forbidden, clearing only on 404", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTCANCEL403RETAIN0000"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.GeminiBatchTimeout = 5 * time.Minute
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, createRealTestMP4Bytes(GinkgoT(), 16))
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, createTinyTestJPEGBytes())

			submitTransport := testhelpers.NewMockTransport()
			submitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{"name": "batches/act-cancel-403", "metadata": map[string]any{"state": "JOB_STATE_RUNNING"}})
			attachGeminiClient(submitTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(submitTransport.Verify()).To(Succeed())

			now := time.Now().UTC()
			testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
				SessionID:                      sessionID,
				ProfileID:                      profile.ID,
				Status:                         "CANCELLED",
				ArchivedAt:                     &now,
				AutomaticProcessingCancelledAt: &now,
			})

			// Retry 1: Cancel returns 403 Forbidden -> MUST NOT treat remote job as ended; returns error and retains ID.
			forbiddenTransport := testhelpers.NewMockTransport()
			forbiddenTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-cancel-403:cancel").
				Reply(http.StatusForbidden).
				JSON(map[string]any{"error": map[string]any{"code": 403, "message": "permission denied", "status": "PERMISSION_DENIED"}})
			attachGeminiClient(forbiddenTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(HaveOccurred())
			Expect(forbiddenTransport.Verify()).To(Succeed())

			var mid db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&mid).Error).To(Succeed())
			var midLedger activityReviewWindowLedger
			Expect(json.Unmarshal(mid.ActivityReviewAttempts, &midLedger)).To(Succeed())
			Expect(midLedger.BatchJobs).To(HaveLen(1))
			Expect(midLedger.BatchJobs[0].JobName).To(Equal("batches/act-cancel-403"))

			// Retry 2: Cancel returns 404 Not Found -> remote job no longer exists -> clears batch_jobs and succeeds.
			notFoundTransport := testhelpers.NewMockTransport()
			notFoundTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-cancel-403:cancel").
				Reply(http.StatusNotFound).
				JSON(map[string]any{"error": map[string]any{"code": 404, "message": "not found", "status": "NOT_FOUND"}})
			attachGeminiClient(notFoundTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(notFoundTransport.Verify()).To(Succeed())

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			var doneLedger activityReviewWindowLedger
			Expect(json.Unmarshal(done.ActivityReviewAttempts, &doneLedger)).To(Succeed())
			Expect(doneLedger.BatchJobs).To(BeEmpty())
			Expect(doneLedger.PendingCancelJobs).To(BeEmpty())
		})

		It("returns error when enqueueing delayed cancel cleanup fails after sync completion so Asynq retry can drain pending_cancel_jobs", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261201-01JACTCLEANUPENQFAIL000"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			mp4Bytes := createRealTestMP4Bytes(GinkgoT(), 16)
			refBytes := createTinyTestJPEGBytes()
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			submitTransport := testhelpers.NewMockTransport()
			submitTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{"name": "batches/act-cleanup-enq-fail", "metadata": map[string]any{"state": "JOB_STATE_RUNNING"}})
			attachGeminiClient(submitTransport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(submitTransport.Verify()).To(Succeed())

			var mid db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&mid).Error).To(Succeed())
			var midLedger activityReviewWindowLedger
			Expect(json.Unmarshal(mid.ActivityReviewAttempts, &midLedger)).To(Succeed())
			Expect(midLedger.BatchJobs).To(HaveLen(1))
			midLedger.BatchJobs[0].SubmittedAt = time.Now().UTC().Add(-10 * time.Second)
			rawMid, err := json.Marshal(midLedger)
			Expect(err).NotTo(HaveOccurred())
			Expect(dbConn.Model(&mid).Update("activity_review_attempts", db.NullableJSONDocument(rawMid)).Error).To(Succeed())
			testhelpers.FlushRedis()

			// Swap in a closed QueueClient so schedulePendingBatchCancelCleanup fails deterministically.
			closedQueue := testhelpers.NewQueueClient()
			Expect(closedQueue.Close()).To(Succeed())
			origQueue := w.QueueClient
			w.QueueClient = closedQueue
			defer func() {
				w.QueueClient = origQueue
			}()

			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			winDoc, err := json.Marshal(activity.Observations{
				Version:       1,
				DurationSecs:  15,
				TargetState:   "identified",
				ActivityState: "exercise",
				Events: []activity.Observation{
					{Movement: "Air Squat", Unit: "reps", Start: 2, End: 4, Complete: true, Evidence: "completed before cleanup enqueue failure"},
				},
				Unassessed: []activity.Interval{},
			})
			Expect(err).NotTo(HaveOccurred())

			timeoutTransport := testhelpers.NewMockTransport()
			timeoutTransport.New(testGeminiBaseURL).
				Get("/v1beta/batches/act-cleanup-enq-fail").
				Reply(http.StatusOK).
				JSON(map[string]any{"name": "batches/act-cleanup-enq-fail", "metadata": map[string]any{"state": "JOB_STATE_RUNNING"}})
			timeoutTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-cleanup-enq-fail:cancel").
				Reply(http.StatusServiceUnavailable).
				JSON(map[string]any{"error": map[string]any{"code": 503, "message": "cancel unavailable"}})
			timeoutTransport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates":    []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "```movement_observations\n" + string(winDoc) + "\n```"}}}}},
					"usageMetadata": map[string]any{"promptTokenCount": 620, "candidatesTokenCount": 70, "totalTokenCount": 690},
				})
			attachGeminiClient(timeoutTransport)

			// Review finishes and commits "completed", then returns enqueue error so Asynq retries cleanup.
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(HaveOccurred())
			Expect(timeoutTransport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var completedSession db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&completedSession).Error).To(Succeed())
			Expect(string(completedSession.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			Expect(string(completedSession.ActivitySummary)).To(ContainSubstring(`"count": 1`))
			var completedLedger activityReviewWindowLedger
			Expect(json.Unmarshal(completedSession.ActivityReviewAttempts, &completedLedger)).To(Succeed())
			Expect(completedLedger.BatchJobs).To(BeEmpty())
			Expect(completedLedger.PendingCancelJobs).To(Equal([]string{"batches/act-cleanup-enq-fail"}))

			// Restore healthy QueueClient and run Asynq retry: doneEarly cleanup drains PendingCancelJobs with zero media downloads.
			w.QueueClient = origQueue
			cleanupTransport := testhelpers.NewMockTransport()
			cleanupTransport.New(testGeminiBaseURL).
				Post("/v1beta/batches/act-cleanup-enq-fail:cancel").
				Reply(http.StatusOK).
				JSON(map[string]any{})
			attachGeminiClient(cleanupTransport)

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(cleanupTransport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			var doneLedger activityReviewWindowLedger
			Expect(json.Unmarshal(done.ActivityReviewAttempts, &doneLedger)).To(Succeed())
			Expect(doneLedger.PendingCancelJobs).To(BeEmpty())
			Expect(doneLedger.BatchJobs).To(BeEmpty())
		})

		It("attaches structured schema and maxOutputTokens on activity review batches and recovers from attempt 1 parse failure via one synchronous retry", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261208-01JACTBATCHPARSERETRY0"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.activityReviewBatchPollDelay = func(int) time.Duration { return time.Minute }

			mp4Bytes := createRealTestMP4Bytes(GinkgoT(), 16)
			refBytes := createTinyTestJPEGBytes()
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			var batchCreateBody []byte
			submitBase := testhelpers.NewMockTransport()
			submitBase.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-parse-retry-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_RUNNING",
					},
				})
			attachGeminiClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.Contains(req.URL.Path, ":batchGenerateContent") && req.Body != nil {
					raw, readErr := io.ReadAll(req.Body)
					Expect(readErr).NotTo(HaveOccurred())
					req.Body = io.NopCloser(bytes.NewReader(raw))
					batchCreateBody = raw
				}
				return submitBase.RoundTrip(req)
			}))

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(submitBase.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var batchCreateReq struct {
				Batch struct {
					InputConfig struct {
						Requests struct {
							Requests []struct {
								Request struct {
									GenerationConfig struct {
										ResponseMIMEType string `json:"responseMimeType"`
										MaxOutputTokens  int32  `json:"maxOutputTokens"`
										ResponseSchema   struct {
											Required   []string `json:"required"`
											Properties map[string]struct {
												Items *struct {
													Properties map[string]struct {
														Maximum *float64 `json:"maximum"`
													} `json:"properties"`
												} `json:"items"`
											} `json:"properties"`
										} `json:"responseSchema"`
									} `json:"generationConfig"`
								} `json:"request"`
							} `json:"requests"`
						} `json:"requests"`
					} `json:"inputConfig"`
				} `json:"batch"`
			}
			Expect(json.Unmarshal(batchCreateBody, &batchCreateReq)).To(Succeed())
			reqs := batchCreateReq.Batch.InputConfig.Requests.Requests
			Expect(reqs).To(HaveLen(1))
			genCfg := reqs[0].Request.GenerationConfig
			Expect(genCfg.ResponseMIMEType).To(Equal("application/json"))
			Expect(genCfg.MaxOutputTokens).To(Equal(video_analysis.ActivityReviewMaxOutputTokens))
			Expect(genCfg.ResponseSchema.Required).To(Equal([]string{"target_state", "activity_state", "events", "unassessed"}))
			Expect(genCfg.ResponseSchema.Properties).NotTo(HaveKey("version"))
			Expect(genCfg.ResponseSchema.Properties["events"].Items.Properties["start_secs"].Maximum).To(HaveValue(Equal(video_analysis.ActivityReviewMaxTimestampSecs)))

			// Poll turn: batch attempt 1 returns off-schema JSON; worker triggers one synchronous attempt 2 retry and completes.
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, mp4Bytes)
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, refBytes)

			var syncRetryBody []byte
			pollBase := testhelpers.NewMockTransport()
			pollBase.New(testGeminiBaseURL).
				Get("/v1beta/batches/act-parse-retry-1").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-parse-retry-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates": []any{map[string]any{
												"finishReason": "STOP",
												"content":      map[string]any{"parts": []any{map[string]any{"text": `{"activities":[{"type":"Air Squat"}]}`}}},
											}},
											"usageMetadata": map[string]any{"promptTokenCount": 700, "candidatesTokenCount": 40, "totalTokenCount": 740},
										},
									},
								},
							},
						},
					},
				})
			pollBase.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []any{map[string]any{
						"finishReason": "STOP",
						"content":      map[string]any{"parts": []any{map[string]any{"text": `{"target_state":"identified","activity_state":"exercise","events":[{"movement":"Air Squat","unit":"reps","start_secs":2.0,"end_secs":4.5,"complete":true,"evidence":"sync recovery rep"}],"unassessed":[]}`}}},
					}},
					"usageMetadata": map[string]any{"promptTokenCount": 650, "candidatesTokenCount": 60, "totalTokenCount": 710},
				})
			attachGeminiClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.Contains(req.URL.Path, ":generateContent") && req.Body != nil {
					raw, readErr := io.ReadAll(req.Body)
					Expect(readErr).NotTo(HaveOccurred())
					req.Body = io.NopCloser(bytes.NewReader(raw))
					syncRetryBody = raw
				}
				return pollBase.RoundTrip(req)
			}))

			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(pollBase.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())
			Expect(string(syncRetryBody)).To(ContainSubstring(`"responseMimeType":"application/json"`))
			Expect(string(syncRetryBody)).To(ContainSubstring(`"maxOutputTokens":8192`))

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"review_state": "completed"`))
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"count": 1`))

			var ledger activityReviewWindowLedger
			Expect(json.Unmarshal(done.ActivityReviewAttempts, &ledger)).To(Succeed())
			Expect(ledger.BatchJobs).To(BeEmpty())
			Expect(ledger.Windows).To(HaveLen(1))
			Expect(ledger.Windows[0].State).To(Equal("completed"))
			Expect(ledger.Windows[0].ReservedAttempts).To(Equal(2))
		})

		It("marks an activity review batch window failed as partial after attempt 1 batch and attempt 2 sync parse failures without a third attempt", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg not found in PATH")
			}
			const sessionID = "WOD-20261208-01JACTBATCHPARSEFAIL20"
			rows, mergedObject, refURI := seedActivityReviewSession(sessionID)
			w.QueueClient = nil // exercise blocking batch path too

			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+mergedObject, createRealTestMP4Bytes(GinkgoT(), 16))
			testhelpers.MockGCSDownloadWithBody(storageTransport, refURI, createTinyTestJPEGBytes())

			transport := testhelpers.NewMockTransport()
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name": "batches/act-parse-fail-1",
					"metadata": map[string]any{
						"state": "JOB_STATE_SUCCEEDED",
						"output": map[string]any{
							"inlinedResponses": map[string]any{
								"inlinedResponses": []any{
									map[string]any{
										"response": map[string]any{
											"candidates": []any{map[string]any{
												"finishReason": "STOP",
												"content":      map[string]any{"parts": []any{map[string]any{"text": "not json"}}},
											}},
											"usageMetadata": map[string]any{"promptTokenCount": 700, "candidatesTokenCount": 15, "totalTokenCount": 715},
										},
									},
								},
							},
						},
					},
				})
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains("(0.000000, 15.000000]").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []any{map[string]any{
						"finishReason": "STOP",
						"content":      map[string]any{"parts": []any{map[string]any{"text": `{"wrong":"shape"}`}}},
					}},
					"usageMetadata": map[string]any{"promptTokenCount": 650, "candidatesTokenCount": 18, "totalTokenCount": 668},
				})
			attachGeminiClient(transport)

			payload, err := json.Marshal(activityReviewPayload{
				SessionID:     sessionID,
				ProfileID:     profile.ID,
				SourceVersion: activity.SourceVersion(rows),
				Object:        mergedObject,
				Generation:    1,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payload))).To(Succeed())
			Expect(transport.Verify()).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var done db.Session
			Expect(dbConn.Where("session_id = ?", sessionID).First(&done).Error).To(Succeed())
			Expect(string(done.ActivitySummary)).To(ContainSubstring(`"review_state": "partial"`))

			var ledger activityReviewWindowLedger
			Expect(json.Unmarshal(done.ActivityReviewAttempts, &ledger)).To(Succeed())
			Expect(ledger.Windows).To(HaveLen(1))
			Expect(ledger.Windows[0].State).To(Equal("failed"))
			Expect(ledger.Windows[0].ReservedAttempts).To(Equal(2))
			Expect(ledger.Windows[0].LastStage).To(Equal("parse"))
			Expect(ledger.Windows[0].LastError).To(ContainSubstring("missing required arrays"))
		})
	})
})
