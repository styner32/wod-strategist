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
	"os"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
)

var _ = Describe("DispatchRecordingMedia for media:prepare_chunk Cloud Tasks", Ordered, ContinueOnFailure, func() {
	const (
		api       = "https://cloudtasks.googleapis.com"
		queuePath = "projects/test/locations/as/queues/prepare-chunk"
		endpoint  = "/v2/" + queuePath + "/tasks"
	)
	ctx := context.Background()
	var w *Worker
	var redis *asynq.Client
	var transport *testhelpers.MockTransport
	var run db.RecordingMediaRun
	var chunk db.RecordingChunk
	var prep db.ChunkMediaPreparation
	var payload recordingMediaTask
	var taskID string

	route := func(rt http.RoundTripper, types ...string) {
		GinkgoHelper()
		service, err := cloudtasks.NewService(ctx, option.WithHTTPClient(&http.Client{Transport: rt}))
		Expect(err).NotTo(HaveOccurred())
		w.QueueClient = NewRoutingQueueClient(redis, service, CloudTasksConfig{
			EnabledTypes:          types,
			PrepareChunkQueuePath: queuePath,
			TargetURL:             "https://worker.run.app/tasks",
		})
	}

	BeforeAll(func() {
		redis = testhelpers.NewQueueClient()
		transport = testhelpers.NewMockTransport()
		w = &Worker{
			DB:             ensureWorkerTestDB(),
			QueueInspector: testhelpers.NewQueueInspector(),
			BucketName:     "test-bucket",
			logger:         zap.NewNop(),
		}
		DeferCleanup(redis.Close)
		DeferCleanup(w.QueueInspector.Close)
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(w.DB)
		testhelpers.FlushRedis()
		transport.Reset()
		route(transport, TypePrepareRecordingChunk)
		run = testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{Version: db.RecordingMediaVersion})
		chunk = testhelpers.CreateRecordingChunk(w.DB, &db.RecordingChunk{RunID: run.ID, AIDispatched: true})
		prep = testhelpers.CreateChunkMediaPreparation(w.DB, &db.ChunkMediaPreparation{
			ChunkID: chunk.ID, UseCloudTasks: true, DispatchVersion: 3,
		})
		payload = recordingMediaTask{run.ID, prep.ID, prep.DispatchVersion}
		taskID = recordingMediaTaskID(TypePrepareRecordingChunk, payload)
	})
	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
		if prep.UseCloudTasks {
			pending, err := w.QueueInspector.ListPendingTasks(RecordingChunkQueueName)
			if !errors.Is(err, asynq.ErrQueueNotFound) {
				Expect(err).NotTo(HaveOccurred())
				Expect(pending).To(BeEmpty())
			}
		}
	})

	load := func() db.ChunkMediaPreparation {
		GinkgoHelper()
		var current db.ChunkMediaPreparation
		Expect(w.DB.First(&current, prep.ID).Error).To(Succeed())
		return current
	}
	kick := func() error {
		return DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run.ID)
	}
	create := func(status int) {
		transport.New(api).Post(endpoint).Reply(status).BodyString("{}")
	}
	delivery := func() []byte {
		GinkgoHelper()
		var request cloudtasks.CreateTaskRequest
		Expect(json.Unmarshal(transport.Requests()[0].Body, &request)).To(Succeed())
		Expect(request.Task.Name).To(Equal(queuePath + "/tasks/" + sanitizeCloudTaskID(taskID)))
		Expect(request.Task.DispatchDeadline).To(Equal("300s"))
		body, err := base64.StdEncoding.DecodeString(request.Task.HttpRequest.Body)
		Expect(err).NotTo(HaveOccurred())
		var envelope CloudTasksTaskEnvelope
		Expect(json.Unmarshal(body, &envelope)).To(Succeed())
		Expect(envelope.Type).To(Equal(TypePrepareRecordingChunk))
		Expect(envelope.MaxRetry).To(BeZero())
		Expect(envelope.TimeoutSeconds).To(Equal(int64(300)))
		Expect([]byte(envelope.Payload)).To(MatchJSON([]byte(recordingJSON(payload))))
		return body
	}
	post := func(requestCtx context.Context, body []byte, retryCount string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(requestCtx, http.MethodPost, "/tasks", bytes.NewReader(body))
		req.Header.Set(cloudTasksRetryHeader, retryCount)
		rec := httptest.NewRecorder()
		w.NewHTTPTaskHandler().ServeHTTP(rec, req)
		return rec
	}
	deliver := func(body []byte) {
		GinkgoHelper()
		rec := post(ctx, body, "0")
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
	}

	It("commits the reservation before CreateTask and suppresses an overlapping kick", func() {
		create(http.StatusOK)
		kickCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		route(roundTripInspector{base: transport, onRequest: func(req *http.Request) {
			limit, _ := kickCtx.Deadline()
			deadline, ok := req.Context().Deadline()
			Expect(ok).To(BeTrue())
			Expect(deadline).To(BeTemporally("<=", limit))
			var profileID uint
			Expect(w.DB.Raw("SELECT id FROM profiles WHERE id = ? FOR UPDATE NOWAIT", run.ProfileID).Scan(&profileID).Error).To(Succeed())
			Expect(profileID).To(Equal(run.ProfileID))
			Expect(load().CloudTaskCheckAt).NotTo(BeNil())
			// A second publisher runs while the first is still waiting for the queue.
			route(transport, TypePrepareRecordingChunk)
			Expect(kick()).To(Succeed())
		}}, TypePrepareRecordingChunk)
		Expect(DispatchRecordingMedia(kickCtx, w.DB, w.QueueClient, run.ID)).To(Succeed())
		Expect(kick()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(1))
		delivery()
	})

	It("keeps Redis preparations on Redis after enablement and rejects HTTP claims", func() {
		prep.UseCloudTasks = false
		Expect(w.DB.Model(&prep).Update("use_cloud_tasks", false).Error).To(Succeed())
		Expect(kick()).To(Succeed())
		info, err := w.QueueInspector.GetTaskInfo(RecordingChunkQueueName, taskID)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Type).To(Equal(TypePrepareRecordingChunk))
		deliver(recordingJSON(CloudTasksTaskEnvelope{Type: info.Type, Payload: info.Payload}))
		Expect(load().Attempts).To(BeZero())
		Expect(transport.Requests()).To(BeEmpty())
	})

	mockChunkVideo := func() {
		GinkgoHelper()
		path := integrityTestVideo(ctx, GinkgoT().TempDir(), "source", "color=c=red:size=96x64:rate=30:duration=1")
		source, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		transport.New(testhelpers.GCSBaseURL).Get(fmt.Sprintf("/test-bucket/%s?generation=%d", chunk.SourceObject, chunk.SourceGeneration)).
			Reply(http.StatusOK).Body(source)
		// The upload name includes the lease token allocated by the HTTP claim.
		w.StorageClient, err = testhelpers.NewStorageClient(w.BucketName, roundTripInspector{base: transport, onRequest: func(req *http.Request) {
			if req.URL.Path != "/test-bucket/"+chunk.SourceObject {
				return
			}
			var current db.ChunkMediaPreparation
			Expect(w.DB.WithContext(req.Context()).First(&current, prep.ID).Error).To(Succeed())
			object := fmt.Sprintf("videos/%d/%s/derived/chunks/%d/%s.mp4", run.ProfileID, run.SessionID, prep.ID, current.LeaseToken)
			attrs := map[string]any{"name": object, "bucket": w.BucketName, "generation": "42", "size": "1024"}
			transport.New(testhelpers.GCSBaseURL).Post("/upload/storage/v1/b/test-bucket/o").
				MatchBodyContains(object).Reply(http.StatusOK).JSON(attrs)
			transport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/test-bucket/o/" + object).Reply(http.StatusOK).JSON(attrs)
		}})
		Expect(err).NotTo(HaveOccurred())
	}

	It("pins Cloud ownership through rollback and publishes the prepared video only once", func() {
		if !hasFfmpeg() {
			Skip("ffmpeg required for the recording fixture")
		}
		route(transport)
		create(http.StatusOK)
		Expect(kick()).To(Succeed())
		body := delivery()
		Expect(w.HandlePrepareRecordingChunkTask(ctx, asynq.NewTask(TypePrepareRecordingChunk, recordingJSON(payload)))).To(Succeed())
		Expect(load().Attempts).To(BeZero())

		mockChunkVideo()
		deliver(body)
		deliver(body)
		current := load()
		Expect(current.State).To(Equal("READY"))
		Expect(current.ExecutionBackend).To(Equal("cloud_tasks"))
		Expect(current.Attempts).To(Equal(1))
		Expect(current.OutputGeneration).To(Equal(int64(42)))
		Expect(recordingPipelineUploadedMedia(transport, current.OutputObject)).NotTo(BeEmpty())
		Expect(transport.Requests()).To(HaveLen(4))
	})

	Context("when both HTTP worker DB connections are in use", func() {
		var body []byte
		var reserved db.ChunkMediaPreparation

		BeforeEach(func() {
			create(http.StatusOK)
			Expect(kick()).To(Succeed())
			body = delivery()
			reserved = load()
			pool, err := w.DB.DB()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.SetMaxOpenConns, pool.Stats().MaxOpenConnections)
			pool.SetMaxOpenConns(2)
			requestCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			held, err := pool.Conn(requestCtx)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(held.Close)
			second, err := pool.Conn(requestCtx)
			Expect(err).NotTo(HaveOccurred())
			defer second.Close()
			rec := post(requestCtx, body, "0")
			Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
			Expect(rec.Header().Get("Retry-After")).To(Equal("30"))
			Expect(rec.Body.String()).To(MatchJSON(`{"status":"db_busy"}`))
		})

		It("preserves the original reservation without claiming or enqueueing another task", func() {
			Expect(kick()).To(Succeed())
			pending := load()
			Expect(pending.State).To(Equal("PENDING"))
			Expect(pending.Attempts).To(BeZero())
			Expect(pending.LeaseToken).To(BeEmpty())
			Expect(pending.CloudTaskCheckAt).To(Equal(reserved.CloudTaskCheckAt))
			Expect(pending.DispatchVersion).To(Equal(reserved.DispatchVersion))
			Expect(transport.Requests()).To(HaveLen(1))
		})

		It("publishes once on redelivery with one free connection", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg required for the recording fixture")
			}
			mockChunkVideo()
			retryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			Expect(post(retryCtx, body, "1").Code).To(Equal(http.StatusOK))
			Expect(post(retryCtx, body, "2").Code).To(Equal(http.StatusOK))
			current := load()
			Expect(current.State).To(Equal("READY"))
			Expect(current.Attempts).To(Equal(1))
			Expect(transport.Requests()).To(HaveLen(4))
		})
	})

	DescribeTable("classifies PostgreSQL errors during checkout", func(code string, expectedStatus int, retryAfter string) {
		create(http.StatusOK)
		Expect(kick()).To(Succeed())
		scoped := *w
		scoped.DB = w.DB.WithContext(ctx)
		scoped.DB.AddError(fmt.Errorf("connect: %w", &pgconn.PgError{Code: code}))
		rec := httptest.NewRecorder()
		scoped.NewHTTPTaskHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(delivery())))
		Expect(rec.Code).To(Equal(expectedStatus))
		Expect(rec.Header().Get("Retry-After")).To(Equal(retryAfter))
		Expect(load().Attempts).To(BeZero())
	},
		Entry("connection limit", "53300", http.StatusServiceUnavailable, "30"),
		Entry("invalid credentials", "28P01", http.StatusInternalServerError, ""),
	)

	It("keeps errors from inside the claim separate from checkout failures", func() {
		cause := &pgconn.PgError{Code: "53300"}
		err := w.withTaskClaim(ctx, true, func(*Worker) error { return cause })
		Expect(err).To(BeIdenticalTo(cause))
	})

	It("does not classify a cancelled request as DB pressure", func() {
		create(http.StatusOK)
		Expect(kick()).To(Succeed())
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		rec := post(cancelled, delivery(), "0")
		Expect(rec.Code).To(Equal(http.StatusInternalServerError))
		Expect(rec.Header().Get("Retry-After")).To(BeEmpty())
		Expect(load().Attempts).To(BeZero())
	})

	It("fails only the rejected preparation while recording can still accept chunks", func() {
		create(http.StatusForbidden)
		Expect(kick()).To(HaveOccurred())
		Expect(kick()).To(Succeed())
		Expect(load().State).To(Equal("FAILED"))
		Expect(w.DB.First(&run, run.ID).Error).To(Succeed())
		Expect(run.State).To(Equal("RECORDING"))
		Expect(transport.Requests()).To(HaveLen(1))
	})

	It("ignores a stale missing-task lookup when the preparation has already been claimed", func() {
		create(http.StatusConflict)
		Expect(kick()).To(Succeed())
		Expect(w.DB.Model(&prep).Update("cloud_task_check_at", time.Now().Add(-time.Second)).Error).To(Succeed())
		transport.New(api).Get(endpoint + "/" + sanitizeCloudTaskID(taskID)).Reply(http.StatusNotFound).BodyString("{}")
		route(roundTripInspector{base: transport, onRequest: func(*http.Request) {
			_, err := w.claimRecordingMedia(ctx, run, "chunk_media_preparations", prep.ID, prep.DispatchVersion, "PENDING")
			Expect(err).NotTo(HaveOccurred())
		}})
		Expect(w.recoverCloudChunks(ctx)).To(Succeed())
		Expect(load().State).To(Equal("RUNNING"))
		Expect(transport.Requests()).To(HaveLen(2))
	})

	It("records a failed download once even if the same HTTP task arrives again", func() {
		create(http.StatusOK)
		Expect(kick()).To(Succeed())
		body := delivery()
		var err error
		w.StorageClient, err = testhelpers.NewStorageClient(w.BucketName, transport)
		Expect(err).NotTo(HaveOccurred())
		transport.New(testhelpers.GCSBaseURL).Get(fmt.Sprintf("/test-bucket/%s?generation=%d", chunk.SourceObject, chunk.SourceGeneration)).
			Reply(http.StatusNotFound).BodyString("not found")
		deliver(body)
		deliver(body)
		current := load()
		Expect(current.State).To(Equal("FAILED"))
		Expect(current.Attempts).To(Equal(1))
		Expect(current.CloudTaskCheckAt).To(BeNil())
		Expect(transport.Requests()).To(HaveLen(2))
	})

	DescribeTable("reconciles uncertain delivery by its original task ID after rollback", func(status int, want string) {
		create(http.StatusGatewayTimeout)
		Expect(kick()).To(Succeed())
		Expect(load().CloudTaskCheckAt).NotTo(BeNil())
		Expect(w.DB.Model(&prep).Update("cloud_task_check_at", time.Now().Add(-time.Second)).Error).To(Succeed())
		route(transport)
		transport.New(api).Get(endpoint + "/" + sanitizeCloudTaskID(taskID)).Reply(status).BodyString("{}")
		err := w.recoverRecordingMediaOnce(ctx)
		if status == http.StatusForbidden {
			Expect(err).To(MatchError(ContainSubstring("403")))
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		w.recoverRecordingMedia(ctx)
		Expect(load().State).To(Equal(want))
		Expect(transport.Requests()).To(HaveLen(2))
	},
		Entry("present", http.StatusOK, "PENDING"),
		Entry("permission error", http.StatusForbidden, "PENDING"),
		Entry("missing", http.StatusNotFound, "FAILED"),
	)

	It("marks an interrupted Cloud attempt failed instead of scheduling another encode", func() {
		Expect(w.DB.Model(&prep).Updates(map[string]any{
			"state": "RUNNING", "attempts": 1, "lease_token": "lost",
			"lease_expires_at": time.Now().Add(-time.Second),
		}).Error).To(Succeed())
		w.recoverRecordingMedia(ctx)
		Expect(load().State).To(Equal("FAILED"))
		Expect(transport.Requests()).To(BeEmpty())
	})
})
