package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/hibiken/asynq"
	"github.com/oklog/ulid/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
)

var _ = Describe("recording chunk AI Cloud Tasks", Ordered, ContinueOnFailure, func() {
	const (
		queuePath = "projects/test/locations/as/queues/chunk-analysis"
		bucket    = "test-bucket"
	)
	ctx := context.Background()
	var w *Worker
	var redis *asynq.Client
	var transport *testhelpers.MockTransport
	var run db.RecordingMediaRun
	var chunk db.RecordingChunk
	var downloadPath string

	route := func(rt http.RoundTripper, types ...string) {
		GinkgoHelper()
		service, err := cloudtasks.NewService(ctx, option.WithHTTPClient(&http.Client{Transport: rt}))
		Expect(err).NotTo(HaveOccurred())
		w.QueueClient = NewRoutingQueueClient(redis, service, CloudTasksConfig{
			EnabledTypes:           types,
			ChunkAnalysisQueuePath: queuePath,
			TargetURL:              "https://worker.run.app/tasks",
		})
	}

	BeforeAll(func() {
		redis = testhelpers.NewQueueClient()
		transport = testhelpers.NewMockTransport()
		storage, err := testhelpers.NewStorageClient(bucket, transport)
		Expect(err).NotTo(HaveOccurred())
		w = &Worker{
			DB:             ensureWorkerTestDB(),
			QueueInspector: testhelpers.NewQueueInspector(),
			StorageClient:  storage,
			BucketName:     bucket,
			GeminiClient:   newTestGeminiClient(transport),
			MediaRunner:    media.NewRunner(true, zap.NewNop()),
			logger:         zap.NewNop(),
		}
		DeferCleanup(redis.Close)
		DeferCleanup(w.QueueInspector.Close)
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(w.DB)
		testhelpers.FlushRedis()
		transport.Reset()
		route(transport, TypeChunkAnalysisWithSession)
		run = testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
			Version: db.RecordingMediaVersion, SessionID: "WOD-20261222-" + ulid.Make().String(),
		})
		testhelpers.CreateSession(w.DB, &db.Session{
			SessionID: run.SessionID, ProfileID: run.ProfileID, Status: db.SessionStatusStarted, WorkoutType: WorkoutTypeWOD,
		})
		object := fmt.Sprintf("videos/%d/%s/chunk_001.mp4", run.ProfileID, run.SessionID)
		uri := "gs://" + bucket + "/" + object
		task, err := NewChunkAnalysisWithSessionTask(run.SessionID, uri, run.ProfileID, 0, 10, 115, 0.8)
		Expect(err).NotTo(HaveOccurred())
		chunk = testhelpers.CreateRecordingChunk(w.DB, &db.RecordingChunk{
			RunID: run.ID, SourceURI: uri, SourceObject: object, SourceGeneration: 77,
			AIUseCloudTasks: true, AIDispatchVersion: 3, AIType: task.Type(), AIPayload: db.JSONDocument(task.Payload()),
		})
		downloadPath = fmt.Sprintf("/%s/%s?generation=%d", bucket, object, chunk.SourceGeneration)
	})

	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
		if chunk.AIUseCloudTasks {
			pending, err := w.QueueInspector.ListPendingTasks("default")
			if !errors.Is(err, asynq.ErrQueueNotFound) {
				Expect(err).NotTo(HaveOccurred())
				Expect(pending).To(BeEmpty())
			}
		}
	})

	load := func() db.RecordingChunk {
		GinkgoHelper()
		var current db.RecordingChunk
		Expect(w.DB.First(&current, chunk.ID).Error).To(Succeed())
		return current
	}
	results := func() []db.ChunkAnalysisResult {
		GinkgoHelper()
		var rows []db.ChunkAnalysisResult
		Expect(w.DB.Where("session_id = ? AND profile_id = ?", run.SessionID, run.ProfileID).Find(&rows).Error).To(Succeed())
		return rows
	}
	kick := func() {
		GinkgoHelper()
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run.ID)).To(Succeed())
	}
	dispatch := func() CloudTasksTaskEnvelope {
		GinkgoHelper()
		transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + queuePath + "/tasks").
			Reply(http.StatusOK).BodyString("{}")
		kick()
		Expect(transport.Requests()).To(HaveLen(1))
		var request cloudtasks.CreateTaskRequest
		Expect(json.Unmarshal(transport.Requests()[0].Body, &request)).To(Succeed())
		taskID := fmt.Sprintf("recording:%d:chunk-ai:%d:v%d", run.ID, chunk.ID, chunk.AIDispatchVersion)
		Expect(request.Task.Name).To(Equal(queuePath + "/tasks/" + sanitizeCloudTaskID(taskID)))
		Expect(request.Task.DispatchDeadline).To(Equal("600s"))
		body, err := base64.StdEncoding.DecodeString(request.Task.HttpRequest.Body)
		Expect(err).NotTo(HaveOccurred())
		var envelope CloudTasksTaskEnvelope
		Expect(json.Unmarshal(body, &envelope)).To(Succeed())
		Expect(envelope.Type).To(Equal(TypeChunkAnalysisWithSession))
		Expect(envelope.MaxRetry).To(BeZero())
		Expect(envelope.TimeoutSeconds).To(Equal(int64(600)))
		return envelope
	}
	post := func(envelope CloudTasksTaskEnvelope, retry string) {
		GinkgoHelper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/tasks", bytes.NewReader(recordingJSON(envelope)))
		req.Header.Set(cloudTasksRetryHeader, retry)
		rec := httptest.NewRecorder()
		w.NewHTTPTaskHandler().ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
	}
	mockAnalysis := func() {
		transport.New(testhelpers.GCSBaseURL).Get(downloadPath).Reply(http.StatusOK).Body([]byte{0})
		mockGeminiFileUpload(transport, "files/mock-chunk", "")
		mockGeminiGenerateContent(transport, gemini.DefaultLightModel, "[EXERCISE: Deadlift]\nKeep your back straight.")
		mockGeminiFileDelete(transport, "files/mock-chunk")
	}

	expire := func() {
		GinkgoHelper()
		Expect(w.DB.Model(&chunk).UpdateColumn("ai_check_at", time.Now().Add(-time.Minute)).Error).To(Succeed())
	}
	lookup := func(status int) {
		GinkgoHelper()
		p, err := recordingChunkInput(chunk)
		Expect(err).NotTo(HaveOccurred())
		transport.New("https://cloudtasks.googleapis.com").
			Get("/v2/" + queuePath + "/tasks/" + sanitizeCloudTaskID(chunkAnalysisTaskID(p))).
			Reply(status).BodyString("{}")
	}

	It("waits for a confirmed missing delivery after an ambiguous create, even after rollback", func() {
		transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + queuePath + "/tasks").
			Reply(http.StatusGatewayTimeout).BodyString("{}")
		kick()
		route(transport)
		for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
			expire()
			lookup(status)
			Expect(w.recoverCloudChunkAnalysis(ctx)).To(Succeed())
			Expect(*load().AICheckAt).To(BeTemporally(">", time.Now()))
			Expect(results()).To(BeEmpty())
		}
		expire()
		lookup(http.StatusNotFound)
		Expect(w.recoverCloudChunkAnalysis(ctx)).To(Succeed())
		kick()
		Expect(load().AICheckAt).To(BeNil())
		Expect(load().AIExecutionBackend).To(BeEmpty())
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("FAILED"))
		Expect(transport.Requests()).To(HaveLen(4))
	})

	It("does not let a stale missing-task lookup overwrite a new claim", func() {
		dispatch()
		expire()
		route(roundTripInspector{base: transport, onRequest: func(*http.Request) {
			Expect(w.DB.Model(&chunk).UpdateColumns(map[string]any{
				"ai_execution_backend": "cloud_tasks", "ai_check_at": time.Now().Add(chunkAnalysisTimeout),
			}).Error).To(Succeed())
		}}, TypeChunkAnalysisWithSession)
		lookup(http.StatusNotFound)
		Expect(w.recoverCloudChunkAnalysis(ctx)).To(Succeed())
		Expect(load().AICheckAt).NotTo(BeNil())
		Expect(results()).To(BeEmpty())
	})

	DescribeTable("closes an expired paid claim without calling the model again", func(saved bool, status string) {
		envelope := dispatch()
		Expect(w.DB.Model(&chunk).UpdateColumn("ai_execution_backend", "cloud_tasks").Error).To(Succeed())
		if saved {
			testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{
				ProfileID: run.ProfileID, SessionID: run.SessionID, FilePath: chunk.SourceURI, Status: "COMPLETED",
			})
		}
		expire()
		Expect(w.recoverCloudChunkAnalysis(ctx)).To(Succeed())
		post(envelope, "1")
		Expect(load().AICheckAt).To(BeNil())
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal(status))
		Expect(transport.Requests()).To(HaveLen(1))
	},
		Entry("before publication", false, "FAILED"),
		Entry("after publication", true, "COMPLETED"),
	)

	It("keeps recording after a rejected enqueue and exposes failure only after preparing merged playback", func() {
		transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + queuePath + "/tasks").
			Reply(http.StatusForbidden).BodyString("{}")
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run.ID)).To(HaveOccurred())
		Expect(w.DB.First(&run, run.ID).Error).To(Succeed())
		Expect(run.State).To(Equal("RECORDING"))
		Expect(load().AICheckAt).To(BeNil())
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("FAILED"))
		run.State = "MERGED"
		run.Manifest = recordingJSON([]db.RecordingMediaManifestEntry{{ChunkID: chunk.ID, SourceGeneration: chunk.SourceGeneration}})
		run.MergedObject = fmt.Sprintf("videos/%d/%s/merged.mp4", run.ProfileID, run.SessionID)
		run.MergedGeneration = 13
		run.Intervals = recordingJSON([]concatMediaInterval{{FilePath: chunk.SourceURI, End: 10}})
		run.Payload = recordingJSON(VideoAnalysisPayload{SessionID: run.SessionID, ProfileID: run.ProfileID})
		Expect(w.DB.Save(&run).Error).To(Succeed())
		Expect(w.coordinateRecordingAnalysis(ctx, run)).To(Succeed())
		Expect(w.DB.First(&run, run.ID).Error).To(Succeed())
		Expect(run.State).To(Equal("PREPARING_ANALYSIS"))
		Expect(w.DB.Model(&run).Update("state", "READY_FOR_ANALYSIS").Error).To(Succeed())
		Expect(w.coordinateRecordingAnalysis(ctx, run)).To(Succeed())
		Expect(w.persistRecordingMediaFailure(ctx, run.ID)).To(Succeed())
		Expect(w.DB.First(&run, run.ID).Error).To(Succeed())
		Expect(run.FailedStage).To(Equal("chunk_analysis"))
		Expect(run.State).To(Equal("FAILED"))
		Expect(run.ActivityDispatched).To(BeFalse())
		Expect(run.AnalysisDispatched).To(BeFalse())
		var main db.AnalysisResult
		Expect(w.DB.Where("session_id = ?", run.SessionID).First(&main).Error).To(Succeed())
		Expect(main.Status).To(Equal("FAILED"))
		Expect(main.AvailableVideos).To(ContainElement("merged"))

		// A manual retry keeps the failed observation until its replacement arrives.
		Expect(w.DB.Model(&chunk).UpdateColumns(map[string]any{
			"ai_dispatched": false, "ai_dispatch_version": chunk.AIDispatchVersion + 1,
		}).Error).To(Succeed())
		terminal, failed, err := w.recordingChunkAITerminal(ctx, run, VideoAnalysisPayload{MergeRequestedAt: time.Now().Add(-time.Hour)})
		Expect(err).NotTo(HaveOccurred())
		Expect(terminal).To(BeFalse())
		Expect(failed).To(BeFalse())
	})

	It("commits a versioned reservation before CreateTask and suppresses overlapping kicks", func() {
		route(roundTripInspector{base: transport, onRequest: func(*http.Request) {
			var profileID uint
			Expect(w.DB.Raw("SELECT id FROM profiles WHERE id = ? FOR UPDATE NOWAIT", run.ProfileID).Scan(&profileID).Error).To(Succeed())
			Expect(profileID).To(Equal(run.ProfileID))
			current := load()
			Expect(current.AICheckAt).NotTo(BeNil())
			Expect(current.AIExecutionBackend).To(BeEmpty())
			route(transport, TypeChunkAnalysisWithSession)
			kick()
		}}, TypeChunkAnalysisWithSession)
		envelope := dispatch()
		kick()
		Expect(transport.Requests()).To(HaveLen(1))
		Expect(load().AIDispatched).To(BeTrue())
		var payload VideoAnalysisWithSessionPayload
		Expect(json.Unmarshal(envelope.Payload, &payload)).To(Succeed())
		Expect(payload.MediaRunID).To(Equal(run.ID))
		Expect(payload.RecordingChunkID).To(Equal(chunk.ID))
		Expect(payload.MediaDispatchVersion).To(Equal(chunk.AIDispatchVersion))
		Expect(payload.SourceGeneration).To(Equal(chunk.SourceGeneration))
		Expect(payload.FilePath).To(Equal(chunk.SourceURI))
	})

	It("acknowledges duplicates while the original worker still owns the observation", func() {
		envelope := dispatch()
		expires := load().AICheckAt
		Expect(expires).NotTo(BeNil())
		Expect(w.DB.Model(&chunk).UpdateColumn("ai_execution_backend", "cloud_tasks").Error).To(Succeed())
		post(envelope, "1")
		Expect(load().AICheckAt).To(Equal(expires))
		Expect(results()).To(BeEmpty())
		Expect(transport.Requests()).To(HaveLen(1))
	})

	It("ignores Redis deliveries for a Cloud Tasks reservation", func() {
		envelope := dispatch()
		Expect(w.HandleChunkAnalysisWithSessionTask(ctx, asynq.NewTask(envelope.Type, envelope.Payload))).To(Succeed())
		Expect(load().AIExecutionBackend).To(BeEmpty())
		Expect(results()).To(BeEmpty())
		Expect(transport.Requests()).To(HaveLen(1))
	})

	DescribeTable("ignores a stale HTTP delivery before claiming the chunk", func(change func(*VideoAnalysisWithSessionPayload)) {
		envelope := dispatch()
		var payload VideoAnalysisWithSessionPayload
		Expect(json.Unmarshal(envelope.Payload, &payload)).To(Succeed())
		change(&payload)
		envelope.Payload = json.RawMessage(recordingJSON(payload))
		post(envelope, "0")
		current := load()
		Expect(current.AIExecutionBackend).To(BeEmpty())
		Expect(current.AICheckAt).NotTo(BeNil())
		Expect(results()).To(BeEmpty())
		Expect(transport.Requests()).To(HaveLen(1))
	},
		Entry("prior dispatch version", func(p *VideoAnalysisWithSessionPayload) { p.MediaDispatchVersion-- }),
		Entry("different GCS generation", func(p *VideoAnalysisWithSessionPayload) { p.SourceGeneration++ }),
	)

	It("drains a reserved cloud chunk once after rollback even after three pre-claim retries", func() {
		route(transport)
		envelope := dispatch()
		mockAnalysis()
		post(envelope, "3")
		requests := len(transport.Requests())
		post(envelope, "4")
		rows := results()
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Status).To(Equal("COMPLETED"))
		Expect(rows[0].FilePath).To(Equal(chunk.SourceURI))
		Expect(rows[0].ExerciseType).To(Equal("Deadlift"))
		Expect(rows[0].HeartRateBPM).To(Equal(115))
		current := load()
		Expect(current.AIExecutionBackend).To(Equal("cloud_tasks"))
		Expect(current.AICheckAt).To(BeNil())
		Expect(transport.Requests()).To(HaveLen(requests))
	})

	It("records one failed observation and acknowledges redelivery when the pinned object is missing", func() {
		envelope := dispatch()
		transport.New(testhelpers.GCSBaseURL).Get(downloadPath).Reply(http.StatusNotFound).BodyString("not found")
		post(envelope, "0")
		post(envelope, "1")
		kick()
		rows := results()
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Status).To(Equal("FAILED"))
		Expect(rows[0].FilePath).To(Equal(chunk.SourceURI))
		current := load()
		Expect(current.AIExecutionBackend).To(Equal("cloud_tasks"))
		Expect(current.AICheckAt).To(BeNil())
		Expect(transport.Requests()).To(HaveLen(2))
	})

	It("keeps a Redis-owned chunk on Asynq after cloud routing is enabled", func() {
		chunk.AIUseCloudTasks = false
		Expect(w.DB.Model(&chunk).Update("ai_use_cloud_tasks", false).Error).To(Succeed())
		kick()
		tasks, err := w.QueueInspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(tasks).To(HaveLen(1))
		task := tasks[0]
		Expect(task.Type).To(Equal(TypeChunkAnalysisWithSession))
		Expect(w.QueueInspector.DeleteTask("default", task.ID)).To(Succeed())
		var payload VideoAnalysisWithSessionPayload
		Expect(json.Unmarshal(task.Payload, &payload)).To(Succeed())
		payload.MediaDispatchVersion = chunk.AIDispatchVersion
		post(CloudTasksTaskEnvelope{Type: task.Type, Payload: json.RawMessage(recordingJSON(payload))}, "0")
		Expect(load().AIExecutionBackend).To(BeEmpty())
		Expect(transport.Requests()).To(BeEmpty())
		// Simulate rollback after Asynq accepted the task with its retained ID.
		Expect(w.DB.Model(&chunk).UpdateColumn("ai_dispatched", false).Error).To(Succeed())
		mockAnalysis()
		Expect(w.HandleChunkAnalysisWithSessionTask(ctx, asynq.NewTask(task.Type, task.Payload))).To(Succeed())
		Expect(load().AIDispatched).To(BeTrue())
		Expect(load().AIExecutionBackend).To(Equal("redis"))
		rows := results()
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Status).To(Equal("COMPLETED"))
	})
})
