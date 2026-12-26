package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
)

var _ = Describe("chunk debug re-analysis over Cloud Tasks", Ordered, ContinueOnFailure, func() {
	const (
		ctAPI         = "https://cloudtasks.googleapis.com"
		ctQueue       = "projects/test/locations/as/queues/chunk-debug-reanalysis"
		geminiBaseURL = "https://example.test"
		bucket        = "test-bucket"
		sessionS      = "WOD-20261225-01JCHUNKWORKER0000000000"
	)

	var (
		w         *Worker
		transport *testhelpers.MockTransport
		ctService *cloudtasks.Service
		profile   db.Profile
		chunk     db.ChunkAnalysisResult
	)

	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
		var err error
		ctService, err = cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: transport}))
		Expect(err).NotTo(HaveOccurred())
	})

	BeforeEach(func() {
		transport.Reset()
		dbConn := ensureWorkerTestDB()
		testhelpers.CleanupDB(dbConn)
		gcsClient, err := testhelpers.NewStorageClient(bucket, transport)
		Expect(err).NotTo(HaveOccurred())
		geminiClient := newTestGeminiClient(transport, func(opts *gemini.Options) {
			opts.BaseURL = geminiBaseURL
		})
		w = &Worker{
			DB:            dbConn,
			StorageClient: gcsClient,
			GeminiClient:  geminiClient,
			BucketName:    bucket,
			logger:        zap.NewNop(),
			QueueClient: NewRoutingQueueClient(nil, ctService, CloudTasksConfig{
				EnabledTypes:   []string{TypeChunkDebugReanalysis},
				QueuePaths:     map[string]string{TypeChunkDebugReanalysis: ctQueue},
				TargetURL:      "https://worker-http.run.app/tasks",
				ServiceAccount: "run-sa@test.iam.gserviceaccount.com",
			}),
		}
		profile = testhelpers.CreateProfile(w.DB, &db.Profile{})
		testhelpers.CreateSession(w.DB, &db.Session{SessionID: sessionS, ProfileID: profile.ID, WorkoutType: "wod"})
		chunk = testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{
			SessionID: sessionS, ProfileID: profile.ID, Status: "COMPLETED", ExerciseType: "Burpee",
		})
	})

	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
	})

	postTask := func(runID uint) *httptest.ResponseRecorder {
		payload, err := json.Marshal(ChunkDebugReanalysisPayload{RunID: runID})
		Expect(err).NotTo(HaveOccurred())
		env, err := json.Marshal(CloudTasksTaskEnvelope{
			Type:           TypeChunkDebugReanalysis,
			Payload:        payload,
			MaxRetry:       0,
			TimeoutSeconds: int64(ChunkDebugCloudTimeout / time.Second),
		})
		Expect(err).NotTo(HaveOccurred())
		req := httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(env))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(cloudTasksNameHeader, "task-1")
		rec := httptest.NewRecorder()
		w.NewHTTPTaskHandler().ServeHTTP(rec, req)
		return rec
	}

	It("claims a cloud_tasks run, completes via HTTP /tasks, ignores duplicate delivery, and skips Redis worker", func() {
		start, end := 10.0, 20.0
		objName := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, sessionS)
		sourceURI := "gs://" + bucket + "/" + objName
		targetChunk := testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{
			SessionID: sessionS, ProfileID: profile.ID, Status: "COMPLETED",
			MediaStartSecs: &start, MediaEndSecs: &end, FilePath: sourceURI,
		})
		future := time.Now().UTC().Add(2 * time.Minute)
		expires := time.Now().UTC().Add(time.Hour)
		run := testhelpers.CreateChunkReanalysisRun(w.DB, &db.ChunkReanalysisRun{
			SessionID:             sessionS,
			ProfileID:             profile.ID,
			ChunkAnalysisResultID: targetChunk.ID,
			ClientRequestID:       "ct-run-complete",
			TaskID:                "ct-task-complete",
			QueueBackend:          "cloud_tasks",
			NextCheckAt:           &future,
			Status:                db.ChunkReanalysisStatusQueued,
			SourceGCSURI:          sourceURI,
			GeminiFileURI:         geminiBaseURL + "/v1beta/files/cached-1",
			GeminiFileName:        "files/cached-1",
			GeminiMIMEType:        "video/mp4",
			GeminiFileExpiresAt:   &expires,
			SourceContextSnapshot: db.JSONDocument(`{}`),
		})

		// Redis worker must ignore cloud_tasks-owned rows.
		task, err := NewChunkDebugReanalysisTask(run.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(w.HandleChunkDebugReanalysisTask(context.Background(), task)).To(Succeed())
		var untouched db.ChunkReanalysisRun
		Expect(w.DB.First(&untouched, run.ID).Error).To(Succeed())
		Expect(untouched.Status).To(Equal(db.ChunkReanalysisStatusQueued))
		Expect(untouched.ExecutionBackend).To(BeEmpty())

		testhelpers.MockGCSListObjects(transport, bucket, fmt.Sprintf("videos/%d/%s/", profile.ID, sessionS), []string{objName})
		transport.New(geminiBaseURL).Get("/v1beta/files/cached-1").Reply(http.StatusOK).JSON(map[string]any{
			"name":     "files/cached-1",
			"uri":      geminiBaseURL + "/v1beta/files/cached-1",
			"mimeType": "video/mp4",
			"state":    "ACTIVE",
		})
		transport.New(geminiBaseURL).Post("/v1beta/models/" + gemini.ModelCarbon4 + ":generateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"parts": []map[string]any{{"text": "[EXERCISE: Burpee]\nGood pace.\n```observed_signals\n{\"movement\":\"Burpee\",\"rep_count\":4}\n```"}},
					},
				}},
				"usageMetadata": map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15},
			})

		rec := postTask(run.ID)
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())

		var finished db.ChunkReanalysisRun
		Expect(w.DB.First(&finished, run.ID).Error).To(Succeed())
		Expect(finished.ExecutionBackend).To(Equal("cloud_tasks"))
		Expect(finished.Status).To(Equal(db.ChunkReanalysisStatusCompleted))
		Expect(finished.NextCheckAt).To(BeNil())

		// Duplicate delivery is a no-op HTTP 200.
		dup := postTask(run.ID)
		Expect(dup.Code).To(Equal(http.StatusOK))
	})

	It("records terminal FAILED and returns HTTP 200 without auto-retry on post-claim AI failure", func() {
		start, end := 10.0, 20.0
		objName := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, sessionS)
		sourceURI := "gs://" + bucket + "/" + objName
		targetChunk := testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{
			SessionID: sessionS, ProfileID: profile.ID, Status: "COMPLETED",
			MediaStartSecs: &start, MediaEndSecs: &end, FilePath: sourceURI,
		})
		future := time.Now().UTC().Add(2 * time.Minute)
		expires := time.Now().UTC().Add(time.Hour)
		run := testhelpers.CreateChunkReanalysisRun(w.DB, &db.ChunkReanalysisRun{
			SessionID:             sessionS,
			ProfileID:             profile.ID,
			ChunkAnalysisResultID: targetChunk.ID,
			ClientRequestID:       "ct-run-fail",
			TaskID:                "ct-task-fail",
			QueueBackend:          "cloud_tasks",
			NextCheckAt:           &future,
			Status:                db.ChunkReanalysisStatusQueued,
			SourceGCSURI:          sourceURI,
			GeminiFileURI:         geminiBaseURL + "/v1beta/files/cached-fail",
			GeminiFileName:        "files/cached-fail",
			GeminiMIMEType:        "video/mp4",
			GeminiFileExpiresAt:   &expires,
			SourceContextSnapshot: db.JSONDocument(`{}`),
		})

		testhelpers.MockGCSListObjects(transport, bucket, fmt.Sprintf("videos/%d/%s/", profile.ID, sessionS), []string{objName})
		transport.New(geminiBaseURL).Get("/v1beta/files/cached-fail").Reply(http.StatusOK).JSON(map[string]any{
			"name":     "files/cached-fail",
			"uri":      geminiBaseURL + "/v1beta/files/cached-fail",
			"mimeType": "video/mp4",
			"state":    "ACTIVE",
		})
		transport.New(geminiBaseURL).Post("/v1beta/models/" + gemini.ModelCarbon4 + ":generateContent").
			Reply(http.StatusInternalServerError).
			JSON(map[string]any{"error": map[string]any{"code": 500, "message": "boom"}})

		rec := postTask(run.ID)
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())

		var finished db.ChunkReanalysisRun
		Expect(w.DB.First(&finished, run.ID).Error).To(Succeed())
		Expect(finished.ExecutionBackend).To(Equal("cloud_tasks"))
		Expect(finished.Status).To(Equal(db.ChunkReanalysisStatusFailed))
		Expect(finished.NextCheckAt).To(BeNil())
	})

	It("returns 503 db_busy pre-claim when DB pool is saturated", func() {
		future := time.Now().UTC().Add(2 * time.Minute)
		run := testhelpers.CreateChunkReanalysisRun(w.DB, &db.ChunkReanalysisRun{
			SessionID: sessionS, ProfileID: profile.ID, ChunkAnalysisResultID: chunk.ID,
			ClientRequestID: "ct-busy", TaskID: "ct-busy-task", QueueBackend: "cloud_tasks",
			NextCheckAt: &future, Status: db.ChunkReanalysisStatusQueued,
		})

		sqlDB, err := w.DB.DB()
		Expect(err).NotTo(HaveOccurred())
		prevMax := sqlDB.Stats().MaxOpenConnections
		sqlDB.SetMaxOpenConns(1)
		defer sqlDB.SetMaxOpenConns(prevMax)

		conn, err := sqlDB.Conn(context.Background())
		Expect(err).NotTo(HaveOccurred())
		defer conn.Close()

		rec := postTask(run.ID)
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(rec.Header().Get("Retry-After")).To(Equal("30"))
		Expect(rec.Body.String()).To(ContainSubstring("db_busy"))
	})

	It("cancels archived sessions without running analysis", func() {
		now := time.Now().UTC()
		testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			SessionID: sessionS, ProfileID: profile.ID, Status: "COMPLETED", ArchivedAt: &now,
		})
		future := now.Add(2 * time.Minute)
		run := testhelpers.CreateChunkReanalysisRun(w.DB, &db.ChunkReanalysisRun{
			SessionID: sessionS, ProfileID: profile.ID, ChunkAnalysisResultID: chunk.ID,
			ClientRequestID: "ct-archived", TaskID: "ct-archived-task", QueueBackend: "cloud_tasks",
			NextCheckAt: &future, Status: db.ChunkReanalysisStatusQueued,
		})
		rec := postTask(run.ID)
		Expect(rec.Code).To(Equal(http.StatusOK))
		var got db.ChunkReanalysisRun
		Expect(w.DB.First(&got, run.ID).Error).To(Succeed())
		Expect(got.Status).To(Equal("CANCELLED"))
		Expect(got.SafeError).To(Equal("SESSION_ARCHIVED"))
		Expect(got.NextCheckAt).To(BeNil())
	})

	It("preserves cloud_tasks chunk_reanalysis_runs in retireRedisOnlyRuns", func() {
		future := time.Now().UTC().Add(2 * time.Minute)
		cloudRun := testhelpers.CreateChunkReanalysisRun(w.DB, &db.ChunkReanalysisRun{
			SessionID: sessionS, ProfileID: profile.ID, ChunkAnalysisResultID: chunk.ID,
			ClientRequestID: "ct-keep", TaskID: "ct-keep-task", QueueBackend: "cloud_tasks",
			NextCheckAt: &future, Status: db.ChunkReanalysisStatusQueued,
		})
		Expect(w.retireRedisOnlyRuns(context.Background())).To(Succeed())
		var got db.ChunkReanalysisRun
		Expect(w.DB.First(&got, cloudRun.ID).Error).To(Succeed())
		Expect(got.Status).To(Equal(db.ChunkReanalysisStatusQueued))
	})

	It("reconciles overdue QUEUED deliveries, expired RUNNING leases, and archived sessions", func() {
		past := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)

		missingRun := testhelpers.CreateChunkReanalysisRun(w.DB, &db.ChunkReanalysisRun{
			SessionID: sessionS, ProfileID: profile.ID, ChunkAnalysisResultID: chunk.ID,
			ClientRequestID: "rec-missing", TaskID: "rec-missing-task", QueueBackend: "cloud_tasks",
			NextCheckAt: &past, Status: db.ChunkReanalysisStatusQueued,
		})
		transport.New(ctAPI).Get("/v2/" + ctQueue + "/tasks/" + sanitizeCloudTaskID("rec-missing-task")).
			Reply(http.StatusNotFound).BodyString("{}")

		chunk2 := testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{SessionID: sessionS, ProfileID: profile.ID, Status: "COMPLETED"})
		presentRun := testhelpers.CreateChunkReanalysisRun(w.DB, &db.ChunkReanalysisRun{
			SessionID: sessionS, ProfileID: profile.ID, ChunkAnalysisResultID: chunk2.ID,
			ClientRequestID: "rec-present", TaskID: "rec-present-task", QueueBackend: "cloud_tasks",
			NextCheckAt: &past, Status: db.ChunkReanalysisStatusQueued,
		})
		transport.New(ctAPI).Get("/v2/" + ctQueue + "/tasks/" + sanitizeCloudTaskID("rec-present-task")).
			Reply(http.StatusOK).BodyString("{}")

		chunk3 := testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{SessionID: sessionS, ProfileID: profile.ID, Status: "COMPLETED"})
		deniedRun := testhelpers.CreateChunkReanalysisRun(w.DB, &db.ChunkReanalysisRun{
			SessionID: sessionS, ProfileID: profile.ID, ChunkAnalysisResultID: chunk3.ID,
			ClientRequestID: "rec-denied", TaskID: "rec-denied-task", QueueBackend: "cloud_tasks",
			NextCheckAt: &past, Status: db.ChunkReanalysisStatusQueued,
		})
		transport.New(ctAPI).Get("/v2/" + ctQueue + "/tasks/" + sanitizeCloudTaskID("rec-denied-task")).
			Reply(http.StatusForbidden).BodyString(`{"error":{"code":403}}`)

		chunk4 := testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{SessionID: sessionS, ProfileID: profile.ID, Status: "COMPLETED"})
		expiredRun := testhelpers.CreateChunkReanalysisRun(w.DB, &db.ChunkReanalysisRun{
			SessionID: sessionS, ProfileID: profile.ID, ChunkAnalysisResultID: chunk4.ID,
			ClientRequestID: "rec-expired", TaskID: "rec-expired-task", QueueBackend: "cloud_tasks",
			NextCheckAt: &past, Status: db.ChunkReanalysisStatusRunning,
		})

		archivedSID := "WOD-20261225-01JCHUNKARCHIVED000000"
		now := time.Now().UTC()
		testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			SessionID: archivedSID, ProfileID: profile.ID, Status: "COMPLETED", ArchivedAt: &now,
		})
		archivedChunk := testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{SessionID: archivedSID, ProfileID: profile.ID, Status: "COMPLETED"})
		archivedRun := testhelpers.CreateChunkReanalysisRun(w.DB, &db.ChunkReanalysisRun{
			SessionID: archivedSID, ProfileID: profile.ID, ChunkAnalysisResultID: archivedChunk.ID,
			ClientRequestID: "rec-archived", TaskID: "rec-archived-task", QueueBackend: "cloud_tasks",
			NextCheckAt: &past, Status: db.ChunkReanalysisStatusQueued,
		})

		err := w.recoverChunkDebugReanalyses(context.Background())
		Expect(err).To(HaveOccurred())

		var gotMissing, gotPresent, gotDenied, gotExpired, gotArchived db.ChunkReanalysisRun
		Expect(w.DB.First(&gotMissing, missingRun.ID).Error).To(Succeed())
		Expect(gotMissing.Status).To(Equal(db.ChunkReanalysisStatusFailed))
		Expect(gotMissing.NextCheckAt).To(BeNil())

		Expect(w.DB.First(&gotPresent, presentRun.ID).Error).To(Succeed())
		Expect(gotPresent.Status).To(Equal(db.ChunkReanalysisStatusQueued))
		Expect(gotPresent.NextCheckAt.After(past)).To(BeTrue())

		Expect(w.DB.First(&gotDenied, deniedRun.ID).Error).To(Succeed())
		Expect(gotDenied.Status).To(Equal(db.ChunkReanalysisStatusFailed))
		Expect(gotDenied.NextCheckAt).To(BeNil())

		Expect(w.DB.First(&gotExpired, expiredRun.ID).Error).To(Succeed())
		Expect(gotExpired.Status).To(Equal(db.ChunkReanalysisStatusFailed))
		Expect(gotExpired.NextCheckAt).To(BeNil())

		Expect(w.DB.First(&gotArchived, archivedRun.ID).Error).To(Succeed())
		Expect(gotArchived.Status).To(Equal("CANCELLED"))
		Expect(gotArchived.SafeError).To(Equal("SESSION_ARCHIVED"))
		Expect(gotArchived.NextCheckAt).To(BeNil())
	})

	It("rejects invalid Cloud Tasks envelopes with SkipRetry", func() {
		Expect(w.executeChunkDebugReanalysis(context.Background(), asynq.NewTask(TypeChunkDebugReanalysis, []byte(`{}`)), "cloud_tasks")).To(MatchError(asynq.SkipRetry))
	})
})
