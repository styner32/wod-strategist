package controllers_test

import (
	"bytes"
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
			QueuePath:                "projects/test/locations/as/queues/activity-review",
			SensorQueuePath:          "projects/test/locations/as/queues/sensor",
			SummaryQueuePath:         "projects/test/locations/as/queues/summary",
			EnrichmentQueuePath:      "projects/test/locations/as/queues/enrichment",
			HardSubQueuePath:         "projects/test/locations/as/queues/hardsub",
			InjuryAnalysisQueuePath:  "projects/test/locations/as/queues/injury",
			PrepareChunkQueuePath:    "projects/test/locations/as/queues/prepare-chunk",
			PrepareAnalysisQueuePath: "projects/test/locations/as/queues/prepare-analysis",
			Pass2PollQueuePath:       "projects/test/locations/as/queues/pass2-poll",
			Pass2SegmentQueuePath:    "projects/test/locations/as/queues/pass2-segment",
			FinalizeQueuePath:        "projects/test/locations/as/queues/finalize",
			VideoAnalysisQueuePath:   "projects/test/locations/as/queues/video-analysis",
			ChunkAnalysisQueuePath:   "projects/test/locations/as/queues/chunk-analysis",
			CoordinateQueuePath:      coordQueue,
			TargetURL:                "https://worker-http.run.app/tasks",
			ServiceAccount:           "run-sa@test.iam.gserviceaccount.com",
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
			name:             "POST /sessions/:id/chunks/:cid/reanalyses",
			path:             func() string { return fmt.Sprintf("/api/v1/sessions/%s/chunks/%d/reanalyses", zeroRedisSessionID, chunk.ID) },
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
			Expect(decodeMapBody(rec)["error_code"]).To(Equal("SESSION_PROCESSING_CANCELLED"), ep.name)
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
		}
	})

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
