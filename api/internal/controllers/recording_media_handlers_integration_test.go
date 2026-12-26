package controllers_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/oklog/ulid/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/controllers"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/worker"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
)

type recordingMediaFixture struct {
	router    *gin.Engine
	profile   db.Profile
	owner     db.User
	sessionID string
	transport *testhelpers.MockTransport
}

const chunkQueuePath = "projects/test/locations/as/queues/media-prepare-chunk"
const chunkTaskEndpoint = "/v2/" + chunkQueuePath + "/tasks"
const chunkAIQueuePath = "projects/test/locations/as/queues/chunk-analysis"
const chunkAIEndpoint = "/v2/" + chunkAIQueuePath + "/tasks"
const coordinateQueuePath = "projects/test/locations/as/queues/media-coordinate"
const coordinateTaskEndpoint = "/v2/" + coordinateQueuePath + "/tasks"
const prepareAnalysisQueuePath = "projects/test/locations/as/queues/media-prepare-analysis"
const prepareAnalysisTaskEndpoint = "/v2/" + prepareAnalysisQueuePath + "/tasks"

func (f recordingMediaFixture) admitWithCloudDelivery(order, status int) controllers.RecordingMediaChunkReceipt {
	GinkgoHelper()
	f.transport.New("https://cloudtasks.googleapis.com").Post(chunkTaskEndpoint).Reply(status).BodyString("{}")
	return f.admit(order, fmt.Sprint(100+order), order == 1)
}

func (f recordingMediaFixture) admitWithCloudAI(order int) controllers.RecordingMediaChunkReceipt {
	GinkgoHelper()
	f.transport.New("https://cloudtasks.googleapis.com").Post(chunkAIEndpoint).Reply(http.StatusOK).BodyString("{}")
	return f.admit(order, fmt.Sprint(100+order), order == 1)
}

func (f *recordingMediaFixture) useChunkQueue(enabled ...string) {
	GinkgoHelper()
	storage, err := testhelpers.NewStorageClient("test-bucket", f.transport)
	Expect(err).NotTo(HaveOccurred())
	service, err := cloudtasks.NewService(GinkgoT().Context(), option.WithHTTPClient(&http.Client{Transport: f.transport}))
	Expect(err).NotTo(HaveOccurred())
	redis := testhelpers.NewQueueClient()
	DeferCleanup(redis.Close)
	queue := worker.NewRoutingQueueClient(redis, service, worker.CloudTasksConfig{
		EnabledTypes: enabled,
		QueuePaths: map[string]string{
			worker.TypePrepareRecordingChunk:    chunkQueuePath,
			worker.TypePrepareAnalysisVideo:     prepareAnalysisQueuePath,
			worker.TypeChunkAnalysisWithSession: chunkAIQueuePath,
			worker.TypeCoordinateRecordingMedia: coordinateQueuePath,
		},
		TargetURL: "https://worker.run.app/tasks",
	})
	f.router = newTestRouterWithAuthService(controllers.Config{StorageClient: storage, BucketName: "test-bucket", QueueClient: queue})
}

func (f recordingMediaFixture) analysis() controllers.SessionAnalysisResponse {
	GinkgoHelper()
	response := httptest.NewRecorder()
	req := newAuthorizedJSONRequest(http.MethodGet, "/api/v1/sessions/"+f.sessionID+"/analysis", "", &f.owner)
	f.router.ServeHTTP(response, req)
	Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
	var body controllers.SessionAnalysisResponse
	Expect(json.Unmarshal(response.Body.Bytes(), &body)).To(Succeed())
	return body
}

func newRecordingMediaFixture() recordingMediaFixture {
	ensureTestDB()
	testhelpers.CleanupDB(dbConn)
	testhelpers.FlushRedis()
	profile := testhelpers.CreateProfile(dbConn, &db.Profile{})
	var owner db.User
	Expect(dbConn.First(&owner, profile.UserID).Error).To(Succeed())
	transport := testhelpers.NewMockTransport()
	storage, err := testhelpers.NewStorageClient("test-bucket", transport)
	Expect(err).NotTo(HaveOccurred())
	queue := testhelpers.NewQueueClient()
	DeferCleanup(queue.Close)
	router := newTestRouterWithAuthService(controllers.Config{StorageClient: storage, BucketName: "test-bucket", QueueClient: queue})
	return recordingMediaFixture{router: router, profile: profile, owner: owner, sessionID: "WOD-20261103-" + strings.ReplaceAll(uuid.NewString(), "-", ""), transport: transport}
}

func (f recordingMediaFixture) post(path string, body any) *httptest.ResponseRecorder {
	raw, err := json.Marshal(body)
	Expect(err).NotTo(HaveOccurred())
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, newAuthorizedJSONRequest(http.MethodPost, path, string(raw), &f.owner))
	return response
}

func (f recordingMediaFixture) chunkBody(order int) map[string]any {
	return map[string]any{
		"session_id":      f.sessionID,
		"profile_id":      f.profile.ID,
		"client_chunk_id": fmt.Sprintf("capture-%d", order),
		"capture_order":   order,
		"gcs_uri":         fmt.Sprintf("gs://test-bucket/videos/%d/%s/upload-%d.mp4", f.profile.ID, f.sessionID, order),
		"workout_type":    "wod",
		"movements":       []string{"Air Squat"},
		"start_secs":      (order - 1) * 10,
		"end_secs":        order * 10,
	}
}

func (f recordingMediaFixture) mockUpload(order int, generation string, initial bool) {
	object := fmt.Sprintf("videos/%d/%s/upload-%d.mp4", f.profile.ID, f.sessionID, order)
	if initial {
		testhelpers.MockGCSListObjects(f.transport, "test-bucket", fmt.Sprintf("videos/%d/%s/", f.profile.ID, f.sessionID), []string{object})
	}
	f.transport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/test-bucket/o/" + url.PathEscape(object)).Reply(200).JSON(map[string]any{"name": object, "generation": generation, "size": "2048"})
}

func (f recordingMediaFixture) admit(order int, generation string, initial bool) controllers.RecordingMediaChunkReceipt {
	f.mockUpload(order, generation, initial)
	response := f.post("/api/v1/chunk-complete", f.chunkBody(order))
	ExpectWithOffset(1, response.Code).To(Equal(http.StatusAccepted), response.Body.String())
	var receipt controllers.RecordingMediaChunkReceipt
	ExpectWithOffset(1, json.Unmarshal(response.Body.Bytes(), &receipt)).To(Succeed())
	return receipt
}

func (f recordingMediaFixture) mergeBody(receipts ...controllers.RecordingMediaChunkReceipt) map[string]any {
	chunks := make([]controllers.RecordingMediaReceiptInput, 0, len(receipts))
	for _, receipt := range receipts {
		chunks = append(chunks, controllers.RecordingMediaReceiptInput{ChunkID: receipt.ChunkID, SourceGeneration: receipt.SourceGeneration})
	}
	return map[string]any{
		"session_id":           f.sessionID,
		"profile_id":           f.profile.ID,
		"expected_chunk_count": len(chunks),
		"chunks":               chunks,
		"workout_type":         "wod",
	}
}

func (f recordingMediaFixture) createFreshSession(workoutType string) {
	createResp := f.post("/api/v1/sessions", map[string]any{
		"profile_id":      f.profile.ID,
		"session_id":      f.sessionID,
		"idempotency_key": ulid.Make().String(),
		"workout_type":    workoutType,
		"movements":       []string{"Air Squat"},
	})
	ExpectWithOffset(1, createResp.Code).To(Equal(http.StatusOK), createResp.Body.String())
}

func (f recordingMediaFixture) seedFreshSession() {
	testhelpers.CreateSession(dbConn, &db.Session{
		ProfileID:   f.profile.ID,
		SessionID:   f.sessionID,
		Status:      db.SessionStatusStarted,
		WorkoutType: "wod",
	})
}

var _ = Describe("ChunkComplete", func() {
	var f recordingMediaFixture

	BeforeEach(func() {
		f = newRecordingMediaFixture()
	})

	Context("admission and idempotency", func() {
		BeforeEach(func() {
			f.seedFreshSession()
		})

		It("pins only media preparation to Cloud Tasks on admission and accepts more chunks after a rejection", func() {
			f.useChunkQueue(worker.TypePrepareRecordingChunk)
			first := f.admitWithCloudDelivery(1, http.StatusForbidden)
			second := f.admitWithCloudDelivery(2, http.StatusOK)
			Expect(second.MediaRunID).To(Equal(first.MediaRunID))
			var preps []db.ChunkMediaPreparation
			Expect(dbConn.Where("run_id = ?", first.MediaRunID).Order("id").Find(&preps).Error).To(Succeed())
			Expect(preps).To(HaveLen(2))
			Expect(preps[0].UseCloudTasks).To(BeTrue())
			Expect(preps[0].State).To(Equal("FAILED"))
			Expect(preps[1].CloudTaskCheckAt).NotTo(BeNil())
			ai, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(ai).To(HaveLen(2))
			Expect(ai).To(HaveEach(HaveField("Type", worker.TypeChunkAnalysisWithSession)))
			Expect(f.analysis().ChunkPreparation.CanRetry).To(BeFalse())
			Expect(f.transport.Verify()).To(Succeed())
		})

		It("pins chunk AI independently of preparation and preserves the original delivery after rollback", func() {
			f.useChunkQueue(worker.TypeChunkAnalysisWithSession)
			receipt := f.admitWithCloudAI(1)
			f.useChunkQueue()
			duplicate := f.post("/api/v1/chunk-complete", f.chunkBody(1))
			Expect(duplicate.Code).To(Equal(http.StatusAccepted), duplicate.Body.String())
			var again controllers.RecordingMediaChunkReceipt
			Expect(json.Unmarshal(duplicate.Body.Bytes(), &again)).To(Succeed())
			Expect(again).To(Equal(receipt))

			var chunk db.RecordingChunk
			Expect(dbConn.First(&chunk, receipt.ChunkID).Error).To(Succeed())
			Expect(chunk.AIUseCloudTasks).To(BeTrue())
			Expect(chunk.AIDispatched).To(BeTrue())
			Expect(chunk.AIDispatchVersion).To(Equal(int64(1)))
			Expect(chunk.AICheckAt).NotTo(BeNil())
			Expect(chunk.AIExecutionBackend).To(BeEmpty())
			Expect(f.analysis().ChunkPreparation.AICloudTasks).To(BeZero())
			preparations, err := inspector.ListPendingTasks(worker.RecordingChunkQueueName)
			Expect(err).NotTo(HaveOccurred())
			Expect(preparations).To(HaveLen(1))
			Expect(preparations[0].Type).To(Equal(worker.TypePrepareRecordingChunk))
			ai, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(ai).To(BeEmpty())
			Expect(f.transport.Verify()).To(Succeed())
			Expect(f.transport.Requests()).To(HaveLen(len(f.transport.Expectations)))
		})

		It("returns a precise immutable receipt and dispatches preparation and AI once", func() {
			f.mockUpload(1, "9007199254740993", true)
			body := f.chunkBody(1)
			body["heart_rate_bpm"] = 110
			body["workout_confidence"] = 0.3
			response := f.post("/api/v1/chunk-complete", body)
			Expect(response.Code).To(Equal(http.StatusAccepted), response.Body.String())
			var receipt controllers.RecordingMediaChunkReceipt
			Expect(json.Unmarshal(response.Body.Bytes(), &receipt)).To(Succeed())
			Expect(receipt.ChunkID).NotTo(BeEmpty())
			Expect(receipt.SourceGeneration).To(Equal("9007199254740993"))

			var chunk db.RecordingChunk
			Expect(dbConn.First(&chunk, receipt.ChunkID).Error).To(Succeed())
			Expect(chunk.SourceGeneration).To(Equal(int64(9007199254740993)))
			Expect(chunk.AIType).To(Equal(worker.TypeChunkAnalysisWithSession))
			Expect(chunk.AIDispatched).To(BeTrue())

			var payload worker.VideoAnalysisWithSessionPayload
			Expect(json.Unmarshal(chunk.AIPayload, &payload)).To(Succeed())
			Expect(payload).To(Equal(worker.VideoAnalysisWithSessionPayload{
				SessionID:         f.sessionID,
				ProfileID:         f.profile.ID,
				FilePath:          receipt.GCSURI,
				StartSecs:         0,
				EndSecs:           10,
				HeartRateBPM:      110,
				WorkoutConfidence: 0.3,
				MediaRunID:        chunk.RunID,
				RecordingChunkID:  chunk.ID,
				SourceGeneration:  chunk.SourceGeneration,
			}))

			pending, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(HaveLen(1))
			Expect(pending[0].Type).To(Equal(worker.TypeChunkAnalysisWithSession))
			Expect(f.transport.Verify()).To(Succeed())
		})

		It("returns the original receipt without replacing the source object on duplicate client_chunk_id retry", func() {
			receipt := f.admit(1, "9007199254740993", true)

			retryBody := f.chunkBody(1)
			retryBody["gcs_uri"] = fmt.Sprintf("gs://test-bucket/videos/%d/%s/extra-upload.mov", f.profile.ID, f.sessionID)
			retry := f.post("/api/v1/chunk-complete", retryBody)
			Expect(retry.Code).To(Equal(http.StatusAccepted), retry.Body.String())

			var again controllers.RecordingMediaChunkReceipt
			Expect(json.Unmarshal(retry.Body.Bytes(), &again)).To(Succeed())
			Expect(again).To(Equal(receipt))

			var chunkCount, prepCount int64
			Expect(dbConn.Model(&db.RecordingChunk{}).Count(&chunkCount).Error).To(Succeed())
			Expect(chunkCount).To(Equal(int64(1)))
			Expect(dbConn.Model(&db.ChunkMediaPreparation{}).Count(&prepCount).Error).To(Succeed())
			Expect(prepCount).To(Equal(int64(1)))

			pending, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(HaveLen(1))
			Expect(f.transport.Verify()).To(Succeed())
		})

		It("retains accepted work when immediate queue dispatch fails", func() {
			queue := newBrokenQueueClient()
			DeferCleanup(queue.Close)
			storage, err := testhelpers.NewStorageClient("test-bucket", f.transport)
			Expect(err).NotTo(HaveOccurred())
			f.router = newTestRouter(controllers.Config{StorageClient: storage, BucketName: "test-bucket", QueueClient: queue})

			receipt := f.admit(1, "1", true)
			var chunk db.RecordingChunk
			Expect(dbConn.First(&chunk, receipt.ChunkID).Error).To(Succeed())
			Expect(chunk.AIDispatched).To(BeFalse())

			var prep db.ChunkMediaPreparation
			Expect(dbConn.Where("chunk_id = ?", chunk.ID).First(&prep).Error).To(Succeed())
			Expect(prep.State).To(Equal("PENDING"))
			Expect(prep.NextAttemptAt).NotTo(BeNil())
			Expect(f.transport.Verify()).To(Succeed())
		})
	})

	Context("capture identity validation and conflicts", func() {
		It("rejects a chunk missing client_chunk_id or capture_order with 400", func() {
			body := f.chunkBody(1)
			delete(body, "client_chunk_id")
			Expect(f.post("/api/v1/chunk-complete", body).Code).To(Equal(http.StatusBadRequest))

			body = f.chunkBody(1)
			delete(body, "capture_order")
			Expect(f.post("/api/v1/chunk-complete", body).Code).To(Equal(http.StatusBadRequest))
			Expect(f.transport.Requests()).To(BeEmpty())
		})

		It("rejects a duplicate client_chunk_id with a different capture interval", func() {
			f.seedFreshSession()
			f.admit(1, "1", true)

			body := f.chunkBody(1)
			body["end_secs"] = 11
			Expect(f.post("/api/v1/chunk-complete", body).Code).To(Equal(http.StatusConflict))
			Expect(f.transport.Verify()).To(Succeed())
		})

		It("rejects a different client_chunk_id occupying an existing capture_order", func() {
			f.seedFreshSession()
			f.admit(1, "1", true)

			body := f.chunkBody(1)
			body["client_chunk_id"] = "different-capture"
			Expect(f.post("/api/v1/chunk-complete", body).Code).To(Equal(http.StatusConflict))
			Expect(f.transport.Verify()).To(Succeed())
		})
	})

	Context("pre-created fresh sessions and sensor placeholders", func() {
		It("admits chunks and merges a session pre-created via POST /api/v1/sessions", func() {
			f.sessionID = "WARMUP-20261124-01M85EDQRN1YKDV7V2KXVE6HWC"
			f.createFreshSession("warmup")

			first := f.admit(1, "9007199254740993", true)
			second := f.admit(2, "9007199254740994", false)

			var chunks []db.RecordingChunk
			Expect(dbConn.Where("session_id = ?", f.sessionID).Order("capture_order ASC").Find(&chunks).Error).To(Succeed())
			Expect(chunks).To(HaveLen(2))
			byChunkID := make(map[uint]db.RecordingChunk, len(chunks))
			for _, ch := range chunks {
				Expect(ch.AIType).To(Equal(worker.TypeChunkAnalysisWithSession))
				Expect(ch.AIDispatched).To(BeTrue())
				byChunkID[ch.ID] = ch
			}

			pending, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(HaveLen(2))
			seenChunkIDs := make(map[uint]bool, len(pending))
			for _, task := range pending {
				Expect(task.Type).To(Equal(worker.TypeChunkAnalysisWithSession))
				var payload worker.VideoAnalysisWithSessionPayload
				Expect(json.Unmarshal(task.Payload, &payload)).To(Succeed())
				chunk, ok := byChunkID[payload.RecordingChunkID]
				Expect(ok).To(BeTrue())
				Expect(payload.SessionID).To(Equal(f.sessionID))
				Expect(payload.ProfileID).To(Equal(f.profile.ID))
				Expect(payload.FilePath).To(Equal(chunk.SourceURI))
				Expect(payload.SourceGeneration).To(Equal(chunk.SourceGeneration))
				seenChunkIDs[payload.RecordingChunkID] = true
			}
			Expect(seenChunkIDs).To(HaveLen(2))

			mergeResp := f.post("/api/v1/merge-chunks", f.mergeBody(first, second))
			Expect(mergeResp.Code).To(Equal(http.StatusAccepted), mergeResp.Body.String())
			Expect(f.transport.Verify()).To(Succeed())
		})

		It("admits chunks and merges when sensor-upload created a pending placeholder analysis row", func() {
			signingStorage, err := testhelpers.NewStorageClientWithSigning("test-bucket", f.transport)
			Expect(err).NotTo(HaveOccurred())
			queue := testhelpers.NewQueueClient()
			DeferCleanup(queue.Close)
			f.router = newTestRouterWithAuthService(controllers.Config{StorageClient: signingStorage, BucketName: "test-bucket", QueueClient: queue})

			f.sessionID = "WOD-20261124-" + ulid.Make().String()
			f.createFreshSession("wod")

			sensorResp := f.post("/api/v1/sessions/"+f.sessionID+"/sensor-upload", controllers.PrepareSensorUploadRequest{
				ProfileID:       f.profile.ID,
				RequestID:       uuid.NewString(),
				ExpectedVersion: "0",
				SizeBytes:       1024,
				SHA256:          strings.Repeat("a", 64),
			})
			Expect(sensorResp.Code).To(Equal(http.StatusOK), sensorResp.Body.String())

			var analysis db.AnalysisResult
			Expect(dbConn.Where("session_id = ?", f.sessionID).First(&analysis).Error).To(Succeed())
			Expect(analysis.Status).To(Equal("PENDING"))
			Expect(analysis.SensorState).To(Equal(db.SensorStateUploading))
			Expect(analysis.SensorVersion).To(Equal(int64(1)))

			first := f.admit(1, "9007199254740995", true)

			var run db.RecordingMediaRun
			Expect(dbConn.Where("profile_id = ? AND session_id = ?", f.profile.ID, f.sessionID).First(&run).Error).To(Succeed())
			Expect(run.Version).To(Equal(db.RecordingMediaVersion))
			Expect(run.State).To(Equal("RECORDING"))

			var chunk db.RecordingChunk
			Expect(dbConn.First(&chunk, first.ChunkID).Error).To(Succeed())
			Expect(chunk.RunID).To(Equal(run.ID))

			mergeResp := f.post("/api/v1/merge-chunks", f.mergeBody(first))
			Expect(mergeResp.Code).To(Equal(http.StatusAccepted), mergeResp.Body.String())
			Expect(f.transport.Verify()).To(Succeed())
		})

		DescribeTable("admits chunks when a pending sensor placeholder is in an active or completed sensor state",
			func(state string) {
				f.sessionID = "WOD-20261124-" + ulid.Make().String()
				testhelpers.CreateSession(dbConn, &db.Session{
					ProfileID:   f.profile.ID,
					SessionID:   f.sessionID,
					Status:      db.SessionStatusStarted,
					WorkoutType: "wod",
				})
				testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
					ProfileID:     f.profile.ID,
					SessionID:     f.sessionID,
					Status:        "PENDING",
					Output:        "",
					SensorState:   state,
					SensorVersion: 1,
				})

				f.admit(1, "9007199254740996", true)
				Expect(f.transport.Verify()).To(Succeed())
			},
			Entry("pending sensor", db.SensorStatePending),
			Entry("running sensor", db.SensorStateRunning),
			Entry("completed sensor", db.SensorStateCompleted),
		)
	})

	Context("existing session and legacy data protection", func() {
		It("rejects an existing legacy recording_media_runs row with 409 before storage access", func() {
			testhelpers.CreateRecordingMediaRun(dbConn, &db.RecordingMediaRun{
				ProfileID: f.profile.ID,
				SessionID: f.sessionID,
				Version:   0,
				State:     "LEGACY",
			})

			Expect(f.post("/api/v1/chunk-complete", f.chunkBody(1)).Code).To(Equal(http.StatusConflict))
			Expect(f.transport.Requests()).To(BeEmpty())
		})

		It("rejects a session bound to another profile's recording_media_runs row with 409", func() {
			testhelpers.CreateRecordingMediaRun(dbConn, &db.RecordingMediaRun{
				ProfileID: f.profile.ID,
				SessionID: f.sessionID,
				Version:   1,
			})
			other := testhelpers.CreateProfile(dbConn, &db.Profile{UserID: f.owner.ID})

			body := f.chunkBody(1)
			body["profile_id"] = other.ID
			body["gcs_uri"] = fmt.Sprintf("gs://test-bucket/videos/%d/%s/upload-1.mp4", other.ID, f.sessionID)
			Expect(f.post("/api/v1/chunk-complete", body).Code).To(Equal(http.StatusConflict))
			Expect(f.transport.Requests()).To(BeEmpty())

			var count int64
			Expect(dbConn.Model(&db.RecordingMediaRun{}).Where("session_id = ?", f.sessionID).Count(&count).Error).To(Succeed())
			Expect(count).To(Equal(int64(1)))
		})

		It("rejects a chunk when no session exists with 409 without persisting media records or enqueuing tasks", func() {
			f.mockUpload(1, "1", true)

			resp := f.post("/api/v1/chunk-complete", f.chunkBody(1))
			Expect(resp.Code).To(Equal(http.StatusConflict), resp.Body.String())
			body := decodeMapBody(resp)
			Expect(body["error_code"]).To(Equal("RECORDING_MEDIA_CONFLICT"))
			Expect(body["error"]).To(ContainSubstring("session not found"))

			var runCount, chunkCount int64
			Expect(dbConn.Model(&db.RecordingMediaRun{}).Where("session_id = ?", f.sessionID).Count(&runCount).Error).To(Succeed())
			Expect(runCount).To(Equal(int64(0)))
			Expect(dbConn.Model(&db.RecordingChunk{}).Where("session_id = ?", f.sessionID).Count(&chunkCount).Error).To(Succeed())
			Expect(chunkCount).To(Equal(int64(0)))

			pending, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(BeEmpty())
			Expect(f.transport.Verify()).To(Succeed())
		})

		It("rejects a pre-created session owned by another profile with 409", func() {
			other := testhelpers.CreateProfile(dbConn, &db.Profile{UserID: f.owner.ID})
			f.sessionID = "WOD-20261124-" + ulid.Make().String()
			testhelpers.CreateSession(dbConn, &db.Session{
				ProfileID:   other.ID,
				SessionID:   f.sessionID,
				Status:      db.SessionStatusStarted,
				WorkoutType: "wod",
			})

			resp := f.post("/api/v1/chunk-complete", f.chunkBody(1))
			Expect(resp.Code).To(Equal(http.StatusConflict), resp.Body.String())
			body := decodeMapBody(resp)
			Expect(body["error_code"]).To(Equal("RECORDING_MEDIA_CONFLICT"))
			Expect(body["error"]).To(ContainSubstring("another profile"))
			Expect(f.transport.Requests()).To(BeEmpty())
		})

		It("rejects a cross-profile sensor placeholder with 403", func() {
			other := testhelpers.CreateProfile(dbConn, &db.Profile{UserID: f.owner.ID})
			f.sessionID = "WOD-20261124-" + ulid.Make().String()
			testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
				ProfileID:     other.ID,
				SessionID:     f.sessionID,
				Status:        "PENDING",
				SensorState:   db.SensorStateUploading,
				SensorVersion: 1,
			})

			resp := f.post("/api/v1/chunk-complete", f.chunkBody(1))
			Expect(resp.Code).To(Equal(http.StatusForbidden), resp.Body.String())
			Expect(f.transport.Requests()).To(BeEmpty())
		})

		DescribeTable("rejects non-fresh sessions with 409 before storage access",
			func(build func(profileID uint, sid string) db.Session) {
				f.sessionID = "WOD-20261124-" + ulid.Make().String()
				attr := build(f.profile.ID, f.sessionID)
				testhelpers.CreateSession(dbConn, &attr)

				resp := f.post("/api/v1/chunk-complete", f.chunkBody(1))
				Expect(resp.Code).To(Equal(http.StatusConflict), resp.Body.String())
				body := decodeMapBody(resp)
				Expect(body["error_code"]).To(Equal("RECORDING_MEDIA_CONFLICT"))
				Expect(body["error"]).To(ContainSubstring("only new recordings"))
				Expect(f.transport.Requests()).To(BeEmpty())
			},
			Entry("legacy session without started status", func(profileID uint, sid string) db.Session {
				return db.Session{ProfileID: profileID, SessionID: sid, WorkoutType: "wod"}
			}),
			Entry("completed session", func(profileID uint, sid string) db.Session {
				return db.Session{ProfileID: profileID, SessionID: sid, Status: db.SessionStatusCompleted, WorkoutType: "wod"}
			}),
			Entry("failed session", func(profileID uint, sid string) db.Session {
				return db.Session{ProfileID: profileID, SessionID: sid, Status: db.SessionStatusFailed, WorkoutType: "wod"}
			}),
			Entry("backfill idempotency key", func(profileID uint, sid string) db.Session {
				return db.Session{ProfileID: profileID, SessionID: sid, Status: db.SessionStatusStarted, IdempotencyKey: "backfill:" + sid, WorkoutType: "wod"}
			}),
			Entry("live idempotency key", func(profileID uint, sid string) db.Session {
				return db.Session{ProfileID: profileID, SessionID: sid, Status: db.SessionStatusStarted, IdempotencyKey: "live:" + sid, WorkoutType: "wod"}
			}),
			Entry("wod idempotency key", func(profileID uint, sid string) db.Session {
				return db.Session{ProfileID: profileID, SessionID: sid, Status: db.SessionStatusStarted, IdempotencyKey: "wod:" + sid, WorkoutType: "wod"}
			}),
			Entry("session with effort", func(profileID uint, sid string) db.Session {
				effort := 7
				return db.Session{ProfileID: profileID, SessionID: sid, Status: db.SessionStatusStarted, Effort: &effort, WorkoutType: "wod"}
			}),
			Entry("session with activity_summary", func(profileID uint, sid string) db.Session {
				return db.Session{ProfileID: profileID, SessionID: sid, Status: db.SessionStatusStarted, ActivitySummary: db.NullableJSONDocument(`{"events":[]}`), WorkoutType: "wod"}
			}),
		)

		DescribeTable("rejects non-placeholder or archived/cancelled analysis_results rows with 409 before storage access",
			func(build func(profileID uint, sid string) db.AnalysisResult, expectConflictBody bool) {
				f.sessionID = "WOD-20261124-" + ulid.Make().String()
				testhelpers.CreateSession(dbConn, &db.Session{
					ProfileID:   f.profile.ID,
					SessionID:   f.sessionID,
					Status:      db.SessionStatusStarted,
					WorkoutType: "wod",
				})
				attr := build(f.profile.ID, f.sessionID)
				testhelpers.CreateAnalysisResult(dbConn, &attr)

				resp := f.post("/api/v1/chunk-complete", f.chunkBody(1))
				Expect(resp.Code).To(Equal(http.StatusConflict), resp.Body.String())
				if expectConflictBody {
					body := decodeMapBody(resp)
					Expect(body["error_code"]).To(Equal("RECORDING_MEDIA_CONFLICT"))
					Expect(body["error"]).To(ContainSubstring("only new recordings"))
				}
				Expect(f.transport.Requests()).To(BeEmpty())
			},
			Entry("non-sensor PENDING analysis", func(profileID uint, sid string) db.AnalysisResult {
				return db.AnalysisResult{ProfileID: profileID, SessionID: sid, Status: "PENDING", SensorState: db.SensorStateNone, SensorVersion: 0}
			}, true),
			Entry("PENDING sensor row with non-empty output", func(profileID uint, sid string) db.AnalysisResult {
				return db.AnalysisResult{ProfileID: profileID, SessionID: sid, Status: "PENDING", Output: "partial analysis", SensorState: db.SensorStateUploading, SensorVersion: 1}
			}, true),
			Entry("COMPLETED analysis with sensor completed", func(profileID uint, sid string) db.AnalysisResult {
				return db.AnalysisResult{ProfileID: profileID, SessionID: sid, Status: "COMPLETED", Output: "done", SensorState: db.SensorStateCompleted, SensorVersion: 1}
			}, true),
			Entry("FAILED analysis with sensor completed", func(profileID uint, sid string) db.AnalysisResult {
				return db.AnalysisResult{ProfileID: profileID, SessionID: sid, Status: "FAILED", Output: "err", SensorState: db.SensorStateCompleted, SensorVersion: 1}
			}, true),
			Entry("archived sensor placeholder", func(profileID uint, sid string) db.AnalysisResult {
				now := time.Now().UTC()
				return db.AnalysisResult{ProfileID: profileID, SessionID: sid, Status: "PENDING", SensorState: db.SensorStateUploading, SensorVersion: 1, ArchivedAt: &now}
			}, false),
			Entry("cancelled sensor placeholder", func(profileID uint, sid string) db.AnalysisResult {
				now := time.Now().UTC()
				return db.AnalysisResult{ProfileID: profileID, SessionID: sid, Status: "PENDING", SensorState: db.SensorStateUploading, SensorVersion: 1, AutomaticProcessingCancelledAt: &now}
			}, false),
		)

		It("blocks archived and restored-after-cancel analysis rows before storage access", func() {
			now := time.Now().UTC()
			testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
				ProfileID:                      f.profile.ID,
				SessionID:                      f.sessionID,
				Status:                         "COMPLETED",
				ArchivedAt:                     &now,
				AutomaticProcessingCancelledAt: &now,
			})
			Expect(f.post("/api/v1/chunk-complete", f.chunkBody(1)).Code).To(Equal(http.StatusConflict))
			Expect(dbConn.Model(&db.AnalysisResult{}).Where("session_id = ?", f.sessionID).Update("archived_at", nil).Error).To(Succeed())
			Expect(f.post("/api/v1/chunk-complete", f.chunkBody(1)).Code).To(Equal(http.StatusConflict))
			Expect(f.transport.Requests()).To(BeEmpty())
		})

		It("rejects a session with existing chunk_analysis_results rows with 409", func() {
			f.sessionID = "WOD-20261124-" + ulid.Make().String()
			testhelpers.CreateSession(dbConn, &db.Session{
				ProfileID:   f.profile.ID,
				SessionID:   f.sessionID,
				Status:      db.SessionStatusStarted,
				WorkoutType: "wod",
			})
			testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
				ProfileID: f.profile.ID,
				SessionID: f.sessionID,
				FilePath:  "gs://test-bucket/videos/existing.mp4",
				Status:    "COMPLETED",
			})

			resp := f.post("/api/v1/chunk-complete", f.chunkBody(1))
			Expect(resp.Code).To(Equal(http.StatusConflict), resp.Body.String())
			body := decodeMapBody(resp)
			Expect(body["error_code"]).To(Equal("RECORDING_MEDIA_CONFLICT"))
			Expect(body["error"]).To(ContainSubstring("only new recordings"))
			Expect(f.transport.Requests()).To(BeEmpty())
		})
	})
})

var _ = Describe("MergeChunks", func() {
	var f recordingMediaFixture

	BeforeEach(func() {
		f = newRecordingMediaFixture()
	})

	Context("recording media manifest sealing", func() {
		It("seals and reuses all 238 admitted chunks without repeating preparation or discovery", func() {
			run := testhelpers.CreateRecordingMediaRun(dbConn, &db.RecordingMediaRun{ProfileID: f.profile.ID, SessionID: f.sessionID, Version: 1})
			receipts := make([]controllers.RecordingMediaChunkReceipt, 0, 238)
			for order := 1; order <= 238; order++ {
				chunk := testhelpers.CreateRecordingChunk(dbConn, &db.RecordingChunk{
					RunID:            run.ID,
					CaptureOrder:     order,
					CaptureStartSecs: float64((order - 1) * 10),
					CaptureEndSecs:   float64(order * 10),
					SourceGeneration: int64(1000 + order),
					AIDispatched:     true,
				})
				testhelpers.CreateChunkMediaPreparation(dbConn, &db.ChunkMediaPreparation{
					RunID:            run.ID,
					ChunkID:          chunk.ID,
					State:            "READY",
					OutputObject:     fmt.Sprintf("videos/%d/%s/prepared/%d.mp4", f.profile.ID, f.sessionID, chunk.ID),
					OutputGeneration: int64(2000 + order),
				})
				receipts = append(receipts, controllers.RecordingMediaChunkReceipt{
					ChunkID:          fmt.Sprint(chunk.ID),
					SourceGeneration: fmt.Sprint(chunk.SourceGeneration),
				})
			}

			Expect(f.post("/api/v1/merge-chunks", f.mergeBody(receipts[:237]...)).Code).To(Equal(http.StatusConflict))
			response := f.post("/api/v1/merge-chunks", f.mergeBody(receipts...))
			Expect(response.Code).To(Equal(http.StatusAccepted), response.Body.String())

			Expect(dbConn.First(&run, run.ID).Error).To(Succeed())
			var manifest []db.RecordingMediaManifestEntry
			Expect(json.Unmarshal(run.Manifest, &manifest)).To(Succeed())
			Expect(manifest).To(HaveLen(238))
			Expect(fmt.Sprint(manifest[237].ChunkID)).To(Equal(receipts[237].ChunkID))
			Expect(manifest[237].SourceGeneration).To(Equal(int64(1238)))
			sealedHash := run.ManifestHash

			Expect(f.post("/api/v1/merge-chunks", f.mergeBody(receipts...)).Code).To(Equal(http.StatusAccepted))
			Expect(dbConn.First(&run, run.ID).Error).To(Succeed())
			Expect(run.ManifestHash).To(Equal(sealedHash))

			var preparations int64
			Expect(dbConn.Model(&db.ChunkMediaPreparation{}).Where("run_id = ? AND state = 'READY'", run.ID).Count(&preparations).Error).To(Succeed())
			Expect(preparations).To(Equal(int64(238)))

			pending, err := inspector.ListPendingTasks("default")
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(HaveLen(1))
			Expect(pending[0].Type).To(Equal(worker.TypeCoordinateRecordingMedia))
			Expect(f.transport.Requests()).To(BeEmpty())
		})

		It("rejects an omitted tail, wrong order, wrong generation and non-contiguous captures", func() {
			f.seedFreshSession()
			first := f.admit(1, "1", true)
			second := f.admit(2, "2", false)

			Expect(f.post("/api/v1/merge-chunks", f.mergeBody(first)).Code).To(Equal(http.StatusConflict))
			Expect(f.post("/api/v1/merge-chunks", f.mergeBody(second, first)).Code).To(Equal(http.StatusConflict))

			wrong := second
			wrong.SourceGeneration = "3"
			Expect(f.post("/api/v1/merge-chunks", f.mergeBody(first, wrong)).Code).To(Equal(http.StatusConflict))

			Expect(dbConn.Model(&db.RecordingChunk{}).Where("id = ?", second.ChunkID).Update("capture_order", 3).Error).To(Succeed())
			Expect(f.post("/api/v1/merge-chunks", f.mergeBody(first, second)).Code).To(Equal(http.StatusConflict))
			Expect(f.transport.Verify()).To(Succeed())
		})

		It("pins Cloud media:coordinate at seal time, exposes execution backend, and rearms after rollback", func() {
			f.seedFreshSession()
			f.useChunkQueue(worker.TypeCoordinateRecordingMedia)
			receipt := f.admit(1, "101", true)
			body := f.mergeBody(receipt)
			f.transport.New("https://cloudtasks.googleapis.com").Post(coordinateTaskEndpoint).
				MatchBodyContains(fmt.Sprintf("recording_%s_coordinate_v0_s1", receipt.MediaRunID)).
				Reply(http.StatusOK).BodyString("{}")
			resp := f.post("/api/v1/merge-chunks", body)
			Expect(resp.Code).To(Equal(http.StatusAccepted), resp.Body.String())

			var run db.RecordingMediaRun
			Expect(dbConn.First(&run, receipt.MediaRunID).Error).To(Succeed())
			Expect(run.CoordinateUseCloudTasks).To(BeTrue())
			Expect(run.CoordinateSeq).To(Equal(int64(1)))
			Expect(run.CoordinateCheckAt).NotTo(BeNil())
			Expect(f.transport.Verify()).To(Succeed())

			// Simulate failed Cloud Run merge after producer rollback.
			Expect(dbConn.Model(&run).Updates(map[string]any{
				"state": "FAILED", "failed_stage": "merge", "safe_error": "merge failed",
				"merge_backend": db.MergeBackendCloudRunJobs, "merge_job_slot": 1,
				"dispatch_version": 2, "coordinate_execution_backend": "cloud_tasks",
				"coordinate_lease_token": "", "coordinate_check_at": nil, "coordinate_dirty": false,
			}).Error).To(Succeed())
			Expect(dbConn.Model(&db.ChunkMediaPreparation{}).Where("chunk_id = ?", receipt.ChunkID).
				Updates(map[string]any{"state": "READY", "execution_backend": "redis", "output_generation": 101}).Error).To(Succeed())
			testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
				ProfileID: f.profile.ID, SessionID: f.sessionID, Status: "FAILED", Output: "merge failed",
			})
			f.useChunkQueue() // disable producer flag
			Expect(f.analysis().ChunkPreparation).To(Equal(&controllers.ChunkPreparationStatus{
				Total: 1, NativeReady: 1, RedisReady: 1,
				CoordinateExecutionBackend: "cloud_tasks", CanRetry: true, RetryStage: "merge",
			}))

			f.transport.New("https://cloudtasks.googleapis.com").Post(coordinateTaskEndpoint).
				MatchBodyContains(fmt.Sprintf("recording_%d_coordinate_v3_s2", run.ID)).
				Reply(http.StatusOK).BodyString("{}")
			resp = f.post("/api/v1/retry-analysis", map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID})
			Expect(resp.Code).To(Equal(http.StatusAccepted), resp.Body.String())
			Expect(dbConn.First(&run, run.ID).Error).To(Succeed())
			Expect(run.State).To(Equal("MERGING"))
			Expect(run.CoordinateExecutionBackend).To(BeEmpty())
			Expect(run.CoordinateSeq).To(Equal(int64(2)))
			Expect(run.CoordinateCheckAt).NotTo(BeNil())
			Expect(f.transport.Verify()).To(Succeed())
		})

		It("seals an immutable manifest and resumes that same manifest from History", func() {
			f.seedFreshSession()
			first := f.admit(1, "1", true)
			second := f.admit(2, "2", false)

			response := f.post("/api/v1/merge-chunks", f.mergeBody(first, second))
			Expect(response.Code).To(Equal(http.StatusAccepted), response.Body.String())
			Expect(decodeMapBody(response)["media_run_id"]).To(Equal(first.MediaRunID))

			var sealed db.RecordingMediaRun
			Expect(dbConn.First(&sealed, first.MediaRunID).Error).To(Succeed())
			Expect(sealed.State).To(Equal("WAITING_PREPARATION"))
			Expect(sealed.ManifestHash).NotTo(BeEmpty())

			history := f.post("/api/v1/merge-chunks", map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID, "workout_type": "wod"})
			Expect(history.Code).To(Equal(http.StatusAccepted), history.Body.String())

			Expect(f.post("/api/v1/merge-chunks", f.mergeBody(second, first)).Code).To(Equal(http.StatusConflict))
			Expect(f.post("/api/v1/chunk-complete", f.chunkBody(3)).Code).To(Equal(http.StatusConflict))

			var after db.RecordingMediaRun
			Expect(dbConn.First(&after, sealed.ID).Error).To(Succeed())
			Expect(after.Manifest).To(Equal(sealed.Manifest))
			Expect(after.ManifestHash).To(Equal(sealed.ManifestHash))
			Expect(f.transport.Verify()).To(Succeed())
		})

		It("requires string receipts and refuses to create a run from merge alone", func() {
			f.seedFreshSession()
			body := f.mergeBody(controllers.RecordingMediaChunkReceipt{ChunkID: "1", SourceGeneration: "1"})
			Expect(f.post("/api/v1/merge-chunks", body).Code).To(Equal(http.StatusConflict))

			f.admit(1, "1", true)
			body["chunks"] = []map[string]any{{"chunk_id": 1, "source_generation": 1}}
			Expect(f.post("/api/v1/merge-chunks", body).Code).To(Equal(http.StatusBadRequest))
		})
	})
})

var _ = Describe("RetryAnalysis", func() {
	var f recordingMediaFixture

	BeforeEach(func() {
		f = newRecordingMediaFixture()
	})

	Context("recording media checkpoints", func() {

		DescribeTable("keeps the duration limit on sealed requests",
			func(manual bool, status int) {
				f.seedFreshSession()
				receipt := f.admit(1, "101", true)
				body := f.mergeBody(receipt)
				Expect(f.post("/api/v1/merge-chunks", body).Code).To(Equal(http.StatusAccepted))
				var run db.RecordingMediaRun
				Expect(dbConn.First(&run, receipt.MediaRunID).Error).To(Succeed())
				Expect(dbConn.Model(&run).Updates(map[string]any{
					"state": "FAILED", "failed_stage": "duration", "merged_generation": 15,
					"coordinate_use_cloud_tasks": true, "coordinate_dirty": false,
					"activity_dispatched": true,
				}).Error).To(Succeed())

				path := "/api/v1/merge-chunks"
				if manual {
					path = "/api/v1/retry-analysis"
					body = map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID}
				}
				Expect(f.post(path, body).Code).To(Equal(status))
				var after db.RecordingMediaRun
				Expect(dbConn.First(&after, run.ID).Error).To(Succeed())
				Expect(after.State).To(Equal("FAILED"))
				Expect(after.FailedStage).To(Equal("duration"))
				Expect(after.DispatchVersion).To(Equal(run.DispatchVersion))
			},
			Entry("duplicate merge", false, http.StatusAccepted),
			Entry("manual retry", true, http.StatusConflict),
		)

		Context("failed Cloud chunk analysis after merge", func() {
			var (
				run     db.RecordingMediaRun
				chunks  []db.RecordingChunk
				merged  map[string]any
				retry   map[string]any
				failure db.ChunkAnalysisResult
			)

			BeforeEach(func() {
				f.seedFreshSession()
				f.useChunkQueue(worker.TypeChunkAnalysisWithSession)
				first := f.admitWithCloudAI(1)
				second := f.admitWithCloudAI(2)
				f.useChunkQueue()
				third := f.admit(3, "103", false)
				merged = f.mergeBody(first, second, third)
				retry = map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID}
				Expect(f.post("/api/v1/merge-chunks", merged).Code).To(Equal(http.StatusAccepted))

				run = db.RecordingMediaRun{}
				Expect(dbConn.First(&run, first.MediaRunID).Error).To(Succeed())
				Expect(dbConn.Model(&run).Updates(map[string]any{
					"state": "FAILED", "failed_stage": "chunk_analysis",
					"merged_object":     fmt.Sprintf("videos/%d/%s/merged.mp4", f.profile.ID, f.sessionID),
					"merged_generation": 7, "merge_execution_backend": db.MergeBackendCloudRunJobs,
				}).Error).To(Succeed())
				testhelpers.CreateAnalysisVideoPreparation(dbConn, &db.AnalysisVideoPreparation{
					RunID: run.ID, State: "READY", PresetVersion: worker.RecordingAnalysisPreset,
					SourceObject: run.MergedObject, SourceGeneration: 7, OutputObject: run.MergedObject, OutputGeneration: 7,
				})
				testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
					ProfileID: f.profile.ID, SessionID: f.sessionID, Status: "FAILED",
				})
				Expect(dbConn.Where("run_id = ?", run.ID).Order("capture_order").Find(&chunks).Error).To(Succeed())
				Expect(chunks).To(HaveLen(3))
				saveResult := func(chunk db.RecordingChunk, backend, status string) db.ChunkAnalysisResult {
					GinkgoHelper()
					Expect(dbConn.Model(&chunk).Updates(map[string]any{
						"ai_execution_backend": backend, "ai_check_at": nil,
					}).Error).To(Succeed())
					return testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
						ProfileID: f.profile.ID, SessionID: f.sessionID, FilePath: chunk.SourceURI, Status: status,
					})
				}
				failure = saveResult(chunks[0], "cloud_tasks", "FAILED")
				saveResult(chunks[1], "cloud_tasks", "COMPLETED")
				saveResult(chunks[2], "redis", "FAILED")
				// A normalized copy is a second preparation, not a second AI claim.
				testhelpers.CreateChunkMediaPreparation(dbConn, &db.ChunkMediaPreparation{
					ChunkID: chunks[0].ID, ProfileKey: "normalized",
				})
				Expect(dbConn.Model(&db.ChunkMediaPreparation{}).Where("run_id = ?", run.ID).
					Updates(map[string]any{"state": "READY", "execution_backend": "redis", "output_generation": 101}).Error).To(Succeed())
			})

			It("rearms only the failed cloud observation once, even after the producer is disabled", func() {
				Expect(dbConn.Model(&chunks[0]).Update("ai_attempts", 3).Error).To(Succeed())
				for _, body := range []map[string]any{merged, retry} {
					Expect(f.post("/api/v1/merge-chunks", body).Code).To(Equal(http.StatusAccepted))
				}
				Expect(f.analysis().ChunkPreparation).To(Equal(&controllers.ChunkPreparationStatus{
					Total: 4, NativeReady: 3, RedisReady: 4, AICloudTasks: 2, AIRedis: 1,
					MergeExecutionBackend: db.MergeBackendCloudRunJobs, CanRetry: true, RetryStage: "chunk_analysis",
				}))
				f.transport.New("https://cloudtasks.googleapis.com").Post(chunkAIEndpoint).
					MatchBodyContains(fmt.Sprintf("recording_%d_chunk-ai_%d_v2", run.ID, chunks[0].ID)).
					Reply(http.StatusOK).BodyString("{}")
				for range 2 {
					resp := f.post("/api/v1/retry-analysis", retry)
					Expect(resp.Code).To(Equal(http.StatusAccepted), resp.Body.String())
				}
				var retried db.RecordingMediaRun
				Expect(dbConn.First(&retried, run.ID).Error).To(Succeed())
				Expect(retried.State).To(Equal("READY_FOR_ANALYSIS"))
				Expect(retried.MergedGeneration).To(Equal(int64(7)))
				Expect(retried.DispatchVersion).To(Equal(run.DispatchVersion + 1))
				Expect(retried.AnalysisDispatched).To(BeFalse())
				Expect(retried.FailedStage).To(BeEmpty())
				var after []db.RecordingChunk
				Expect(dbConn.Where("run_id = ?", run.ID).Order("capture_order").Find(&after).Error).To(Succeed())
				Expect(after).To(HaveLen(3))
				Expect(after[0].AIDispatchVersion).To(Equal(int64(2)))
				Expect(after[0].AIAttempts).To(BeZero())
				Expect(after[0].AIUseCloudTasks).To(BeTrue())
				Expect(after[0].AIExecutionBackend).To(BeEmpty())
				Expect(after[0].AICheckAt).NotTo(BeNil())
				Expect(after[1:]).To(HaveEach(HaveField("AIDispatchVersion", int64(1))))
				Expect(dbConn.First(&failure, failure.ID).Error).To(Succeed())
				Expect(failure.Status).To(Equal("FAILED"))
				status := f.analysis()
				Expect(status.Analysis.Status).To(Equal("PENDING"))
				Expect(status.ChunkPreparation.AICloudTasks).To(Equal(1))
				Expect(status.ChunkPreparation.AIRedis).To(Equal(1))
				Expect(status.ChunkPreparation.CanRetry).To(BeFalse())
				Expect(f.transport.Verify()).To(Succeed())
				Expect(f.transport.Requests()).To(HaveLen(len(f.transport.Expectations)))
			})

			It("rejects a stale retry when only a Redis failure remains", func() {
				Expect(dbConn.Model(&failure).Update("status", "COMPLETED").Error).To(Succeed())
				Expect(f.analysis().ChunkPreparation.CanRetry).To(BeFalse())
				Expect(f.post("/api/v1/retry-analysis", retry).Code).To(Equal(http.StatusConflict))
				var current db.RecordingMediaRun
				Expect(dbConn.First(&current, run.ID).Error).To(Succeed())
				Expect(current.State).To(Equal("FAILED"))
				Expect(current.DispatchVersion).To(Equal(run.DispatchVersion))
				Expect(f.analysis().Analysis.Status).To(Equal("FAILED"))
				Expect(f.transport.Verify()).To(Succeed())
				Expect(f.transport.Requests()).To(HaveLen(len(f.transport.Expectations)))
			})
		})

		It("rearms a sealed failed Cloud chunk once after rollback, preserving ready outputs and fencing pending siblings", func() {
			f.seedFreshSession()
			f.useChunkQueue(worker.TypePrepareRecordingChunk)
			first := f.admitWithCloudDelivery(1, http.StatusOK)
			second := f.admitWithCloudDelivery(2, http.StatusOK)
			third := f.admitWithCloudDelivery(3, http.StatusOK)
			body := f.mergeBody(first, second, third)
			Expect(f.post("/api/v1/merge-chunks", body).Code).To(Equal(http.StatusAccepted))
			Expect(dbConn.Model(&db.RecordingMediaRun{}).Where("id = ?", first.MediaRunID).
				Updates(map[string]any{"state": "FAILED", "failed_stage": "chunk_preparation"}).Error).To(Succeed())
			Expect(dbConn.Model(&db.ChunkMediaPreparation{}).Where("chunk_id = ?", first.ChunkID).
				Updates(map[string]any{"state": "FAILED", "cloud_task_check_at": nil}).Error).To(Succeed())
			Expect(dbConn.Model(&db.ChunkMediaPreparation{}).Where("chunk_id = ?", second.ChunkID).
				Updates(map[string]any{"state": "READY", "execution_backend": "cloud_tasks", "cloud_task_check_at": nil, "output_generation": 101}).Error).To(Succeed())
			testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{ProfileID: f.profile.ID, SessionID: f.sessionID, Status: "FAILED"})

			f.useChunkQueue()
			Expect(f.post("/api/v1/merge-chunks", body).Code).To(Equal(http.StatusAccepted))
			Expect(f.post("/api/v1/merge-chunks", f.mergeBody()).Code).To(Equal(http.StatusAccepted))
			Expect(f.analysis().ChunkPreparation).To(Equal(&controllers.ChunkPreparationStatus{
				Total: 3, NativeReady: 1, CloudTasksReady: 1, CanRetry: true, RetryStage: "chunk_preparation",
			}))
			for range 2 {
				f.transport.New("https://cloudtasks.googleapis.com").Post(chunkTaskEndpoint).Reply(http.StatusOK).BodyString("{}")
			}
			for range 2 {
				resp := f.post("/api/v1/retry-analysis", map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID})
				Expect(resp.Code).To(Equal(http.StatusAccepted), resp.Body.String())
			}
			status := f.analysis()
			Expect(status.Analysis.Status).To(Equal("PENDING"))
			Expect(status.ChunkPreparation.CanRetry).To(BeFalse())
			var preps []db.ChunkMediaPreparation
			Expect(dbConn.Where("run_id = ?", first.MediaRunID).Order("id").Find(&preps).Error).To(Succeed())
			Expect(preps).To(HaveLen(3))
			Expect(preps[1].OutputGeneration).To(Equal(int64(101)))
			for _, i := range []int{0, 2} {
				Expect(preps[i].State).To(Equal("PENDING"))
				Expect(preps[i].DispatchVersion).To(Equal(int64(1)))
				Expect(preps[i].CloudTaskCheckAt).NotTo(BeNil())
			}
			Expect(f.transport.Verify()).To(Succeed())
		})

		DescribeTable("rearms a failed Cloud Run merge only on explicit retry",
			func(executionBackend string, stagingGeneration int64) {
				f.seedFreshSession()
				receipt := f.admit(1, "1", true)
				body := f.mergeBody(receipt)
				Expect(f.post("/api/v1/merge-chunks", body).Code).To(Equal(http.StatusAccepted))
				stagingObject := ""
				if stagingGeneration > 0 {
					stagingObject = fmt.Sprintf("videos/%d/%s/derived/merge.mp4", f.profile.ID, f.sessionID)
				}
				Expect(dbConn.Model(&db.RecordingMediaRun{}).Where("id = ?", receipt.MediaRunID).
					Updates(map[string]any{
						"state": "FAILED", "failed_stage": "merge", "safe_error": "merge failed",
						"merge_backend": db.MergeBackendCloudRunJobs, "merge_execution_backend": executionBackend,
						"merge_job_slot": 1, "dispatch_version": 4,
						"merged_staging_object": stagingObject, "merged_staging_generation": stagingGeneration,
					}).Error).To(Succeed())
				Expect(dbConn.Model(&db.ChunkMediaPreparation{}).Where("chunk_id = ?", receipt.ChunkID).
					Updates(map[string]any{"state": "READY", "execution_backend": "redis", "output_generation": 101}).Error).To(Succeed())
				testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
					ProfileID: f.profile.ID, SessionID: f.sessionID, Status: "FAILED", Output: "merge failed",
				})

				Expect(f.post("/api/v1/merge-chunks", body).Code).To(Equal(http.StatusAccepted))
				Expect(f.post("/api/v1/merge-chunks", f.mergeBody()).Code).To(Equal(http.StatusAccepted))
				Expect(f.analysis().ChunkPreparation).To(Equal(&controllers.ChunkPreparationStatus{
					Total: 1, NativeReady: 1, RedisReady: 1, MergeExecutionBackend: executionBackend,
					CanRetry: true, RetryStage: "merge",
				}))
				for range 2 {
					resp := f.post("/api/v1/retry-analysis", map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID})
					Expect(resp.Code).To(Equal(http.StatusAccepted), resp.Body.String())
				}
				var retried db.RecordingMediaRun
				Expect(dbConn.First(&retried, receipt.MediaRunID).Error).To(Succeed())
				Expect(retried.State).To(Equal("MERGING"))
				Expect(retried.DispatchVersion).To(Equal(int64(5)))
				Expect(retried.MergeBackend).To(Equal(db.MergeBackendCloudRunJobs))
				Expect(retried.MergeJobSlot).To(BeZero())
				Expect(retried.MergeExecutionBackend).To(BeEmpty())
				Expect(retried.SafeError).To(BeEmpty())
				Expect(retried.FailedStage).To(BeEmpty())
				Expect(retried.MergedStagingObject).To(Equal(stagingObject))
				Expect(retried.MergedStagingGeneration).To(Equal(stagingGeneration))
				status := f.analysis()
				Expect(status.Analysis.Status).To(Equal("PENDING"))
				Expect(status.ChunkPreparation.CanRetry).To(BeFalse())
				Expect(status.ChunkPreparation.RetryStage).To(BeEmpty())
				Expect(f.transport.Verify()).To(Succeed())
			},
			Entry("after a launch failure", "", int64(0)),
			Entry("preserving a verified staging object after a publish failure", db.MergeBackendCloudRunJobs, int64(42)),
		)

		It("rearms a failed analysis_preparation run from the web retry endpoint and preserves merged media and chunk outcomes", func() {
			f.seedFreshSession()
			f.useChunkQueue(worker.TypeChunkAnalysisWithSession)
			receipt := f.admitWithCloudAI(1)
			body := f.mergeBody(receipt)
			Expect(f.post("/api/v1/merge-chunks", body).Code).To(Equal(http.StatusAccepted))
			mergedObject := fmt.Sprintf("videos/%d/%s/merged.mp4", f.profile.ID, f.sessionID)
			Expect(dbConn.Model(&db.RecordingMediaRun{}).Where("id = ?", receipt.MediaRunID).
				Updates(map[string]any{
					"state": "FAILED", "failed_stage": "analysis_preparation", "safe_error": "encode failed",
					"merged_object": mergedObject, "merged_generation": 15, "dispatch_version": 2,
				}).Error).To(Succeed())
			Expect(dbConn.Model(&db.ChunkMediaPreparation{}).Where("chunk_id = ?", receipt.ChunkID).
				Updates(map[string]any{"state": "READY", "execution_backend": "redis", "output_generation": 101}).Error).To(Succeed())
			Expect(dbConn.Model(&db.RecordingChunk{}).Where("id = ?", receipt.ChunkID).
				Updates(map[string]any{"ai_execution_backend": "cloud_tasks", "ai_check_at": nil}).Error).To(Succeed())
			testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
				ProfileID: f.profile.ID, SessionID: f.sessionID, FilePath: receipt.GCSURI, Status: "FAILED",
			})
			var run db.RecordingMediaRun
			Expect(dbConn.First(&run, receipt.MediaRunID).Error).To(Succeed())
			checkAt := time.Now().UTC().Add(time.Minute)
			prep := testhelpers.CreateAnalysisVideoPreparation(dbConn, &db.AnalysisVideoPreparation{
				RunID: run.ID, Backend: "cloud_tasks", ExecutionBackend: "cloud_tasks",
				CloudTaskCheckAt: &checkAt,
				SourceObject:     mergedObject, SourceGeneration: 15, PresetVersion: worker.RecordingAnalysisPreset, State: "FAILED",
				OutputObject: "videos/derived/encoded.mp4", OutputGeneration: 99, OutputBytes: 4096,
			})
			testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
				ProfileID: f.profile.ID, SessionID: f.sessionID, Status: "FAILED", Output: "encode failed",
			})

			// Duplicate /merge-chunks must not implicitly retry analysis_preparation.
			Expect(f.post("/api/v1/merge-chunks", body).Code).To(Equal(http.StatusAccepted))
			Expect(dbConn.First(&run, run.ID).Error).To(Succeed())
			Expect(run.State).To(Equal("FAILED"))
			Expect(f.analysis().ChunkPreparation).To(Equal(&controllers.ChunkPreparationStatus{
				Total: 1, NativeReady: 1, RedisReady: 1, AICloudTasks: 1,
				AnalysisPreparationExecutionBackend: "cloud_tasks",
				CanRetry:                            true, RetryStage: "analysis_preparation",
			}))

			f.transport.New("https://cloudtasks.googleapis.com").Post(prepareAnalysisTaskEndpoint).
				MatchBodyContains(fmt.Sprintf("recording_%d_media_prepare_analysis_%d_1", run.ID, prep.ID)).
				Reply(http.StatusOK).BodyString("{}")
			resp := f.post("/api/v1/retry-analysis", map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID})
			Expect(resp.Code).To(Equal(http.StatusAccepted), resp.Body.String())
			Expect(dbConn.First(&run, run.ID).Error).To(Succeed())
			Expect(run.State).To(Equal("PREPARING_ANALYSIS"))
			Expect(run.FailedStage).To(BeEmpty())
			Expect(run.MergedGeneration).To(Equal(int64(15)))
			Expect(run.DispatchVersion).To(Equal(int64(3)))
			Expect(run.MergeJobSlot).To(BeZero())
			Expect(dbConn.First(&prep, prep.ID).Error).To(Succeed())
			Expect(prep.State).To(Equal("PENDING"))
			Expect(prep.Backend).To(Equal("cloud_tasks"))
			Expect(prep.ExecutionBackend).To(BeEmpty())
			Expect(prep.CloudTaskCheckAt).NotTo(BeNil())
			Expect(prep.OutputObject).To(Equal("videos/derived/encoded.mp4"))
			Expect(prep.OutputGeneration).To(Equal(int64(99)))
			Expect(f.analysis().Analysis.Status).To(Equal("PENDING"))
			Expect(f.analysis().ChunkPreparation.CanRetry).To(BeFalse())
			var chunkRes []db.ChunkAnalysisResult
			Expect(dbConn.Where("session_id = ?", f.sessionID).Find(&chunkRes).Error).To(Succeed())
			Expect(chunkRes).To(HaveLen(1))
			Expect(chunkRes[0].Status).To(Equal("FAILED"))
			Expect(f.transport.Verify()).To(Succeed())
		})

		It("clears merge_job_slot and marks coordinate_dirty when retrying a failed prepare_analysis Job", func() {
			f.seedFreshSession()
			f.useChunkQueue(worker.TypeCoordinateRecordingMedia)
			receipt := f.admit(1, "101", true)
			body := f.mergeBody(receipt)
			f.transport.New("https://cloudtasks.googleapis.com").Post(coordinateTaskEndpoint).Reply(http.StatusOK).BodyString("{}")
			Expect(f.post("/api/v1/merge-chunks", body).Code).To(Equal(http.StatusAccepted))
			mergedObject := fmt.Sprintf("videos/%d/%s/merged.mp4", f.profile.ID, f.sessionID)
			var run db.RecordingMediaRun
			Expect(dbConn.First(&run, receipt.MediaRunID).Error).To(Succeed())
			Expect(dbConn.Model(&run).Updates(map[string]any{
				"state": "FAILED", "failed_stage": "analysis_preparation",
				"merged_object": mergedObject, "merged_generation": 15, "merge_job_slot": 2,
				"coordinate_dirty": false, "coordinate_check_at": nil, "coordinate_lease_token": "",
			}).Error).To(Succeed())
			prep := testhelpers.CreateAnalysisVideoPreparation(dbConn, &db.AnalysisVideoPreparation{
				RunID: run.ID, Backend: db.MergeBackendCloudRunJobs, ExecutionBackend: db.MergeBackendCloudRunJobs,
				SourceObject: mergedObject, SourceGeneration: 15, PresetVersion: worker.RecordingAnalysisPreset, State: "FAILED",
				OutputObject: "videos/derived/job-encoded.mp4", OutputGeneration: 88, OutputBytes: 8192,
			})
			testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
				ProfileID: f.profile.ID, SessionID: f.sessionID, Status: "FAILED",
			})
			f.transport.New("https://cloudtasks.googleapis.com").Post(coordinateTaskEndpoint).
				MatchBodyContains(fmt.Sprintf("recording_%d_coordinate_v1_s2", run.ID)).
				Reply(http.StatusOK).BodyString("{}")
			resp := f.post("/api/v1/retry-analysis", map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID})
			Expect(resp.Code).To(Equal(http.StatusAccepted), resp.Body.String())
			Expect(dbConn.First(&run, run.ID).Error).To(Succeed())
			Expect(run.State).To(Equal("PREPARING_ANALYSIS"))
			Expect(run.MergeJobSlot).To(BeZero())
			Expect(run.CoordinateSeq).To(Equal(int64(2)))
			Expect(run.CoordinateCheckAt).NotTo(BeNil())
			Expect(dbConn.First(&prep, prep.ID).Error).To(Succeed())
			Expect(prep.Backend).To(Equal(db.MergeBackendCloudRunJobs))
			Expect(prep.ExecutionBackend).To(BeEmpty())
			Expect(prep.OutputGeneration).To(Equal(int64(88)))
			Expect(f.transport.Verify()).To(Succeed())
		})

		failedAnalysis := func() (db.RecordingMediaRun, db.AnalysisVideoPreparation) {
			GinkgoHelper()
			checkAt := time.Now().UTC().Add(time.Minute)
			run := testhelpers.CreateRecordingMediaRun(dbConn, &db.RecordingMediaRun{
				ProfileID:                     f.profile.ID,
				SessionID:                     f.sessionID,
				Version:                       1,
				State:                         "FAILED",
				FailedStage:                   "analysis",
				MergeBackend:                  db.MergeBackendCloudRunJobs,
				MergeExecutionBackend:         db.MergeBackendCloudRunJobs,
				VideoAnalysisExecutionBackend: "cloud_tasks",
				Pass2PollExecutionBackend:     "redis",
				Pass2SegmentExecutionBackend:  "cloud_tasks",
				FinalizeExecutionBackend:      "cloud_tasks",
				VideoAnalysisCheckAt:          &checkAt,
				FinalizeCheckAt:               &checkAt,
				MergedObject:                  fmt.Sprintf("videos/%d/%s/merged.mp4", f.profile.ID, f.sessionID),
				MergedGeneration:              7,
				ManifestHash:                  "sealed",
				Manifest:                      db.JSONDocument(`[]`),
				Payload:                       db.JSONDocument(`{}`),
				DispatchVersion:               4,
				AnalysisDispatched:            true,
				AnalysisAttempts:              3,
			})
			testhelpers.CreateChunkMediaPreparation(dbConn, &db.ChunkMediaPreparation{
				RunID: run.ID, State: "READY", ExecutionBackend: "cloud_tasks",
			})
			prep := testhelpers.CreateAnalysisVideoPreparation(dbConn, &db.AnalysisVideoPreparation{
				RunID:            run.ID,
				State:            "READY",
				SourceObject:     run.MergedObject,
				SourceGeneration: run.MergedGeneration,
				PresetVersion:    worker.RecordingAnalysisPreset,
				OutputObject:     fmt.Sprintf("videos/%d/%s/analysis.mp4", f.profile.ID, f.sessionID),
				OutputGeneration: 9,
				OutputBytes:      1024,
			})

			testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
				SessionID: f.sessionID, ProfileID: f.profile.ID, Status: "FAILED", Output: "analysis failed",
			})
			return run, prep
		}

		DescribeTable("guards retry of a failed analysis until the pinned input is available",
			func(changes map[string]any, pending bool) {
				run, prep := failedAnalysis()
				Expect(dbConn.Model(&prep).Updates(changes).Error).To(Succeed())
				status := f.analysis().ChunkPreparation
				Expect(status).NotTo(BeNil())
				Expect(status.CanRetry).To(BeFalse())
				Expect(status.RetryPending).To(Equal(pending))
				Expect(status.RetryStage).To(BeEmpty())
				response := f.post("/api/v1/retry-analysis", map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID})
				Expect(response.Code).To(Equal(http.StatusConflict), response.Body.String())
				Expect(dbConn.First(&run, run.ID).Error).To(Succeed())
				Expect(run.State).To(Equal("FAILED"))
				Expect(run.DispatchVersion).To(Equal(int64(4)))
			},
			Entry("during batch handoff", map[string]any{"pass2_batch": db.NullableJSONDocument(`{"Jobs":[{"Name":"batches/active"}]}`)}, true),
			Entry("during batch cleanup", map[string]any{"pass2_cleanup": db.NullableJSONDocument(`[{"Jobs":[{"Name":"batches/stopped"}]}]`)}, true),
			Entry("with a stale generation", map[string]any{"source_generation": 6}, false),
			Entry("with an obsolete preset", map[string]any{"preset_version": "obsolete"}, false),
		)

		It("retries failed analysis from its ready pinned artifact with a new dispatch epoch", func() {
			run, prep := failedAnalysis()
			// A repeated merge receipt must not retry a potentially accepted batch.
			resp := f.post("/api/v1/merge-chunks", map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID})
			Expect(resp.Code).To(Equal(http.StatusAccepted), resp.Body.String())
			Expect(dbConn.First(&run, run.ID).Error).To(Succeed())
			Expect(run.State).To(Equal("FAILED"))
			Expect(run.VideoAnalysisCheckAt).NotTo(BeNil())
			Expect(run.FinalizeCheckAt).NotTo(BeNil())
			status := f.analysis()
			Expect(status.Analysis.Status).To(Equal("FAILED"))
			Expect(status.ChunkPreparation).To(Equal(&controllers.ChunkPreparationStatus{
				Total: 1, NativeReady: 1, CloudTasksReady: 1, MergeExecutionBackend: db.MergeBackendCloudRunJobs,
				VideoAnalysisExecutionBackend: "cloud_tasks",
				Pass2PollExecutionBackend:     "redis",
				Pass2SegmentExecutionBackend:  "cloud_tasks",
				FinalizeExecutionBackend:      "cloud_tasks",
				CanRetry:                      true, RetryStage: "analysis",
			}))

			response := f.post("/api/v1/retry-analysis", map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID})
			Expect(response.Code).To(Equal(http.StatusAccepted), response.Body.String())

			var retried db.RecordingMediaRun
			Expect(dbConn.First(&retried, run.ID).Error).To(Succeed())
			Expect(retried.State).To(Equal("READY_FOR_ANALYSIS"))
			Expect(retried.MergeExecutionBackend).To(Equal(db.MergeBackendCloudRunJobs))
			Expect(retried.VideoAnalysisExecutionBackend).To(BeEmpty())
			Expect(retried.Pass2PollExecutionBackend).To(BeEmpty())
			Expect(retried.Pass2SegmentExecutionBackend).To(BeEmpty())
			Expect(retried.FinalizeExecutionBackend).To(BeEmpty())
			Expect(retried.VideoAnalysisCheckAt).To(BeNil())
			Expect(retried.FinalizeCheckAt).To(BeNil())
			Expect(retried.AnalysisDispatched).To(BeFalse())
			Expect(retried.AnalysisAttempts).To(BeZero())
			Expect(retried.DispatchVersion).To(Equal(int64(5)))
			Expect(dbConn.First(&prep, prep.ID).Error).To(Succeed())
			Expect(prep.OutputGeneration).To(Equal(int64(9)))
			status = f.analysis()
			Expect(status.Analysis.Status).To(Equal("PENDING"))
			Expect(status.ChunkPreparation.VideoAnalysisExecutionBackend).To(BeEmpty())
			Expect(status.ChunkPreparation.Pass2PollExecutionBackend).To(BeEmpty())
			Expect(status.ChunkPreparation.Pass2SegmentExecutionBackend).To(BeEmpty())
			Expect(status.ChunkPreparation.FinalizeExecutionBackend).To(BeEmpty())
			Expect(status.ChunkPreparation.CanRetry).To(BeFalse())
			Expect(status.ChunkPreparation.RetryStage).To(BeEmpty())
			Expect(f.transport.Requests()).To(BeEmpty())
		})
	})
})

var _ = Describe("ArchiveHistory", func() {
	var f recordingMediaFixture

	BeforeEach(func() {
		f = newRecordingMediaFixture()
	})

	Context("recording media active work", func() {
		It("blocks archive while a durable media run is active and fences failed runs after restore", func() {
			analysis := testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{ProfileID: f.profile.ID, SessionID: f.sessionID, Status: "FAILED"})
			run := testhelpers.CreateRecordingMediaRun(dbConn, &db.RecordingMediaRun{ProfileID: f.profile.ID, SessionID: f.sessionID, Version: 1, State: "PREPARING_ANALYSIS"})

			path := fmt.Sprintf("/api/v1/history/%d/archive", analysis.ID)
			Expect(f.post(path, map[string]any{}).Code).To(Equal(http.StatusConflict))

			Expect(dbConn.Model(&run).Update("state", "FAILED").Error).To(Succeed())
			Expect(f.post(path, map[string]any{}).Code).To(Equal(http.StatusOK))

			Expect(dbConn.First(&run, run.ID).Error).To(Succeed())
			Expect(run.State).To(Equal("CANCELLED"))

			Expect(f.post(fmt.Sprintf("/api/v1/history/%d/unarchive", analysis.ID), map[string]any{}).Code).To(Equal(http.StatusOK))
			Expect(f.post("/api/v1/retry-analysis", map[string]any{"session_id": f.sessionID, "profile_id": f.profile.ID}).Code).To(Equal(http.StatusConflict))
			Expect(f.transport.Requests()).To(BeEmpty())
		})
	})
})
