package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/oklog/ulid/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
	"gorm.io/gorm"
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
	loadSummary := func() activity.Summary {
		GinkgoHelper()
		var sess db.Session
		Expect(w.DB.Where("session_id = ? AND profile_id = ?", run.SessionID, run.ProfileID).First(&sess).Error).To(Succeed())
		Expect(sess.ActivitySummary).NotTo(BeEmpty())
		var summary activity.Summary
		Expect(json.Unmarshal(sess.ActivitySummary, &summary)).To(Succeed())
		return summary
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
		Expect(loadSummary().Unassessed).To(ContainElement(HaveField("Reason", "analysis_incomplete")))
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

	It("retries transient and malformed chunk failures up to 3 attempts even after producer rollback", func() {
		mockGemini503 := func() {
			transport.New(testhelpers.GCSBaseURL).Get(downloadPath).Reply(http.StatusOK).Body([]byte{0})
			mockGeminiFileUpload(transport, "files/mock-chunk", "")
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.DefaultLightModel + ":generateContent").
				Reply(http.StatusServiceUnavailable).
				BodyString(`{"error":{"code":503,"message":"unavailable","status":"UNAVAILABLE"}}`)
			mockGeminiFileDelete(transport, "files/mock-chunk")
		}
		decodeCreated := func(reqIdx int, version int64) (CloudTasksTaskEnvelope, time.Time) {
			GinkgoHelper()
			var req cloudtasks.CreateTaskRequest
			Expect(json.Unmarshal(transport.Requests()[reqIdx].Body, &req)).To(Succeed())
			taskID := fmt.Sprintf("recording:%d:chunk-ai:%d:v%d", run.ID, chunk.ID, version)
			Expect(req.Task.Name).To(Equal(queuePath + "/tasks/" + sanitizeCloudTaskID(taskID)))
			scheduled, err := time.Parse(time.RFC3339Nano, req.Task.ScheduleTime)
			Expect(err).NotTo(HaveOccurred())
			body, err := base64.StdEncoding.DecodeString(req.Task.HttpRequest.Body)
			Expect(err).NotTo(HaveOccurred())
			var env CloudTasksTaskEnvelope
			Expect(json.Unmarshal(body, &env)).To(Succeed())
			return env, scheduled
		}
		expectRetryCreate := func(version int64) {
			GinkgoHelper()
			taskID := fmt.Sprintf("recording:%d:chunk-ai:%d:v%d", run.ID, chunk.ID, version)
			transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + queuePath + "/tasks").
				MatchBodyContains(sanitizeCloudTaskID(taskID)).
				Reply(http.StatusOK).BodyString("{}")
		}

		run.Manifest = recordingJSON([]db.RecordingMediaManifestEntry{{ChunkID: chunk.ID, SourceGeneration: chunk.SourceGeneration}})
		Expect(w.DB.Model(&run).Update("manifest", run.Manifest).Error).To(Succeed())

		env1 := dispatch()
		mockGemini503()
		expectRetryCreate(chunk.AIDispatchVersion + 1)
		before1 := time.Now().UTC()
		post(env1, "0")
		env2, sched2 := decodeCreated(len(transport.Requests())-1, chunk.AIDispatchVersion+1)
		Expect(sched2).To(BeTemporally(">=", before1.Add(15*time.Second)))
		Expect(results()).To(BeEmpty())
		after1 := load()
		Expect(after1.AIAttempts).To(Equal(1))
		Expect(after1.AIDispatchVersion).To(Equal(chunk.AIDispatchVersion + 1))
		Expect(after1.AIExecutionBackend).To(BeEmpty())
		Expect(after1.AIDispatched).To(BeTrue())
		Expect(after1.AICheckAt).NotTo(BeNil())
		terminal, cloudFailed, err := w.recordingChunkAITerminal(ctx, run, VideoAnalysisPayload{MergeRequestedAt: time.Now().Add(-time.Hour)})
		Expect(err).NotTo(HaveOccurred())
		Expect(terminal).To(BeFalse())
		Expect(cloudFailed).To(BeFalse())

		// Disable producer routing; retry delivery continues on the pinned queue.
		route(transport)
		transport.New(testhelpers.GCSBaseURL).Get(downloadPath).Reply(http.StatusOK).Body([]byte{0})
		mockGeminiFileUpload(transport, "files/mock-chunk", "")
		mockGeminiGenerateContent(transport, gemini.DefaultLightModel, "{truncated")
		mockGeminiFileDelete(transport, "files/mock-chunk")
		expectRetryCreate(chunk.AIDispatchVersion + 2)
		before2 := time.Now().UTC()
		post(env2, "0")
		env3, sched3 := decodeCreated(len(transport.Requests())-1, chunk.AIDispatchVersion+2)
		Expect(sched3).To(BeTemporally(">=", before2.Add(30*time.Second)))
		Expect(results()).To(BeEmpty())
		after2 := load()
		Expect(after2.AIAttempts).To(Equal(2))
		Expect(after2.AIDispatchVersion).To(Equal(chunk.AIDispatchVersion + 2))

		mockAnalysis()
		post(env3, "0")
		rows := results()
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Status).To(Equal("COMPLETED"))
		after3 := load()
		Expect(after3.AIAttempts).To(Equal(3))
		Expect(after3.AIExecutionBackend).To(Equal("cloud_tasks"))
		Expect(after3.AICheckAt).To(BeNil())
	})

	It("marks the chunk FAILED and wakes the coordinator after exhausting 3 transient attempts", func() {
		mockGemini503 := func() {
			transport.New(testhelpers.GCSBaseURL).Get(downloadPath).Reply(http.StatusOK).Body([]byte{0})
			mockGeminiFileUpload(transport, "files/mock-chunk", "")
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.DefaultLightModel + ":generateContent").
				Reply(http.StatusServiceUnavailable).
				BodyString(`{"error":{"code":503,"message":"unavailable","status":"UNAVAILABLE"}}`)
			mockGeminiFileDelete(transport, "files/mock-chunk")
		}
		decodeCreated := func(reqIdx int, version int64) CloudTasksTaskEnvelope {
			GinkgoHelper()
			var req cloudtasks.CreateTaskRequest
			Expect(json.Unmarshal(transport.Requests()[reqIdx].Body, &req)).To(Succeed())
			taskID := fmt.Sprintf("recording:%d:chunk-ai:%d:v%d", run.ID, chunk.ID, version)
			Expect(req.Task.Name).To(Equal(queuePath + "/tasks/" + sanitizeCloudTaskID(taskID)))
			body, err := base64.StdEncoding.DecodeString(req.Task.HttpRequest.Body)
			Expect(err).NotTo(HaveOccurred())
			var env CloudTasksTaskEnvelope
			Expect(json.Unmarshal(body, &env)).To(Succeed())
			return env
		}
		expectRetryCreate := func(version int64) {
			GinkgoHelper()
			taskID := fmt.Sprintf("recording:%d:chunk-ai:%d:v%d", run.ID, chunk.ID, version)
			transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + queuePath + "/tasks").
				MatchBodyContains(sanitizeCloudTaskID(taskID)).
				Reply(http.StatusOK).BodyString("{}")
		}

		env := dispatch()
		// Transition after dispatch so the initial kick cannot pre-enqueue the coordinator.
		Expect(w.DB.Model(&run).Update("state", "READY_FOR_ANALYSIS").Error).To(Succeed())
		for attempt := 1; attempt <= 2; attempt++ {
			nextVersion := chunk.AIDispatchVersion + int64(attempt)
			mockGemini503()
			expectRetryCreate(nextVersion)
			post(env, "0")
			env = decodeCreated(len(transport.Requests())-1, nextVersion)
		}
		// Coordinator kicks only for the final terminal attempt.
		pendingBefore, err := w.QueueInspector.ListPendingTasks("default")
		if !errors.Is(err, asynq.ErrQueueNotFound) {
			Expect(err).NotTo(HaveOccurred())
			Expect(pendingBefore).To(BeEmpty())
		}

		mockGemini503()
		post(env, "0")
		rows := results()
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Status).To(Equal("FAILED"))
		Expect(loadSummary().Unassessed).To(ContainElement(HaveField("Reason", "analysis_incomplete")))
		final := load()
		Expect(final.AIAttempts).To(Equal(3))
		Expect(final.AIDispatchVersion).To(Equal(chunk.AIDispatchVersion + 2))
		Expect(final.AICheckAt).To(BeNil())

		tasks, err := w.QueueInspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(tasks).To(HaveLen(1))
		Expect(tasks[0].Type).To(Equal(TypeCoordinateRecordingMedia))
		Expect(w.QueueInspector.DeleteTask("default", tasks[0].ID)).To(Succeed())
	})

	It("does not schedule a retry when a COMPLETED chunk observation is already saved", func() {
		dispatch()
		expires := time.Now().UTC().Add(chunkAnalysisTimeout).Truncate(time.Microsecond)
		chunk.AIExecutionBackend = "cloud_tasks"
		chunk.AIAttempts = 1
		chunk.AICheckAt = &expires
		Expect(w.DB.Model(&chunk).UpdateColumns(map[string]any{
			"ai_execution_backend": chunk.AIExecutionBackend,
			"ai_attempts":          chunk.AIAttempts,
			"ai_check_at":          expires,
		}).Error).To(Succeed())
		testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{
			ProfileID: run.ProfileID, SessionID: run.SessionID, FilePath: chunk.SourceURI, Status: "COMPLETED",
		})
		_, retried, err := w.scheduleCloudChunkAnalysisRetry(ctx, chunk, time.Now().UTC().Add(15*time.Second))
		Expect(err).NotTo(HaveOccurred())
		Expect(retried).To(BeFalse())
		Expect(finishCloudChunkAnalysis(ctx, w.DB, chunk, true)).To(Succeed())
		current := load()
		Expect(current.AICheckAt).To(BeNil())
		Expect(current.AIDispatchVersion).To(Equal(chunk.AIDispatchVersion))
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("COMPLETED"))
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
		Expect(loadSummary().Unassessed).To(ContainElement(HaveField("Reason", "analysis_incomplete")))
		current := load()
		Expect(current.AIExecutionBackend).To(Equal("cloud_tasks"))
		Expect(current.AICheckAt).To(BeNil())
		Expect(transport.Requests()).To(HaveLen(2))
	})

	DescribeTable("kicks the recording coordinator immediately after a post-merge Cloud chunk finishes", func(succeed bool) {
		envelope := dispatch()
		// Transition after dispatch so the initial kick cannot pre-enqueue the coordinator.
		Expect(w.DB.Model(&run).Update("state", "READY_FOR_ANALYSIS").Error).To(Succeed())
		if succeed {
			mockAnalysis()
		} else {
			transport.New(testhelpers.GCSBaseURL).Get(downloadPath).Reply(http.StatusNotFound).BodyString("not found")
		}
		post(envelope, "0")
		tasks, err := w.QueueInspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(tasks).To(HaveLen(1))
		Expect(tasks[0].Type).To(Equal(TypeCoordinateRecordingMedia))
		var coord recordingMediaTask
		Expect(json.Unmarshal(tasks[0].Payload, &coord)).To(Succeed())
		Expect(coord.RunID).To(Equal(run.ID))
		Expect(coord.DispatchVersion).To(Equal(run.DispatchVersion))
		Expect(w.QueueInspector.DeleteTask("default", tasks[0].ID)).To(Succeed())
		if !succeed {
			Expect(loadSummary().Unassessed).To(ContainElement(HaveField("Reason", "analysis_incomplete")))
		}
	},
		Entry("on completion", true),
		Entry("on failure", false),
	)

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

	It("retries blank and empty-candidate Gemini responses, fails on exhaustion, and skips explicit blocks", func() {
		mockChunkResp := func(body map[string]any) {
			transport.New(testhelpers.GCSBaseURL).Get(downloadPath).Reply(http.StatusOK).Body([]byte{0})
			mockGeminiFileUpload(transport, "files/mock-chunk", "")
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + gemini.DefaultLightModel + ":generateContent").
				Reply(http.StatusOK).JSON(body)
			mockGeminiFileDelete(transport, "files/mock-chunk")
		}
		expectRetryCreate := func(version int64) {
			taskID := fmt.Sprintf("recording:%d:chunk-ai:%d:v%d", run.ID, chunk.ID, version)
			transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + queuePath + "/tasks").
				MatchBodyContains(sanitizeCloudTaskID(taskID)).Reply(http.StatusOK).BodyString("{}")
		}
		decodeEnv := func(reqIdx int) CloudTasksTaskEnvelope {
			var req cloudtasks.CreateTaskRequest
			Expect(json.Unmarshal(transport.Requests()[reqIdx].Body, &req)).To(Succeed())
			body, err := base64.StdEncoding.DecodeString(req.Task.HttpRequest.Body)
			Expect(err).NotTo(HaveOccurred())
			var env CloudTasksTaskEnvelope
			Expect(json.Unmarshal(body, &env)).To(Succeed())
			return env
		}

		// Whitespace response retries and completes on attempt 2.
		env1 := dispatch()
		mockChunkResp(map[string]any{
			"candidates": []map[string]any{{"finishReason": "STOP", "content": map[string]any{"parts": []map[string]any{{"text": "   "}}}}},
		})
		expectRetryCreate(chunk.AIDispatchVersion + 1)
		post(env1, "0")
		env2 := decodeEnv(len(transport.Requests()) - 1)
		Expect(results()).To(BeEmpty())

		mockAnalysis()
		post(env2, "0")
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("COMPLETED"))
		Expect(load().AIAttempts).To(Equal(2))

		// Reset to test 3 consecutive empty-candidate responses exhausting budget.
		Expect(w.DB.Where("session_id = ?", run.SessionID).Delete(&db.ChunkAnalysisResult{}).Error).To(Succeed())
		chunk.AIDispatchVersion = 10
		Expect(w.DB.Model(&chunk).UpdateColumns(map[string]any{
			"ai_dispatched": false, "ai_execution_backend": "", "ai_check_at": nil,
			"ai_next_attempt_at": nil, "ai_attempts": 0, "ai_dispatch_version": chunk.AIDispatchVersion,
		}).Error).To(Succeed())
		transport.Reset()
		env := dispatch()
		for i := 1; i <= 2; i++ {
			mockChunkResp(map[string]any{"candidates": []map[string]any{}})
			expectRetryCreate(chunk.AIDispatchVersion + int64(i))
			post(env, "0")
			env = decodeEnv(len(transport.Requests()) - 1)
		}
		mockChunkResp(map[string]any{"candidates": []map[string]any{}})
		post(env, "0")
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("FAILED"))
		Expect(load().AIAttempts).To(Equal(3))

		// Explicit safety block fails immediately on attempt 1.
		Expect(w.DB.Where("session_id = ?", run.SessionID).Delete(&db.ChunkAnalysisResult{}).Error).To(Succeed())
		chunk.AIDispatchVersion = 20
		Expect(w.DB.Model(&chunk).UpdateColumns(map[string]any{
			"ai_dispatched": false, "ai_execution_backend": "", "ai_check_at": nil,
			"ai_next_attempt_at": nil, "ai_attempts": 0, "ai_dispatch_version": chunk.AIDispatchVersion,
		}).Error).To(Succeed())
		transport.Reset()
		blockedEnv := dispatch()
		mockChunkResp(map[string]any{"promptFeedback": map[string]any{"blockReason": "SAFETY"}})
		post(blockedEnv, "0")
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("FAILED"))
		Expect(load().AIAttempts).To(Equal(1))
		Expect(load().AIDispatchVersion).To(Equal(int64(20)))
	})

	It("retries transient DB persist errors locally without re-calling the model and never retries uncertain paid loss", func() {
		origDelays := chunkPersistRetryDelays
		chunkPersistRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
		DeferCleanup(func() { chunkPersistRetryDelays = origDelays })

		const cbName = "test:chunk_persist_inject"
		var failTable string
		var failRemaining int
		Expect(w.DB.Callback().Create().Before("gorm:create").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement.Table == failTable && failRemaining > 0 {
				failRemaining--
				_ = tx.AddError(io.ErrUnexpectedEOF)
			}
		})).To(Succeed())
		const updCbName = "test:chunk_session_update_inject"
		var failUpdateTable string
		var failUpdateRemaining int
		Expect(w.DB.Callback().Update().Before("gorm:update").Register(updCbName, func(tx *gorm.DB) {
			if tx.Statement.Table == failUpdateTable && failUpdateRemaining > 0 {
				failUpdateRemaining--
				_ = tx.AddError(io.ErrUnexpectedEOF)
			}
		})).To(Succeed())
		DeferCleanup(func() {
			_ = w.DB.Callback().Create().Remove(cbName)
			_ = w.DB.Callback().Update().Remove(updCbName)
		})

		countGenerateContent := func() int {
			count := 0
			for _, req := range transport.Requests() {
				if strings.Contains(req.URL, "/v1beta/models/"+gemini.DefaultLightModel+":generateContent") {
					count++
				}
			}
			return count
		}

		// Case 1: first INSERT fails with io.ErrUnexpectedEOF -> local retry succeeds with 1 model call.
		env1 := dispatch()
		mockAnalysis()
		failTable, failRemaining = "chunk_analysis_results", 1
		post(env1, "0")
		Expect(countGenerateContent()).To(Equal(1))
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("COMPLETED"))
		Expect(load().AIAttempts).To(Equal(1))
		Expect(load().AIDispatchVersion).To(Equal(chunk.AIDispatchVersion))

		// Case 2: COMPLETED row committed, then session refresh hits persistent EOF -> keeps COMPLETED & usage, 1 model call.
		Expect(w.DB.Where("session_id = ?", run.SessionID).Delete(&db.ChunkAnalysisResult{}).Error).To(Succeed())
		Expect(w.DB.Where("session_id = ?", run.SessionID).Delete(&db.TokenUsage{}).Error).To(Succeed())
		chunk.AIDispatchVersion = 10
		Expect(w.DB.Model(&chunk).UpdateColumns(map[string]any{
			"ai_dispatched": false, "ai_execution_backend": "", "ai_check_at": nil,
			"ai_next_attempt_at": nil, "ai_attempts": 0, "ai_dispatch_version": chunk.AIDispatchVersion,
		}).Error).To(Succeed())
		transport.Reset()
		env2 := dispatch()
		mockAnalysis()
		failUpdateTable, failUpdateRemaining = "sessions", 3
		post(env2, "0")
		failUpdateTable, failUpdateRemaining = "", 0
		Expect(countGenerateContent()).To(Equal(1))
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("COMPLETED"))
		var usages int64
		Expect(w.DB.Model(&db.TokenUsage{}).Where("session_id = ?", run.SessionID).Count(&usages).Error).To(Succeed())
		Expect(usages).To(Equal(int64(1)))

		// Case 3: all 3 local INSERT attempts fail -> 1 model call, chunk marked FAILED for manual retry.
		Expect(w.DB.Where("session_id = ?", run.SessionID).Delete(&db.ChunkAnalysisResult{}).Error).To(Succeed())
		chunk.AIDispatchVersion = 20
		Expect(w.DB.Model(&chunk).UpdateColumns(map[string]any{
			"ai_dispatched": false, "ai_execution_backend": "", "ai_check_at": nil,
			"ai_next_attempt_at": nil, "ai_attempts": 0, "ai_dispatch_version": chunk.AIDispatchVersion,
		}).Error).To(Succeed())
		transport.Reset()
		env3 := dispatch()
		mockAnalysis()
		failTable, failRemaining = "chunk_analysis_results", 3
		post(env3, "0")
		failTable, failRemaining = "", 0
		Expect(countGenerateContent()).To(Equal(1))
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("FAILED"))
		Expect(load().AIAttempts).To(Equal(1))
		Expect(load().AIDispatchVersion).To(Equal(int64(20)))

		// Case 4: uncertain in-flight model EOF -> 1 model call, manual retry without auto re-call.
		Expect(w.DB.Where("session_id = ?", run.SessionID).Delete(&db.ChunkAnalysisResult{}).Error).To(Succeed())
		chunk.AIDispatchVersion = 30
		Expect(w.DB.Model(&chunk).UpdateColumns(map[string]any{
			"ai_dispatched": false, "ai_execution_backend": "", "ai_check_at": nil,
			"ai_next_attempt_at": nil, "ai_attempts": 0, "ai_dispatch_version": chunk.AIDispatchVersion,
		}).Error).To(Succeed())
		transport.Reset()
		env4 := dispatch()
		origGemini := w.GeminiClient
		eofCalls := 0
		w.GeminiClient = newTestGeminiClient(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, ":generateContent") {
				eofCalls++
				return nil, io.ErrUnexpectedEOF
			}
			return transport.RoundTrip(req)
		}))
		DeferCleanup(func() { w.GeminiClient = origGemini })
		transport.New(testhelpers.GCSBaseURL).Get(downloadPath).Reply(http.StatusOK).Body([]byte{0})
		mockGeminiFileUpload(transport, "files/mock-chunk", "")
		mockGeminiFileDelete(transport, "files/mock-chunk")
		post(env4, "0")
		w.GeminiClient = origGemini
		Expect(eofCalls).To(Equal(1))
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("FAILED"))
		Expect(load().AIAttempts).To(Equal(1))
		Expect(load().AIDispatchVersion).To(Equal(int64(30)))
	})

	It("persists retry schedule time across recovery and respects Gemini Retry-After bounds", func() {
		// Retry-After: 60s overrides 15s base delay; persisted ai_next_attempt_at survives restart.
		Expect(cloudChunkAnalysisRetryDelay(1, &gemini.RetryAfterError{RetryAfter: 5 * time.Second})).To(Equal(15 * time.Second))
		Expect(cloudChunkAnalysisRetryDelay(1, &gemini.RetryAfterError{RetryAfter: 60 * time.Second})).To(Equal(60 * time.Second))
		Expect(cloudChunkAnalysisRetryDelay(1, &gemini.RetryAfterError{RetryAfter: time.Hour})).To(Equal(chunkAnalysisMaxRetryAfter))
		Expect(cloudChunkAnalysisRetryDelay(2, errors.New("plain"))).To(Equal(30 * time.Second))

		expires := time.Now().UTC().Add(chunkAnalysisTimeout).Truncate(time.Microsecond)
		chunk.AIExecutionBackend = "cloud_tasks"
		chunk.AIAttempts = 1
		chunk.AICheckAt = &expires
		chunk.AIDispatched = true
		Expect(w.DB.Model(&chunk).UpdateColumns(map[string]any{
			"ai_dispatched": true, "ai_execution_backend": "cloud_tasks", "ai_attempts": 1, "ai_check_at": expires,
		}).Error).To(Succeed())

		retryAt := time.Now().UTC().Add(60 * time.Second).Truncate(time.Microsecond)
		next, retried, err := w.scheduleCloudChunkAnalysisRetry(ctx, chunk, retryAt)
		Expect(err).NotTo(HaveOccurred())
		Expect(retried).To(BeTrue())
		Expect(next.AINextAttemptAt).To(HaveValue(BeTemporally("==", retryAt)))

		// Recovery dispatches with the persisted future ScheduleTime.
		transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + queuePath + "/tasks").
			Reply(http.StatusOK).BodyString("{}")
		kick()
		kick() // duplicate kick cannot reserve the same version twice
		Expect(transport.Requests()).To(HaveLen(1))
		var req cloudtasks.CreateTaskRequest
		Expect(json.Unmarshal(transport.Requests()[0].Body, &req)).To(Succeed())
		Expect(req.Task.ScheduleTime).NotTo(BeEmpty())
		scheduled, err := time.Parse(time.RFC3339Nano, req.Task.ScheduleTime)
		Expect(err).NotTo(HaveOccurred())
		Expect(scheduled).To(BeTemporally("==", retryAt))

		// Past ai_next_attempt_at omits ScheduleTime (does not re-add delay).
		transport.Reset()
		past := time.Now().UTC().Add(-30 * time.Second).Truncate(time.Microsecond)
		Expect(w.DB.Model(&chunk).UpdateColumns(map[string]any{
			"ai_dispatched": false, "ai_execution_backend": "", "ai_check_at": nil,
			"ai_next_attempt_at": past, "ai_dispatch_version": next.AIDispatchVersion + 1,
		}).Error).To(Succeed())
		transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + queuePath + "/tasks").
			Reply(http.StatusOK).BodyString("{}")
		kick()
		Expect(transport.Requests()).To(HaveLen(1))
		req = cloudtasks.CreateTaskRequest{}
		Expect(json.Unmarshal(transport.Requests()[0].Body, &req)).To(Succeed())
		Expect(req.Task.ScheduleTime).To(BeEmpty())
	})

	It("closes unclaimed retry chunks on overlong duration without stranding or calling the model", func() {
		env := dispatch()
		run.State = "MERGED"
		run.Manifest = recordingJSON([]db.RecordingMediaManifestEntry{{ChunkID: chunk.ID, SourceGeneration: chunk.SourceGeneration}})
		run.MergedObject = fmt.Sprintf("videos/%d/%s/merged.mp4", run.ProfileID, run.SessionID)
		run.MergedGeneration = 19
		run.Intervals = recordingJSON([]concatMediaInterval{{FilePath: chunk.SourceURI, Start: 0, End: 5460}})
		run.Payload = recordingJSON(VideoAnalysisPayload{SessionID: run.SessionID, ProfileID: run.ProfileID})
		Expect(w.DB.Save(&run).Error).To(Succeed())

		// Overlong fence closes the already-reserved unclaimed chunk and skips model call.
		transport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/" + bucket + "/o/" + run.MergedObject).
			Reply(http.StatusOK).JSON(map[string]any{"name": run.MergedObject, "bucket": bucket, "generation": "19"})
		Expect(w.coordinateRecordingAnalysis(ctx, run)).To(Succeed())
		post(env, "0")
		Expect(load().AICheckAt).To(BeNil())
		Expect(load().AIDispatched).To(BeTrue())
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("FAILED"))
		Expect(w.DB.First(&run, run.ID).Error).To(Succeed())
		Expect(run.State).To(Equal("FAILED"))
		Expect(run.FailedStage).To(Equal("duration"))
		Expect(run.ActivityDispatched).To(BeTrue())
		// No paid Gemini request was made.
		for _, req := range transport.Requests() {
			Expect(req.URL).NotTo(ContainSubstring(":generateContent"))
		}

		// Also verify unissued retry chunk (ai_dispatched=false) is closed immediately by duration fence.
		Expect(w.DB.Where("session_id = ?", run.SessionID).Delete(&db.ChunkAnalysisResult{}).Error).To(Succeed())
		Expect(w.DB.Model(&run).Updates(map[string]any{"state": "MERGED", "failed_stage": "", "activity_dispatched": false}).Error).To(Succeed())
		Expect(w.DB.Model(&chunk).Updates(map[string]any{
			"ai_dispatched": false, "ai_execution_backend": "", "ai_check_at": nil,
			"ai_next_attempt_at": time.Now().UTC().Add(time.Minute), "ai_dispatch_version": chunk.AIDispatchVersion + 1,
		}).Error).To(Succeed())
		transport.Reset()
		transport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/" + bucket + "/o/" + run.MergedObject).
			Reply(http.StatusOK).JSON(map[string]any{"name": run.MergedObject, "bucket": bucket, "generation": "19"})
		Expect(w.coordinateRecordingAnalysis(ctx, run)).To(Succeed())
		Expect(load().AIDispatched).To(BeTrue())
		Expect(load().AINextAttemptAt).To(BeNil())
		Expect(results()).To(HaveLen(1))
		Expect(results()[0].Status).To(Equal("FAILED"))
		Expect(w.DB.First(&run, run.ID).Error).To(Succeed())
		Expect(run.ActivityDispatched).To(BeTrue())
	})

	It("does not spin recovery on compound analysis_preparation and chunk_analysis failure until prep succeeds", func() {
		run.State = "FAILED"
		run.FailedStage = "analysis_preparation"
		run.Manifest = recordingJSON([]db.RecordingMediaManifestEntry{{ChunkID: chunk.ID, SourceGeneration: chunk.SourceGeneration}})
		run.MergedObject = fmt.Sprintf("videos/%d/%s/merged.mp4", run.ProfileID, run.SessionID)
		run.MergedGeneration = 21
		run.Intervals = recordingJSON([]concatMediaInterval{{FilePath: chunk.SourceURI, Start: 0, End: 10}})
		run.Payload = recordingJSON(VideoAnalysisPayload{SessionID: run.SessionID, ProfileID: run.ProfileID})
		Expect(w.DB.Save(&run).Error).To(Succeed())
		Expect(w.DB.Model(&chunk).UpdateColumns(map[string]any{
			"ai_dispatched": true, "ai_execution_backend": "cloud_tasks", "ai_check_at": nil,
		}).Error).To(Succeed())
		testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{
			ProfileID: run.ProfileID, SessionID: run.SessionID, FilePath: chunk.SourceURI, Status: "FAILED",
		})
		testhelpers.CreateAnalysisVideoPreparation(w.DB, &db.AnalysisVideoPreparation{
			RunID: run.ID, SourceObject: run.MergedObject, SourceGeneration: 21, PresetVersion: RecordingAnalysisPreset, State: "FAILED",
		})

		w.recoverRecordingMedia(ctx)
		kick()
		pending, err := w.QueueInspector.ListPendingTasks("default")
		if !errors.Is(err, asynq.ErrQueueNotFound) {
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(BeEmpty())
		}

		// Once analysis preparation becomes READY, coordinator surfaces failed_stage=chunk_analysis.
		Expect(w.DB.Model(&run).Updates(map[string]any{"state": "READY_FOR_ANALYSIS", "failed_stage": ""}).Error).To(Succeed())
		Expect(w.coordinateRecordingAnalysis(ctx, run)).To(Succeed())
		Expect(w.DB.First(&run, run.ID).Error).To(Succeed())
		Expect(run.State).To(Equal("FAILED"))
		Expect(run.FailedStage).To(Equal("chunk_analysis"))
	})
})
