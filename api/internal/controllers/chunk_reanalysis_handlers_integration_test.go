package controllers_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/controllers"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/worker"
	"google.golang.org/api/cloudtasks/v2"
)

var _ = Describe("POST /api/v1/sessions/:session_id/chunks/:chunk_id/reanalyses", func() {
	var (
		taskTransport *testhelpers.MockTransport
		router        *gin.Engine
		profile       db.Profile
		user          db.User
		session       db.Session
		chunk         db.ChunkAnalysisResult
	)

	BeforeEach(func() {
		taskTransport = testhelpers.NewTaskTransport()
		ensureTestDB()
		testhelpers.CleanupDB(dbConn)

		profile = testhelpers.CreateProfile(dbConn, &db.Profile{})
		Expect(dbConn.First(&user, profile.UserID).Error).NotTo(HaveOccurred())
		session = testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:   "WOD-20260715-01JREANALYSISAPI0000000",
			ProfileID:   profile.ID,
			WorkoutType: "wod",
		})
		start, end := 12.25, 19.75
		chunk = testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       session.SessionID,
			ProfileID:       profile.ID,
			Status:          "COMPLETED",
			ExerciseType:    "Rope Climb",
			Output:          "original coaching",
			ObservedSignals: `{"movement":"Rope Climb"}`,
			MediaStartSecs:  &start,
			MediaEndSecs:    &end,
		})
		router = newTestRouterWithAuthService(controllers.Config{
			QueueClient:           newControllerQueue(taskTransport, worker.TypeChunkDebugReanalysis),
			EnableChunkReanalysis: true,
		})
	})

	requestPath := func() string {
		return fmt.Sprintf("/api/v1/sessions/%s/chunks/%d/reanalyses", session.SessionID, chunk.ID)
	}

	It("requires authentication and exact chunk ownership", func() {
		unauthenticated := httptest.NewRequest(http.MethodPost, requestPath(), strings.NewReader(`{"client_request_id":"unauthenticated"}`))
		unauthenticated.Header.Set("Content-Type", "application/json")
		unauthenticatedResponse := httptest.NewRecorder()
		router.ServeHTTP(unauthenticatedResponse, unauthenticated)
		Expect(unauthenticatedResponse.Code).To(Equal(http.StatusUnauthorized))

		otherProfile := testhelpers.CreateProfile(dbConn, &db.Profile{})
		var otherUser db.User
		Expect(dbConn.First(&otherUser, otherProfile.UserID).Error).NotTo(HaveOccurred())
		wrongOwner := newAuthorizedJSONRequest(http.MethodPost, requestPath(), `{"client_request_id":"wrong-owner"}`, &otherUser)
		wrongOwnerResponse := httptest.NewRecorder()
		router.ServeHTTP(wrongOwnerResponse, wrongOwner)
		Expect(wrongOwnerResponse.Code).To(Equal(http.StatusNotFound))

		var count int64
		Expect(dbConn.Model(&db.ChunkReanalysisRun{}).Count(&count).Error).To(Succeed())
		Expect(count).To(BeZero())
	})

	It("rejects every caller-controlled field except client_request_id", func() {
		req := newAuthorizedJSONRequest(http.MethodPost, requestPath(), `{"client_request_id":"strict-1","model":"attacker-model","gcs_uri":"gs://attacker/video.mp4"}`, &user)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)

		Expect(response.Code).To(Equal(http.StatusBadRequest))
		Expect(response.Body.String()).To(ContainSubstring("invalid request body"))
		var count int64
		Expect(dbConn.Model(&db.ChunkReanalysisRun{}).Count(&count).Error).To(Succeed())
		Expect(count).To(BeZero())
	})

	It("returns the same run and reuses the Cloud Tasks name on an idempotent retry", func() {
		body := `{"client_request_id":"idempotent-1"}`
		first := httptest.NewRecorder()
		router.ServeHTTP(first, newAuthorizedJSONRequest(http.MethodPost, requestPath(), body, &user))
		Expect(first.Code).To(Equal(http.StatusAccepted), first.Body.String())
		var firstResponse controllers.CreateChunkReanalysisResponse
		Expect(json.Unmarshal(first.Body.Bytes(), &firstResponse)).To(Succeed())
		Expect(firstResponse.Status).To(Equal(db.ChunkReanalysisStatusQueued))
		Expect(firstResponse.RunID).NotTo(BeZero())
		Expect(firstResponse.TaskID).NotTo(BeEmpty())

		second := httptest.NewRecorder()
		router.ServeHTTP(second, newAuthorizedJSONRequest(http.MethodPost, requestPath(), body, &user))
		Expect(second.Code).To(Equal(http.StatusAccepted), second.Body.String())
		var secondResponse controllers.CreateChunkReanalysisResponse
		Expect(json.Unmarshal(second.Body.Bytes(), &secondResponse)).To(Succeed())
		Expect(secondResponse).To(Equal(firstResponse))

		var count int64
		Expect(dbConn.Model(&db.ChunkReanalysisRun{}).Count(&count).Error).To(Succeed())
		Expect(count).To(Equal(int64(1)))
		pending := testhelpers.CloudTaskRequests(taskTransport)
		Expect(pending).To(HaveLen(2))
		Expect(pending[1].Name).To(Equal(pending[0].Name))
		Expect(pending[0].Type).To(Equal(worker.TypeChunkDebugReanalysis))
		Expect(pending[0].Name).To(ContainSubstring("/tasks/" + firstResponse.TaskID + "_"))
	})

	It("recovers a queued idempotent row whose task was not enqueued", func() {
		run := testhelpers.CreateChunkReanalysisRun(dbConn, &db.ChunkReanalysisRun{
			SessionID:             session.SessionID,
			ProfileID:             profile.ID,
			ChunkAnalysisResultID: chunk.ID,
			QueueBackend:          "cloud_tasks",
			ClientRequestID:       "recover-queued-task",
			TaskID:                "recoverable-chunk-task",
			Status:                db.ChunkReanalysisStatusQueued,
		})

		response := httptest.NewRecorder()
		router.ServeHTTP(response, newAuthorizedJSONRequest(
			http.MethodPost, requestPath(), `{"client_request_id":"recover-queued-task"}`, &user,
		))

		Expect(response.Code).To(Equal(http.StatusAccepted), response.Body.String())
		var body controllers.CreateChunkReanalysisResponse
		Expect(json.Unmarshal(response.Body.Bytes(), &body)).To(Succeed())
		Expect(body.RunID).To(Equal(run.ID))
		Expect(body.TaskID).To(Equal("recoverable-chunk-task"))
		pending := testhelpers.CloudTaskRequests(taskTransport)
		Expect(pending).To(HaveLen(1))
		Expect(pending[0].Name).To(ContainSubstring("/tasks/" + body.TaskID + "_"))
	})

	It("rejects a second client request while the chunk has an active run", func() {
		testhelpers.CreateChunkReanalysisRun(dbConn, &db.ChunkReanalysisRun{
			SessionID:             session.SessionID,
			ProfileID:             profile.ID,
			ChunkAnalysisResultID: chunk.ID,
			ClientRequestID:       "already-active",
			Status:                db.ChunkReanalysisStatusRunning,
		})

		response := httptest.NewRecorder()
		router.ServeHTTP(response, newAuthorizedJSONRequest(
			http.MethodPost, requestPath(), `{"client_request_id":"second-request"}`, &user,
		))

		Expect(response.Code).To(Equal(http.StatusConflict))
		Expect(response.Body.String()).To(ContainSubstring("already active"))
	})

	It("enforces the rolling per-profile quota before enqueueing", func() {
		for i := 0; i < 20; i++ {
			testhelpers.CreateChunkReanalysisRun(dbConn, &db.ChunkReanalysisRun{
				SessionID:             session.SessionID,
				ProfileID:             profile.ID,
				ChunkAnalysisResultID: chunk.ID,
				ClientRequestID:       fmt.Sprintf("completed-%02d", i),
				Status:                db.ChunkReanalysisStatusCompleted,
			})
		}

		response := httptest.NewRecorder()
		router.ServeHTTP(response, newAuthorizedJSONRequest(
			http.MethodPost, requestPath(), `{"client_request_id":"over-quota"}`, &user,
		))

		Expect(response.Code).To(Equal(http.StatusTooManyRequests))
		Expect(response.Body.String()).To(ContainSubstring("daily re-analysis limit reached"))
		pending := testhelpers.CloudTaskRequests(taskTransport)
		Expect(pending).To(BeEmpty())
	})

	It("blocks chunk attempts while whole-workout re-analysis is active", func() {
		testhelpers.CreateSessionReanalysisRun(dbConn, &db.SessionReanalysisRun{
			SessionID: session.SessionID, ProfileID: profile.ID,
			ClientRequestID: "active-whole-workout", Status: db.SessionReanalysisStatusRunning,
		})

		response := httptest.NewRecorder()
		router.ServeHTTP(response, newAuthorizedJSONRequest(
			http.MethodPost, requestPath(), `{"client_request_id":"blocked-by-whole"}`, &user,
		))

		Expect(response.Code).To(Equal(http.StatusConflict))
		Expect(response.Body.String()).To(ContainSubstring("whole-workout re-analysis is active"))
		pending := testhelpers.CloudTaskRequests(taskTransport)
		Expect(pending).To(BeEmpty())
	})

	It("serializes concurrent chunk requests so the rolling quota cannot be exceeded", func() {
		for i := 0; i < 19; i++ {
			testhelpers.CreateChunkReanalysisRun(dbConn, &db.ChunkReanalysisRun{
				SessionID: session.SessionID, ProfileID: profile.ID,
				ChunkAnalysisResultID: chunk.ID, ClientRequestID: fmt.Sprintf("existing-%02d", i),
				Status: db.ChunkReanalysisStatusCompleted,
			})
		}
		start, end := 20.0, 30.0
		secondChunk := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID: session.SessionID, ProfileID: profile.ID, Status: "COMPLETED",
			ExerciseType: "Burpee", MediaStartSecs: &start, MediaEndSecs: &end,
		})

		responses := []*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
		requests := []*http.Request{
			newAuthorizedJSONRequest(http.MethodPost, requestPath(), `{"client_request_id":"concurrent-chunk-a"}`, &user),
			newAuthorizedJSONRequest(http.MethodPost,
				fmt.Sprintf("/api/v1/sessions/%s/chunks/%d/reanalyses", session.SessionID, secondChunk.ID),
				`{"client_request_id":"concurrent-chunk-b"}`, &user),
		}
		var wait sync.WaitGroup
		for index := range requests {
			wait.Add(1)
			go func(i int) {
				defer wait.Done()
				router.ServeHTTP(responses[i], requests[i])
			}(index)
		}
		wait.Wait()

		Expect([]int{responses[0].Code, responses[1].Code}).To(ConsistOf(http.StatusAccepted, http.StatusTooManyRequests))
		var count int64
		Expect(dbConn.Model(&db.ChunkReanalysisRun{}).Where("profile_id = ?", profile.ID).Count(&count).Error).To(Succeed())
		Expect(count).To(Equal(int64(20)))
		pending := testhelpers.CloudTaskRequests(taskTransport)
		Expect(pending).To(HaveLen(1))
	})
})

var _ = Describe("POST /api/v1/sessions/:session_id/chunks/batch-reanalyses", Ordered, ContinueOnFailure, func() {
	var router *gin.Engine
	var taskTransport *testhelpers.MockTransport

	BeforeAll(func() {
		ensureTestDB()
		taskTransport = testhelpers.NewTaskTransport()
		queue := newControllerQueue(taskTransport, worker.TypeChunkDebugReanalysis)
		router = newTestRouterWithAuthService(controllers.Config{
			QueueClient:           queue,
			EnableChunkReanalysis: true,
		})
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(dbConn)
	})

	It("replays only matching per-chunk keys when another key belongs to a different chunk", func() {
		profile := testhelpers.CreateProfile(dbConn, &db.Profile{})
		var owner db.User
		Expect(dbConn.First(&owner, profile.UserID).Error).To(Succeed())
		session := testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:   "WOD-20260715-01JREANALYSISBATCH00000",
			ProfileID:   profile.ID,
			WorkoutType: "wod",
		})
		createChunk := func() db.ChunkAnalysisResult {
			return testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
				SessionID: session.SessionID,
				ProfileID: profile.ID,
				Status:    "COMPLETED",
			})
		}
		conflict, valid := createChunk(), createChunk()
		testhelpers.CreateChunkReanalysisRun(dbConn, &db.ChunkReanalysisRun{
			SessionID:             session.SessionID,
			ProfileID:             profile.ID,
			ChunkAnalysisResultID: valid.ID,
			ClientRequestID:       fmt.Sprintf("batch:%d", conflict.ID),
			Status:                db.ChunkReanalysisStatusCompleted,
		})

		post := func() controllers.CreateBatchChunkReanalysisResponse {
			path := fmt.Sprintf("/api/v1/sessions/%s/chunks/batch-reanalyses", session.SessionID)
			body := fmt.Sprintf(`{"client_request_id":"batch","chunk_ids":[%d,%d]}`, conflict.ID, valid.ID)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, newAuthorizedJSONRequest(http.MethodPost, path, body, &owner))
			Expect(response.Code).To(Equal(http.StatusAccepted), response.Body.String())
			var result controllers.CreateBatchChunkReanalysisResponse
			Expect(json.Unmarshal(response.Body.Bytes(), &result)).To(Succeed())
			return result
		}

		first := post()
		Expect(first.Failures).To(Equal([]controllers.BatchChunkReanalysisFailureItem{{
			ChunkID: conflict.ID,
			Error:   "a re-analysis is already active or the request was already submitted",
		}}))
		Expect(first.QueuedRuns).To(HaveLen(1))
		Expect(first.QueuedRuns[0].ChunkID).To(Equal(valid.ID))
		Expect(post()).To(Equal(first))
		pending := testhelpers.CloudTaskRequests(taskTransport)
		Expect(pending).To(HaveLen(2))
		Expect(pending[1].Name).To(Equal(pending[0].Name))
		Expect(pending[0].Name).To(ContainSubstring("/tasks/" + first.QueuedRuns[0].TaskID + "_"))
	})
})

var _ = Describe("chunk debug re-analysis over Cloud Tasks (Zero-Redis)", Ordered, ContinueOnFailure, func() {
	const (
		ctAPI    = "https://cloudtasks.googleapis.com"
		ctQueue  = "projects/test/locations/as/queues/chunk-debug-reanalysis"
		ctTarget = "https://worker-http.run.app/tasks"
	)

	var (
		transport *testhelpers.MockTransport
		service   *cloudtasks.Service
		profile   db.Profile
		user      db.User
		session   db.Session
		chunk     db.ChunkAnalysisResult
	)

	BeforeAll(func() {
		ensureTestDB()
		transport = testhelpers.NewMockTransport()
		service = testhelpers.NewCloudTasksService(transport)
	})

	BeforeEach(func() {
		transport.Reset()
		testhelpers.CleanupDB(dbConn)
		profile = testhelpers.CreateProfile(dbConn, &db.Profile{})
		Expect(dbConn.First(&user, profile.UserID).Error).To(Succeed())
		session = testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:   "WOD-20261225-01JCHUNKCLOUD00000000000",
			ProfileID:   profile.ID,
			WorkoutType: "wod",
		})
		start, end := 10.0, 20.0
		chunk = testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:      session.SessionID,
			ProfileID:      profile.ID,
			Status:         "COMPLETED",
			ExerciseType:   "Burpee",
			MediaStartSecs: &start,
			MediaEndSecs:   &end,
		})
	})

	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
	})

	newCloudRouter := func(queuePath string) *gin.Engine {
		return newTestRouterWithAuthService(controllers.Config{
			EnableChunkReanalysis: true,
			QueueClient: worker.NewCloudTasksClient(service, worker.CloudTasksConfig{
				EnabledTypes:   []string{worker.TypeChunkDebugReanalysis},
				QueuePaths:     map[string]string{worker.TypeChunkDebugReanalysis: queuePath},
				TargetURL:      ctTarget,
				ServiceAccount: "run-sa@test.iam.gserviceaccount.com",
			}),
		})
	}

	singlePath := func() string {
		return fmt.Sprintf("/api/v1/sessions/%s/chunks/%d/reanalyses", session.SessionID, chunk.ID)
	}

	It("enqueues single and batch runs to Cloud Tasks with durable ownership and handles ALREADY_EXISTS idempotently", func() {
		router := newCloudRouter(ctQueue)
		transport.New(ctAPI).Post("/v2/" + ctQueue + "/tasks").Reply(http.StatusOK).BodyString(`{"name":"` + ctQueue + `/tasks/created"}`)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, newAuthorizedJSONRequest(http.MethodPost, singlePath(), `{"client_request_id":"ct-single-1"}`, &user))
		Expect(rec.Code).To(Equal(http.StatusAccepted), rec.Body.String())

		var created controllers.CreateChunkReanalysisResponse
		Expect(json.Unmarshal(rec.Body.Bytes(), &created)).To(Succeed())

		var row db.ChunkReanalysisRun
		Expect(dbConn.First(&row, created.RunID).Error).To(Succeed())
		Expect(row.QueueBackend).To(Equal("cloud_tasks"))
		Expect(row.NextCheckAt).NotTo(BeNil())

		// Idempotent replay when task already exists in Cloud Tasks succeeds.
		transport.New(ctAPI).Post("/v2/" + ctQueue + "/tasks").Reply(http.StatusConflict).BodyString(`{"error":{"code":409,"status":"ALREADY_EXISTS"}}`)
		replay := httptest.NewRecorder()
		router.ServeHTTP(replay, newAuthorizedJSONRequest(http.MethodPost, singlePath(), `{"client_request_id":"ct-single-1"}`, &user))
		Expect(replay.Code).To(Equal(http.StatusAccepted), replay.Body.String())

		// Batch enqueue on a second chunk creates a Cloud Tasks run too.
		start2, end2 := 20.0, 30.0
		chunk2 := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID: session.SessionID, ProfileID: profile.ID, Status: "COMPLETED",
			ExerciseType: "Squat", MediaStartSecs: &start2, MediaEndSecs: &end2,
		})
		transport.New(ctAPI).Post("/v2/" + ctQueue + "/tasks").Reply(http.StatusOK).BodyString(`{"name":"` + ctQueue + `/tasks/batch-1"}`)
		batchPath := fmt.Sprintf("/api/v1/sessions/%s/chunks/batch-reanalyses", session.SessionID)
		batchRec := httptest.NewRecorder()
		router.ServeHTTP(batchRec, newAuthorizedJSONRequest(http.MethodPost, batchPath, fmt.Sprintf(`{"client_request_id":"ct-batch-1","chunk_ids":[%d]}`, chunk2.ID), &user))
		Expect(batchRec.Code).To(Equal(http.StatusAccepted), batchRec.Body.String())
		var batchResp controllers.CreateBatchChunkReanalysisResponse
		Expect(json.Unmarshal(batchRec.Body.Bytes(), &batchResp)).To(Succeed())
		Expect(batchResp.Failures).To(BeEmpty())
		Expect(batchResp.QueuedRuns).To(HaveLen(1))
	})

	It("keeps a QUEUED row on uncertain enqueue (504) and fails a new row on definitive rejection (403)", func() {
		router := newCloudRouter(ctQueue)
		transport.New(ctAPI).Post("/v2/" + ctQueue + "/tasks").Reply(http.StatusGatewayTimeout).BodyString(`{"error":{"code":504}}`)

		uncertain := httptest.NewRecorder()
		router.ServeHTTP(uncertain, newAuthorizedJSONRequest(http.MethodPost, singlePath(), `{"client_request_id":"ct-504"}`, &user))
		Expect(uncertain.Code).To(Equal(http.StatusAccepted), uncertain.Body.String())
		var uncertainResp controllers.CreateChunkReanalysisResponse
		Expect(json.Unmarshal(uncertain.Body.Bytes(), &uncertainResp)).To(Succeed())
		var kept db.ChunkReanalysisRun
		Expect(dbConn.First(&kept, uncertainResp.RunID).Error).To(Succeed())
		Expect(kept.Status).To(Equal(db.ChunkReanalysisStatusQueued))
		Expect(kept.NextCheckAt).NotTo(BeNil())

		start2, end2 := 20.0, 30.0
		chunk2 := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID: session.SessionID, ProfileID: profile.ID, Status: "COMPLETED",
			ExerciseType: "Squat", MediaStartSecs: &start2, MediaEndSecs: &end2,
		})
		transport.New(ctAPI).Post("/v2/" + ctQueue + "/tasks").Reply(http.StatusForbidden).BodyString(`{"error":{"code":403}}`)
		path2 := fmt.Sprintf("/api/v1/sessions/%s/chunks/%d/reanalyses", session.SessionID, chunk2.ID)
		denied := httptest.NewRecorder()
		router.ServeHTTP(denied, newAuthorizedJSONRequest(http.MethodPost, path2, `{"client_request_id":"ct-403"}`, &user))
		Expect(denied.Code).To(Equal(http.StatusInternalServerError), denied.Body.String())
		var failed db.ChunkReanalysisRun
		Expect(dbConn.Where("client_request_id = ?", "ct-403").First(&failed).Error).To(Succeed())
		Expect(failed.Status).To(Equal(db.ChunkReanalysisStatusFailed))
		Expect(failed.NextCheckAt).To(BeNil())
	})

	It("returns 503 when queue path is missing and 409 FEATURE_PAUSED when retrying a legacy Redis run", func() {
		missingRouter := newCloudRouter("")
		rec := httptest.NewRecorder()
		missingRouter.ServeHTTP(rec, newAuthorizedJSONRequest(http.MethodPost, singlePath(), `{"client_request_id":"ct-no-queue"}`, &user))
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))

		legacy := testhelpers.CreateChunkReanalysisRun(dbConn, &db.ChunkReanalysisRun{
			SessionID:             session.SessionID,
			ProfileID:             profile.ID,
			ChunkAnalysisResultID: chunk.ID,
			ClientRequestID:       "legacy-redis-row",
			TaskID:                "legacy-task-id",
			QueueBackend:          "redis",
			Status:                db.ChunkReanalysisStatusQueued,
		})
		router := newCloudRouter(ctQueue)
		replay := httptest.NewRecorder()
		router.ServeHTTP(replay, newAuthorizedJSONRequest(http.MethodPost, singlePath(), `{"client_request_id":"legacy-redis-row"}`, &user))
		Expect(replay.Code).To(Equal(http.StatusConflict), replay.Body.String())
		Expect(replay.Body.String()).To(ContainSubstring("FEATURE_PAUSED"))
		var stillQueued db.ChunkReanalysisRun
		Expect(dbConn.First(&stillQueued, legacy.ID).Error).To(Succeed())
		Expect(stillQueued.Status).To(Equal(db.ChunkReanalysisStatusQueued))
	})
})
