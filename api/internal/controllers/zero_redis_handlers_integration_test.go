package controllers_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/config"
	"github.com/wod-strategist/api/internal/controllers"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/worker"
	"github.com/wod-strategist/api/internal/workoutprogress"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
)

var _ = Describe("GET /api/v1/processing-capabilities", func() {
	const path = "/api/v1/processing-capabilities"

	BeforeEach(func() { resetControllerTestState() })

	It("requires authentication", func() {
		router := newTestRouter(controllers.Config{})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		Expect(rec.Code).To(Equal(http.StatusUnauthorized))
	})

	DescribeTable("reports whether direct upload and legacy processing are available", func(enabled bool) {
		var fallback worker.QueueClient
		if enabled {
			client := testhelpers.NewQueueClient()
			DeferCleanup(client.Close)
			fallback = client
		}
		router := newTestRouter(controllers.Config{
			QueueClient: worker.NewRoutingQueueClient(fallback, nil, worker.CloudTasksConfig{}),
		})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, newAuthorizedJSONRequest(http.MethodGet, path, ""))
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Header().Get("Cache-Control")).To(Equal("no-store"))
		body := decodeMapBody(rec)
		Expect(body["legacy_processing_enabled"]).To(Equal(enabled))
		Expect(body["chunk_reanalysis_enabled"]).To(BeFalse())
	},
		Entry("with Redis", true),
		Entry("without Redis", false),
	)

	It("reports chunk_reanalysis_enabled independently when routed to Cloud Tasks without Redis", func() {
		router := newTestRouter(controllers.Config{
			EnableChunkReanalysis: true,
			QueueClient: worker.NewRoutingQueueClient(nil, nil, worker.CloudTasksConfig{
				EnabledTypes: []string{worker.TypeChunkDebugReanalysis},
				QueuePaths:   map[string]string{worker.TypeChunkDebugReanalysis: "projects/test/locations/as/queues/chunk-debug-reanalysis"},
			}),
		})
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, newAuthorizedJSONRequest(http.MethodGet, path, ""))
		Expect(rec.Code).To(Equal(http.StatusOK))
		body := decodeMapBody(rec)
		Expect(body["legacy_processing_enabled"]).To(BeFalse())
		Expect(body["chunk_reanalysis_enabled"]).To(BeTrue())
	})
})

var _ = Describe("Zero-Redis controller guards", func() {
	const (
		zeroRedisSessionID = "WOD-20261223-01JZEROREDISGUARDS0000000"
		coordQueue         = "projects/test/locations/as/queues/media-coordinate"
		coordEndpoint      = "/v2/" + coordQueue + "/tasks"
	)

	var (
		router    *gin.Engine
		transport *testhelpers.MockTransport
		profile   db.Profile
		owner     db.User
		otherUser db.User
		chunk     db.ChunkAnalysisResult
		analysis  db.AnalysisResult
	)

	BeforeEach(func() {
		ensureTestDB()
		testhelpers.CleanupDB(dbConn)
		testhelpers.FlushRedis()

		profile = testhelpers.CreateProfile(dbConn, &db.Profile{})
		Expect(dbConn.First(&owner, profile.UserID).Error).To(Succeed())
		otherProfile := testhelpers.CreateProfile(dbConn, &db.Profile{})
		Expect(dbConn.First(&otherUser, otherProfile.UserID).Error).To(Succeed())

		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:      zeroRedisSessionID,
			ProfileID:      profile.ID,
			WorkoutType:    "wod",
			WODDescription: "original plan",
			MovementHints:  db.JSONDocument(`["Air Squat"]`),
		})
		_, progressRaw := progressFixture("zero-redis-source")
		analysis = testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:       zeroRedisSessionID,
			ProfileID:       profile.ID,
			Status:          "COMPLETED",
			Output:          "original output",
			WorkoutProgress: progressRaw,
		})
		start, end := 0.0, 10.0
		chunk = testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       zeroRedisSessionID,
			ProfileID:       profile.ID,
			Status:          "COMPLETED",
			FilePath:        "gs://test-bucket/completed.mp4",
			ExerciseType:    "Air Squat",
			Output:          "original chunk output",
			ObservedSignals: `{"movement":"Air Squat"}`,
			MediaStartSecs:  &start,
			MediaEndSecs:    &end,
		})
		testhelpers.CreatePerformanceRecord(dbConn, &db.PerformanceRecord{
			ProfileID:     profile.ID,
			AnalysisID:    analysis.ID,
			SessionID:     zeroRedisSessionID,
			IntervalID:    "interval-1",
			SourceVersion: "zero-redis-source",
			Movement:      "Air Squat",
			StartSecs:     0,
			EndSecs:       10,
			Reps:          workoutprogress.IntPtr(5),
		})

		transport = testhelpers.NewMockTransport()
		storageClient, err := testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		ctService, err := cloudtasks.NewService(GinkgoT().Context(), option.WithHTTPClient(&http.Client{Transport: transport}))
		Expect(err).NotTo(HaveOccurred())
		queue := worker.NewRoutingQueueClient(nil, ctService, worker.CloudTasksConfig{
			EnabledTypes: []string{
				config.CloudTasksTaskActivityReview,
				config.CloudTasksTaskSensorTelemetry,
				config.CloudTasksTaskAnalysisSummary,
				config.CloudTasksTaskAnalysisEnrichment,
				config.CloudTasksTaskGenerateHardSub,
				config.CloudTasksTaskInjuryAnalysis,
				config.CloudTasksTaskPrepareChunk,
				config.CloudTasksTaskPrepareAnalysis,
				config.CloudTasksTaskPass2Poll,
				config.CloudTasksTaskPass2Segment,
				config.CloudTasksTaskFinalize,
				config.CloudTasksTaskVideoAnalysis,
				config.CloudTasksTaskChunkAnalysis,
				config.CloudTasksTaskCoordinate,
			},
			QueuePaths: map[string]string{
				worker.TypeActivityReview:           "projects/test/locations/as/queues/activity-review",
				worker.TypeSensorTelemetry:          "projects/test/locations/as/queues/sensor",
				worker.TypeAnalysisSummary:          "projects/test/locations/as/queues/summary",
				worker.TypeAnalysisEnrichment:       "projects/test/locations/as/queues/enrichment",
				worker.TypeGenerateHardSub:          "projects/test/locations/as/queues/hardsub",
				worker.TypeInjuryAnalysis:           "projects/test/locations/as/queues/injury",
				worker.TypePrepareRecordingChunk:    "projects/test/locations/as/queues/prepare-chunk",
				worker.TypePrepareAnalysisVideo:     "projects/test/locations/as/queues/prepare-analysis",
				worker.TypeRecordingPass2Poll:       "projects/test/locations/as/queues/pass2-poll",
				worker.TypeRecordingPass2Segment:    "projects/test/locations/as/queues/pass2-segment",
				worker.TypeRecordingFinalize:        "projects/test/locations/as/queues/finalize",
				worker.TypeVideoAnalysis:            "projects/test/locations/as/queues/video-analysis",
				worker.TypeChunkAnalysisWithSession: "projects/test/locations/as/queues/chunk-analysis",
				worker.TypeCoordinateRecordingMedia: coordQueue,
			},
			TargetURL:      "https://worker-http.run.app/tasks",
			ServiceAccount: "run-sa@test.iam.gserviceaccount.com",
		})
		Expect(queue.HasFallbackQueue()).To(BeFalse())

		router = newTestRouterWithAuthService(controllers.Config{
			QueueClient:             queue,
			StorageClient:           storageClient,
			BucketName:              "test-bucket",
			EnableChunkReanalysis:   true,
			EnableSessionReanalysis: true,
			EnableAgenticHighlights: true,
		})
	})

	type pausedEndpoint struct {
		name             string
		method           string
		path             func() string
		wrongOwnerStatus int
		makeRequest      func(user *db.User) *http.Request
	}

	makeJSONReq := func(path, body string, user *db.User) *http.Request {
		if user == nil {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			return req
		}
		return newAuthorizedJSONRequest(http.MethodPost, path, body, user)
	}

	makeUploadReq := func(user *db.User) *http.Request {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)
		Expect(writer.WriteField("session_id", zeroRedisSessionID)).To(Succeed())
		Expect(writer.WriteField("profile_id", fmt.Sprint(profile.ID))).To(Succeed())
		part, err := writer.CreateFormFile("file", "video.mp4")
		Expect(err).NotTo(HaveOccurred())
		_, err = part.Write([]byte("video bytes"))
		Expect(err).NotTo(HaveOccurred())
		Expect(writer.Close()).To(Succeed())
		req := httptest.NewRequest(http.MethodPost, "/api/v1/upload", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		if user != nil {
			authorizeRequest(req, user)
		}
		return req
	}

	pausedEndpoints := []pausedEndpoint{
		{
			name:             "POST /upload",
			path:             func() string { return "/api/v1/upload" },
			wrongOwnerStatus: http.StatusForbidden,
			makeRequest:      makeUploadReq,
		},
		{
			name:             "POST /upload-complete",
			path:             func() string { return "/api/v1/upload-complete" },
			wrongOwnerStatus: http.StatusForbidden,
			makeRequest: func(user *db.User) *http.Request {
				body := fmt.Sprintf(`{"session_id":%q,"gcs_uri":"gs://test-bucket/videos/%d/%s/video.mp4","movements":["Burpee"],"wod_description":"new plan","appearance_hints":"new look","profile_id":%d}`, zeroRedisSessionID, profile.ID, zeroRedisSessionID, profile.ID)
				return makeJSONReq("/api/v1/upload-complete", body, user)
			},
		},
		{
			name:             "POST /retry-analysis (legacy)",
			path:             func() string { return "/api/v1/retry-analysis" },
			wrongOwnerStatus: http.StatusForbidden,
			makeRequest: func(user *db.User) *http.Request {
				body := fmt.Sprintf(`{"session_id":%q,"profile_id":%d}`, zeroRedisSessionID, profile.ID)
				return makeJSONReq("/api/v1/retry-analysis", body, user)
			},
		},
		{
			name:             "POST /generate-highlight",
			path:             func() string { return "/api/v1/generate-highlight" },
			wrongOwnerStatus: http.StatusForbidden,
			makeRequest: func(user *db.User) *http.Request {
				body := fmt.Sprintf(`{"session_id":%q,"profile_id":%d,"max_duration":30}`, zeroRedisSessionID, profile.ID)
				return makeJSONReq("/api/v1/generate-highlight", body, user)
			},
		},
		{
			name:             "POST /verify-highlights",
			path:             func() string { return "/api/v1/verify-highlights" },
			wrongOwnerStatus: http.StatusForbidden,
			makeRequest: func(user *db.User) *http.Request {
				body := fmt.Sprintf(`{"session_id":%q}`, zeroRedisSessionID)
				return makeJSONReq("/api/v1/verify-highlights", body, user)
			},
		},
		{
			name: "POST /sessions/:id/chunks/:cid/reanalyses",
			path: func() string {
				return fmt.Sprintf("/api/v1/sessions/%s/chunks/%d/reanalyses", zeroRedisSessionID, chunk.ID)
			},
			wrongOwnerStatus: http.StatusNotFound,
			makeRequest: func(user *db.User) *http.Request {
				path := fmt.Sprintf("/api/v1/sessions/%s/chunks/%d/reanalyses", zeroRedisSessionID, chunk.ID)
				return makeJSONReq(path, `{"client_request_id":"req-chunk-1","appearance_hints":"mutated"}`, user)
			},
		},
		{
			name:             "POST /sessions/:id/chunks/batch-reanalyses",
			path:             func() string { return fmt.Sprintf("/api/v1/sessions/%s/chunks/batch-reanalyses", zeroRedisSessionID) },
			wrongOwnerStatus: http.StatusForbidden,
			makeRequest: func(user *db.User) *http.Request {
				path := fmt.Sprintf("/api/v1/sessions/%s/chunks/batch-reanalyses", zeroRedisSessionID)
				body := fmt.Sprintf(`{"client_request_id":"req-batch-1","chunk_ids":[%d],"appearance_hints":"mutated"}`, chunk.ID)
				return makeJSONReq(path, body, user)
			},
		},
		{
			name:             "POST /sessions/:id/reanalyses",
			path:             func() string { return fmt.Sprintf("/api/v1/sessions/%s/reanalyses", zeroRedisSessionID) },
			wrongOwnerStatus: http.StatusForbidden,
			makeRequest: func(user *db.User) *http.Request {
				path := fmt.Sprintf("/api/v1/sessions/%s/reanalyses", zeroRedisSessionID)
				return makeJSONReq(path, `{"client_request_id":"req-session-1","appearance_hints":"mutated"}`, user)
			},
		},
		{
			name:             "POST /sessions/:id/recognition-reviews",
			path:             func() string { return fmt.Sprintf("/api/v1/sessions/%s/recognition-reviews", zeroRedisSessionID) },
			wrongOwnerStatus: http.StatusForbidden,
			makeRequest: func(user *db.User) *http.Request {
				path := fmt.Sprintf("/api/v1/sessions/%s/recognition-reviews", zeroRedisSessionID)
				return makeJSONReq(path, `{}`, user)
			},
		},
	}

	It("enforces auth, ownership, archive checks, and returns 409 FEATURE_PAUSED with zero side effects", func() {
		for _, ep := range pausedEndpoints {
			By(ep.name + " rejects unauthenticated")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, ep.makeRequest(nil))
			Expect(rec.Code).To(Equal(http.StatusUnauthorized), ep.name+": "+rec.Body.String())

			By(ep.name + " rejects wrong owner")
			rec = httptest.NewRecorder()
			router.ServeHTTP(rec, ep.makeRequest(&otherUser))
			Expect(rec.Code).To(Equal(ep.wrongOwnerStatus), ep.name+": "+rec.Body.String())

			By(ep.name + " rejects archived session before FEATURE_PAUSED")
			now := time.Now().UTC()
			Expect(dbConn.Model(&analysis).UpdateColumn("archived_at", &now).Error).To(Succeed())
			rec = httptest.NewRecorder()
			router.ServeHTTP(rec, ep.makeRequest(&owner))
			Expect(rec.Code).To(Equal(http.StatusConflict), ep.name+": "+rec.Body.String())
			Expect(decodeMapBody(rec)["error_code"]).To(Equal("SESSION_ARCHIVED"), ep.name)
			Expect(dbConn.Model(&analysis).UpdateColumn("archived_at", nil).Error).To(Succeed())

			By(ep.name + " returns 409 FEATURE_PAUSED on active session with no side effects")
			rec = httptest.NewRecorder()
			router.ServeHTTP(rec, ep.makeRequest(&owner))
			Expect(rec.Code).To(Equal(http.StatusConflict), ep.name+": "+rec.Body.String())
			Expect(decodeMapBody(rec)["error_code"]).To(Equal("FEATURE_PAUSED"), ep.name)
		}

		// No run rows created, no metadata changed, no GCS or Cloud Tasks calls issued.
		var chunkRuns, sessionRuns, reviewRuns int64
		Expect(dbConn.Model(&db.ChunkReanalysisRun{}).Count(&chunkRuns).Error).To(Succeed())
		Expect(dbConn.Model(&db.SessionReanalysisRun{}).Count(&sessionRuns).Error).To(Succeed())
		Expect(dbConn.Model(&db.RecognitionReviewRun{}).Count(&reviewRuns).Error).To(Succeed())
		Expect(chunkRuns).To(BeZero())
		Expect(sessionRuns).To(BeZero())
		Expect(reviewRuns).To(BeZero())

		var gotSession db.Session
		Expect(dbConn.Where("session_id = ?", zeroRedisSessionID).First(&gotSession).Error).To(Succeed())
		Expect(gotSession.WODDescription).To(Equal("original plan"))
		Expect(string(gotSession.MovementHints)).To(MatchJSON(`["Air Squat"]`))

		var appearanceHints int64
		Expect(dbConn.Model(&db.SessionAppearanceHint{}).Where("session_id = ?", zeroRedisSessionID).Count(&appearanceHints).Error).To(Succeed())
		Expect(appearanceHints).To(BeZero())
		Expect(transport.Requests()).To(BeEmpty())
	})

	It("keeps read endpoints available without Redis", func() {
		for _, path := range []string{
			fmt.Sprintf("/api/v1/sessions/%s/recognition-evaluation", zeroRedisSessionID),
			fmt.Sprintf("/api/v1/sessions/%s/recognition-reviews", zeroRedisSessionID),
			fmt.Sprintf("/api/v1/sessions/%s/chunks/%d/reanalyses", zeroRedisSessionID, chunk.ID),
			fmt.Sprintf("/api/v1/sessions/%s/reanalyses", zeroRedisSessionID),
		} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, newAuthorizedJSONRequest(http.MethodGet, path, "", &owner))
			Expect(rec.Code).To(Equal(http.StatusOK), path+": "+rec.Body.String())
			if path == fmt.Sprintf("/api/v1/sessions/%s/reanalyses", zeroRedisSessionID) {
				var response controllers.ListSessionReanalysesResponse
				Expect(json.Unmarshal(rec.Body.Bytes(), &response)).To(Succeed())
				Expect(response.Readiness.CanCreate).To(BeFalse())
				Expect(response.Readiness.BlockedReason).To(ContainSubstring("paused"))
			}
		}
	})

	It("moves a failed Redis analysis onto Cloud coordination exactly once on manual retry", func() {
		run := testhelpers.CreateRecordingMediaRun(dbConn, &db.RecordingMediaRun{
			ProfileID: profile.ID, SessionID: zeroRedisSessionID, ManifestHash: "sealed",
			Version: db.RecordingMediaVersion, State: "FAILED", FailedStage: "analysis",
			MergedObject: "merged.mp4", MergedGeneration: 22, DispatchVersion: 2,
			AnalysisDispatched: true, AnalysisAttempts: 1, VideoAnalysisExecutionBackend: "redis",
		})
		testhelpers.CreateAnalysisVideoPreparation(dbConn, &db.AnalysisVideoPreparation{
			RunID: run.ID, SourceGeneration: run.MergedGeneration, SourceObject: run.MergedObject,
			State: "READY", PresetVersion: worker.RecordingAnalysisPreset, OutputGeneration: 33, OutputObject: "prepared.mp4",
		})
		Expect(dbConn.Model(&analysis).UpdateColumn("status", "FAILED").Error).To(Succeed())
		transport.New("https://cloudtasks.googleapis.com").Post(coordEndpoint).Reply(http.StatusOK).BodyString("{}")
		body := fmt.Sprintf(`{"session_id":%q,"profile_id":%d}`, zeroRedisSessionID, profile.ID)
		for range 2 {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, newAuthorizedJSONRequest(http.MethodPost, "/api/v1/retry-analysis", body, &owner))
			Expect(rec.Code).To(Equal(http.StatusAccepted), rec.Body.String())
		}
		var got db.RecordingMediaRun
		Expect(dbConn.First(&got, run.ID).Error).To(Succeed())
		Expect(got.State).To(Equal("READY_FOR_ANALYSIS"))
		Expect(got.CoordinateUseCloudTasks).To(BeTrue())
		Expect(got.CoordinateSeq).To(Equal(int64(1)))
		Expect(got.AnalysisDispatched).To(BeFalse())
		Expect(got.AnalysisAttempts).To(BeZero())
		Expect(got.VideoAnalysisExecutionBackend).To(BeEmpty())
		Expect(transport.Requests()).To(HaveLen(1))
	})

	It("keeps a retired run blocked through batch cleanup and only replays missing receipts", func() {
		run := testhelpers.CreateRecordingMediaRun(dbConn, &db.RecordingMediaRun{
			ProfileID: profile.ID, SessionID: zeroRedisSessionID, ManifestHash: "sealed",
			Version: db.RecordingMediaVersion, State: "FAILED", FailedStage: "redis",
			MergedObject: "merged.mp4", MergedGeneration: 22, DispatchVersion: 2,
		})
		completed := testhelpers.CreateRecordingChunk(dbConn, &db.RecordingChunk{
			RunID: run.ID, SourceURI: chunk.FilePath, AIDispatched: true, AIExecutionBackend: "redis",
		})
		lost := testhelpers.CreateRecordingChunk(dbConn, &db.RecordingChunk{RunID: run.ID, AIDispatched: true})
		testhelpers.CreateChunkMediaPreparation(dbConn, &db.ChunkMediaPreparation{RunID: run.ID, ChunkID: completed.ID, State: "READY"})
		prep := testhelpers.CreateAnalysisVideoPreparation(dbConn, &db.AnalysisVideoPreparation{
			RunID: run.ID, SourceGeneration: run.MergedGeneration, SourceObject: run.MergedObject,
			State: "READY", PresetVersion: worker.RecordingAnalysisPreset, OutputGeneration: 33, OutputObject: "prepared.mp4",
			Pass2Cleanup: db.NullableJSONDocument(`[{"Jobs":[]}]`),
		})
		Expect(dbConn.Model(&analysis).UpdateColumn("status", "FAILED").Error).To(Succeed())
		body := fmt.Sprintf(`{"session_id":%q,"profile_id":%d}`, zeroRedisSessionID, profile.ID)
		retry := func() int {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, newAuthorizedJSONRequest(http.MethodPost, "/api/v1/retry-analysis", body, &owner))
			return rec.Code
		}
		status := func() *controllers.ChunkPreparationStatus {
			GinkgoHelper()
			rec := httptest.NewRecorder()
			path := fmt.Sprintf("/api/v1/sessions/%s/analysis?profile_id=%d", zeroRedisSessionID, profile.ID)
			router.ServeHTTP(rec, newAuthorizedJSONRequest(http.MethodGet, path, "", &owner))
			Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
			var response controllers.SessionAnalysisResponse
			Expect(json.Unmarshal(rec.Body.Bytes(), &response)).To(Succeed())
			Expect(response.ChunkPreparation).NotTo(BeNil())
			return response.ChunkPreparation
		}
		Expect(status().RetryPending).To(BeTrue())
		Expect(retry()).To(Equal(http.StatusConflict))
		Expect(dbConn.Model(&prep).UpdateColumn("pass2_cleanup", nil).Error).To(Succeed())
		Expect(status().CanRetry).To(BeTrue())
		Expect(transport.Requests()).To(BeEmpty())
		transport.New("https://cloudtasks.googleapis.com").Post("/v2/projects/test/locations/as/queues/chunk-analysis/tasks").
			Reply(http.StatusOK).BodyString("{}")
		transport.New("https://cloudtasks.googleapis.com").Post(coordEndpoint).Reply(http.StatusOK).BodyString("{}")
		Expect(retry()).To(Equal(http.StatusAccepted))
		Expect(transport.Verify()).To(Succeed())
		Expect(len(transport.Requests())).To(Equal(2))
		var saved, restarted db.RecordingChunk
		Expect(dbConn.First(&saved, completed.ID).Error).To(Succeed())
		Expect(saved.AIExecutionBackend).To(Equal("redis"))
		Expect(saved.AIDispatchVersion).To(Equal(completed.AIDispatchVersion))
		Expect(dbConn.First(&restarted, lost.ID).Error).To(Succeed())
		Expect(restarted.AIUseCloudTasks).To(BeTrue())
		Expect(restarted.AICheckAt).NotTo(BeNil())
		Expect(restarted.AIDispatchVersion).To(Equal(lost.AIDispatchVersion + 1))
	})

	DescribeTable("reassigns a retired Redis video preparation only on explicit retry", func(size int64, backend, endpoint string) {
		run := testhelpers.CreateRecordingMediaRun(dbConn, &db.RecordingMediaRun{
			ProfileID: profile.ID, SessionID: zeroRedisSessionID, ManifestHash: "sealed",
			Version: db.RecordingMediaVersion, State: "FAILED", FailedStage: "redis",
			MergedObject: "merged.mp4", MergedGeneration: 22, MergedBytes: size,
		})
		prep := testhelpers.CreateAnalysisVideoPreparation(dbConn, &db.AnalysisVideoPreparation{
			RunID: run.ID, SourceGeneration: run.MergedGeneration, SourceObject: run.MergedObject,
			State: "FAILED", Backend: db.MergeBackendRedis, PresetVersion: worker.RecordingAnalysisPreset,
			Attempts: 2, DispatchVersion: 3, ExecutionBackend: "redis",
		})
		Expect(dbConn.Model(&analysis).UpdateColumn("status", "FAILED").Error).To(Succeed())
		body := fmt.Sprintf(`{"session_id":%q,"profile_id":%d}`, zeroRedisSessionID, profile.ID)
		post := func(path string) {
			GinkgoHelper()
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, newAuthorizedJSONRequest(http.MethodPost, path, body, &owner))
			Expect(rec.Code).To(Equal(http.StatusAccepted), rec.Body.String())
		}
		post("/api/v1/merge-chunks")
		Expect(transport.Requests()).To(BeEmpty())
		transport.New("https://cloudtasks.googleapis.com").Post(endpoint).Reply(http.StatusOK).BodyString("{}")
		post("/api/v1/retry-analysis")
		Expect(transport.Verify()).To(Succeed())
		Expect(len(transport.Requests())).To(Equal(1))
		var updated db.AnalysisVideoPreparation
		Expect(dbConn.First(&updated, prep.ID).Error).To(Succeed())
		Expect(updated.State).To(Equal("PENDING"))
		Expect(updated.Backend).To(Equal(backend))
		Expect(updated.ExecutionBackend).To(BeEmpty())
		Expect(updated.Attempts).To(BeZero())
		Expect(updated.DispatchVersion).To(Equal(prep.DispatchVersion + 1))
	},
		Entry("small video", int64(1000<<20), "cloud_tasks", "/v2/projects/test/locations/as/queues/prepare-analysis/tasks"),
		Entry("oversized video", int64(1000<<20)+1, db.MergeBackendCloudRunJobs, coordEndpoint),
	)

	It("keeps recording v1 POST /retry-analysis working via Cloud Tasks without Redis", func() {
		run := testhelpers.CreateRecordingMediaRun(dbConn, &db.RecordingMediaRun{
			ProfileID: profile.ID, SessionID: zeroRedisSessionID,
			Version: db.RecordingMediaVersion, State: "FAILED", FailedStage: "merge",
			ManifestHash: "sealed", Manifest: db.JSONDocument(`[]`), Payload: db.JSONDocument(`{}`),
			MergeBackend: db.MergeBackendCloudRunJobs, MergeJobSlot: 1,
			DispatchVersion: 2, CoordinateUseCloudTasks: true,
			CoordinateExecutionBackend: "cloud_tasks",
		})
		Expect(dbConn.Model(&analysis).UpdateColumn("status", "FAILED").Error).To(Succeed())
		transport.New("https://cloudtasks.googleapis.com").Post(coordEndpoint).Reply(http.StatusOK).BodyString("{}")

		body := fmt.Sprintf(`{"session_id":%q,"profile_id":%d}`, zeroRedisSessionID, profile.ID)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, newAuthorizedJSONRequest(http.MethodPost, "/api/v1/retry-analysis", body, &owner))
		Expect(rec.Code).To(Equal(http.StatusAccepted), rec.Body.String())
		Expect(transport.Verify()).To(Succeed())

		var gotRun db.RecordingMediaRun
		Expect(dbConn.First(&gotRun, run.ID).Error).To(Succeed())
		Expect(gotRun.State).To(Equal("MERGING"))
		Expect(gotRun.CoordinateSeq).To(Equal(int64(1)))
	})
})
