package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	"github.com/hibiken/asynq"
	"github.com/oklog/ulid/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
	"gorm.io/gorm"
)

var _ = Describe("Activity review Cloud Tasks lock isolation and RunSeq lifecycle", Ordered, ContinueOnFailure, func() {
	var (
		conn             *gorm.DB
		queue            *asynq.Client
		inspector        *asynq.Inspector
		transport        *testhelpers.MockTransport
		storageTransport *testhelpers.MockTransport
		profile          db.Profile
		session          db.Session
	)

	const (
		geminiBase    = "https://generativelanguage.googleapis.com"
		testQueuePath = "projects/my-proj/locations/asia-northeast3/queues/activity-review"
		testTargetURL = "https://worker-http.run.app/tasks"
	)

	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		transport = testhelpers.NewMockTransport()
		storageTransport = testhelpers.NewMockTransport()
		queue = testhelpers.NewQueueClient()
		inspector = testhelpers.NewQueueInspector()
		DeferCleanup(queue.Close)
		DeferCleanup(inspector.Close)
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		testhelpers.FlushRedis()
		profile = testhelpers.CreateProfile(conn, &db.Profile{})
		sessionID := "WOD-20261202-" + ulid.Make().String()
		session = testhelpers.CreateSession(conn, &db.Session{
			SessionID:   sessionID,
			ProfileID:   profile.ID,
			WorkoutType: WorkoutTypeWOD,
		})
		transport.Reset()
		storageTransport.Reset()
	})

	makeWorker := func(ctService *cloudtasks.Service) *Worker {
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:       "test",
			BaseURL:      geminiBase,
			HTTPClient:   &http.Client{Transport: transport},
			PollInterval: time.Millisecond,
			Sleep:        func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())
		storage, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(err).NotTo(HaveOccurred())

		routing := NewRoutingQueueClient(queue, ctService, CloudTasksConfig{
			EnabledTypes:   []string{TypeActivityReview},
			QueuePaths:     map[string]string{TypeActivityReview: testQueuePath},
			TargetURL:      testTargetURL,
			ServiceAccount: "run-sa@my-proj.iam.gserviceaccount.com",
			Logger:         zap.NewNop(),
		})
		w := NewWorker(conn, storage, "test-bucket", client, routing, zap.NewNop())
		return w
	}

	createChunkRow := func(start, end float64) db.ChunkAnalysisResult {
		row := liveTestRow(0, start, end)
		row.ID = 0
		row.ProfileID = profile.ID
		row.SessionID = session.SessionID
		row.FilePath = fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_%g.mp4", profile.ID, session.SessionID, start)
		return testhelpers.CreateChunkAnalysisResult(conn, &row)
	}

	Context("HTTP review redelivery", func() {
		var handler http.Handler

		BeforeAll(func() {
			handler = makeWorker(nil).NewHTTPTaskHandler()
			pool, err := conn.DB()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pool.SetMaxOpenConns, pool.Stats().MaxOpenConnections)
			pool.SetMaxOpenConns(1)
		})

		DescribeTable("acknowledges a recorded execution failure and leaves it for manual resume", func(runSeq, pollSeq int) {
			row := createChunkRow(0, 10)
			summary := activity.Build([]db.ChunkAnalysisResult{row}, nil)
			summary.MediaGeneration = "17"
			summary.ReviewState = "queued"
			p := ActivityReviewPayload{
				SessionID: session.SessionID, ProfileID: profile.ID, SourceVersion: summary.SourceVersion,
				Object:     fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID),
				Generation: 17, RunSeq: runSeq,
			}
			ledger := activity.ReviewWindowLedger{
				SourceVersion: p.SourceVersion, MediaGeneration: p.Generation, ReviewVersion: activity.Version,
				RunSeq: runSeq, EnqueueStatus: activity.ReviewEnqueueDispatched,
			}
			initial := ActivityReviewTaskID(p.ProfileID, p.SessionID, p.SourceVersion, p.Generation, p.RunSeq)
			current := initial
			if pollSeq > 0 {
				now := time.Now().UTC()
				summary.ReviewState = "running"
				ledger.StartedAt, ledger.NextPollAt = &now, &now
				ledger.BatchPollSeq = pollSeq
				ledger.PollEnqueueStatus = activity.ReviewEnqueueDispatched
				current = ActivityReviewPollTaskID(p.ProfileID, p.SessionID, p.SourceVersion, p.Generation, p.RunSeq, pollSeq)
			}
			Expect(conn.Model(&session).Updates(map[string]any{
				"activity_summary": recordingJSON(summary), "activity_review_attempts": recordingJSON(ledger),
			}).Error).To(Succeed())

			body := recordingJSON(CloudTasksTaskEnvelope{
				Type: TypeActivityReview, Payload: json.RawMessage(recordingJSON(p)), MaxRetry: 5,
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			deliver := func(taskID string, retry string) {
				GinkgoHelper()
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/tasks", bytes.NewReader(body))
				req.Header.Set(cloudTasksNameHeader, sanitizeCloudTaskID(taskID))
				req.Header.Set(cloudTasksRetryHeader, retry)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				Expect(rec.Code).To(Equal(http.StatusOK))
			}
			deliver("unknown", "1")
			if pollSeq > 0 {
				deliver("", "1")
				deliver(initial, "1")
				deliver(ActivityReviewPollTaskID(p.ProfileID, p.SessionID, p.SourceVersion, p.Generation, p.RunSeq, pollSeq-1), "1")
			}
			Expect(storageTransport.Requests()).To(BeEmpty())
			storageTransport.New(testhelpers.GCSBaseURL).Get("/test-bucket/" + p.Object + "?generation=17").
				Reply(http.StatusNotFound).BodyString("not found")
			deliver(current, "1")
			deliver(current, "2")
			Expect(storageTransport.Verify()).To(Succeed())
			Expect(storageTransport.Requests()).To(HaveLen(1))
			Expect(transport.Requests()).To(BeEmpty())
			Expect(conn.First(&session, session.ID).Error).To(Succeed())
			Expect(json.Unmarshal(session.ActivitySummary, &summary)).To(Succeed())
			Expect(summary.ReviewState).To(Equal("failed"))
			canResume, reason := activity.EvaluateResume(&summary, session.ActivityReviewAttempts, false, time.Now())
			Expect(canResume).To(BeTrue())
			Expect(reason).To(Equal(activity.ResumeReasonExecutionFailed))
		},
			Entry("initial delivery", 1, 0),
			Entry("current poll after stale deliveries", 1, 3),
			Entry("legacy unsequenced poll", 0, 2),
		)
	})

	It("dispatches the current source when a failed chunk completes during the GCS lookup", func() {
		row := createChunkRow(0, 10)
		Expect(conn.Model(&row).Update("status", "FAILED").Error).To(Succeed())
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID)
		storageTransport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/test-bucket/o/" + object).
			Reply(200).JSON(map[string]any{"name": object, "bucket": "test-bucket", "generation": "17"})
		ctTransport := testhelpers.NewMockTransport()
		ctTransport.New("https://cloudtasks.googleapis.com").Post("/v2/" + testQueuePath + "/tasks").
			Reply(200).JSON(map[string]any{"name": testQueuePath + "/tasks/review"})
		svc, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: ctTransport}))
		Expect(err).NotTo(HaveOccurred())
		w := makeWorker(svc)
		w.StorageClient, err = testhelpers.NewStorageClient("test-bucket", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			// Complete the chunk between the eligibility read and the locked reservation.
			if err := conn.Model(&row).Update("status", "COMPLETED").Error; err != nil {
				return nil, err
			}
			return storageTransport.RoundTrip(r)
		}))
		Expect(err).NotTo(HaveOccurred())

		p := VideoAnalysisPayload{ProfileID: profile.ID, SessionID: session.SessionID}
		Expect(w.enqueueActivityReview(context.Background(), p, "gs://test-bucket/"+object)).To(Succeed())
		Expect(storageTransport.Verify()).To(Succeed())
		Expect(ctTransport.Verify()).To(Succeed())
		Expect(ctTransport.Requests()).To(HaveLen(1))
		var request cloudtasks.CreateTaskRequest
		Expect(json.Unmarshal(ctTransport.Requests()[0].Body, &request)).To(Succeed())
		body, err := base64.StdEncoding.DecodeString(request.Task.HttpRequest.Body)
		Expect(err).NotTo(HaveOccurred())
		var envelope CloudTasksTaskEnvelope
		Expect(json.Unmarshal(body, &envelope)).To(Succeed())
		var payload ActivityReviewPayload
		Expect(json.Unmarshal(envelope.Payload, &payload)).To(Succeed())
		Expect(conn.First(&row, row.ID).Error).To(Succeed())
		expected := activity.SourceVersion([]db.ChunkAnalysisResult{row})
		Expect(payload.SourceVersion).To(Equal(expected))
		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		ledger, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
		Expect(ok).To(BeTrue())
		Expect(ledger.SourceVersion).To(Equal(expected))
		Expect(ledger.EnqueueStatus).To(Equal(activity.ReviewEnqueueDispatched))
		var summary activity.Summary
		Expect(json.Unmarshal(session.ActivitySummary, &summary)).To(Succeed())
		Expect(summary.SourceVersion).To(Equal(expected))
		Expect(summary.ReviewState).To(Equal("queued"))
		Expect(summary.Movements).To(HaveLen(1))
	})

	It("does not replace a newer merged generation even if chunk observations have changed", func() {
		createChunkRow(0, 10)
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID)
		ledger := activity.ReviewWindowLedger{
			SourceVersion: "earlier-observations", MediaGeneration: 18, ReviewVersion: activity.Version, RunSeq: 3,
		}
		Expect(conn.Model(&session).Update("activity_review_attempts", recordingJSON(ledger)).Error).To(Succeed())
		storageTransport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/test-bucket/o/" + object).
			Reply(200).JSON(map[string]any{"name": object, "bucket": "test-bucket", "generation": "17"})

		w := makeWorker(nil)
		p := VideoAnalysisPayload{ProfileID: profile.ID, SessionID: session.SessionID}
		Expect(w.enqueueActivityReview(context.Background(), p, "gs://test-bucket/"+object)).To(Succeed())
		Expect(storageTransport.Verify()).To(Succeed())
		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		Expect([]byte(session.ActivityReviewAttempts)).To(MatchJSON([]byte(recordingJSON(ledger))))
	})

	It("releases profiles FOR UPDATE before calling Cloud Tasks CreateTask on initial enqueue", func() {
		createChunkRow(0, 10)
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID)
		storageTransport.New(testhelpers.GCSBaseURL).
			Get("/storage/v1/b/test-bucket/o/" + object).
			Reply(200).
			JSON(map[string]any{"name": object, "bucket": "test-bucket", "generation": "17"})

		ctStarted := make(chan struct{})
		ctRelease := make(chan struct{})
		ctService := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			close(ctStarted)
			<-ctRelease
			rw.Header().Set("Content-Type", "application/json")
			_, _ = rw.Write([]byte(`{"name":"projects/my-proj/locations/asia-northeast3/queues/activity-review/tasks/ok-1"}`))
		})
		w := makeWorker(ctService)

		enqueueDone := make(chan error, 1)
		go func() {
			enqueueDone <- w.enqueueActivityReview(
				context.Background(),
				VideoAnalysisPayload{ProfileID: profile.ID, SessionID: session.SessionID},
				"gs://test-bucket/"+object,
			)
		}()

		Eventually(ctStarted, 3*time.Second).Should(BeClosed())

		// Acquire the exact same profile FOR UPDATE lock while CreateTask is stalled:
		// must complete immediately without waiting for Cloud Tasks.
		lockAcquired := make(chan error, 1)
		go func() {
			lockAcquired <- db.WithSessionAutomaticWork(context.Background(), conn, profile.ID, session.SessionID, func(*gorm.DB) error {
				return nil
			})
		}()
		Eventually(lockAcquired, time.Second).Should(Receive(BeNil()))

		close(ctRelease)
		Eventually(enqueueDone, 3*time.Second).Should(Receive(BeNil()))

		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeEmpty(), "Cloud Tasks-enabled review must not enqueue to Redis")

		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		ledger, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
		Expect(ok).To(BeTrue())
		Expect(ledger.RunSeq).To(Equal(1))
		Expect(ledger.EnqueueStatus).To(Equal(activity.ReviewEnqueueDispatched))
		Expect(ledger.QueuedAt).NotTo(BeNil())
	})

	It("releases profiles FOR UPDATE before calling Cloud Tasks CreateTask on scoped batch poll enqueue", func() {
		createChunkRow(0, 10)
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID)
		rows, err := (&Worker{DB: conn}).activityRows(context.Background(), profile.ID, session.SessionID)
		Expect(err).NotTo(HaveOccurred())

		now := time.Now().UTC()
		seedLedger := activity.ReviewWindowLedger{
			SourceVersion:     activity.SourceVersion(rows),
			MediaGeneration:   17,
			ReviewVersion:     activity.Version,
			Planned:           true,
			Object:            object,
			RunSeq:            1,
			EnqueueStatus:     activity.ReviewEnqueueDispatched,
			QueuedAt:          &now,
			StartedAt:         &now,
			BatchPollSeq:      1,
			PollEnqueueStatus: activity.ReviewEnqueueReserved,
			NextPollAt:        &now,
		}
		rawLedger, err := json.Marshal(seedLedger)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Model(&session).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error).To(Succeed())

		ctStarted := make(chan struct{})
		ctRelease := make(chan struct{})
		ctService := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			close(ctStarted)
			<-ctRelease
			rw.Header().Set("Content-Type", "application/json")
			_, _ = rw.Write([]byte(`{"name":"projects/my-proj/locations/asia-northeast3/queues/activity-review/tasks/poll-1"}`))
		})
		w := makeWorker(ctService)

		workCtx, done, err := w.withSessionWorkContext(context.Background(), session.SessionID, profile.ID, false, nil)
		Expect(err).NotTo(HaveOccurred())
		defer done()
		scoped := w.scopedSessionWorker(workCtx)

		payload := ActivityReviewPayload{
			SessionID:     session.SessionID,
			ProfileID:     profile.ID,
			SourceVersion: seedLedger.SourceVersion,
			Object:        object,
			Generation:    17,
			RunSeq:        1,
		}
		nextPollAt := now.Add(15 * time.Second)
		pollDone := make(chan error, 1)
		go func() {
			pollDone <- scoped.enqueueActivityReviewBatchPoll(workCtx, payload, 1, nextPollAt)
		}()

		Eventually(ctStarted, 3*time.Second).Should(BeClosed())

		lockAcquired := make(chan error, 1)
		go func() {
			lockAcquired <- db.WithSessionAutomaticWork(context.Background(), conn, profile.ID, session.SessionID, func(*gorm.DB) error {
				return nil
			})
		}()
		Eventually(lockAcquired, time.Second).Should(Receive(BeNil()))

		close(ctRelease)
		Eventually(pollDone, 3*time.Second).Should(Receive(BeNil()))

		scheduled, err := inspector.ListScheduledTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(scheduled).To(BeEmpty())

		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		ledger, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
		Expect(ok).To(BeTrue())
		Expect(ledger.PollEnqueueStatus).To(Equal(activity.ReviewEnqueueDispatched))
		Expect(ledger.NextPollAt).To(HaveValue(BeTemporally("==", nextPollAt)))
	})

	It("keeps an uncertain Cloud Tasks poll running until the scheduled poll grace expires", func() {
		row := createChunkRow(0, 10)
		summary := activity.Build([]db.ChunkAnalysisResult{row}, nil)
		summary.MediaGeneration = "17"
		summary.ReviewState = "running"
		payload := ActivityReviewPayload{
			ProfileID: profile.ID, SessionID: session.SessionID, SourceVersion: summary.SourceVersion,
			Generation: 17, RunSeq: 1, Object: fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID),
		}
		expiry := time.Now().UTC().Add(time.Minute)
		ledger := activity.ReviewWindowLedger{
			SourceVersion: payload.SourceVersion, MediaGeneration: payload.Generation,
			ReviewVersion: activity.Version, RunSeq: payload.RunSeq, Planned: true,
			Windows: []activity.ReviewWindowSlot{{
				Key: "w1", ChunkIDs: []uint{row.ID}, State: "pending", BatchJobName: "batches/active",
				LeaseToken: "other-worker", LeaseExpiresAt: &expiry,
			}},
			BatchJobs: []activity.ReviewBatchJob{{JobName: "batches/active", WindowKeys: []string{"w1"}}},
		}
		Expect(conn.Model(&session).Updates(map[string]any{
			"activity_summary": recordingJSON(summary), "activity_review_attempts": recordingJSON(ledger),
		}).Error).To(Succeed())

		ctTransport := testhelpers.NewMockTransport()
		ctTransport.New("https://cloudtasks.googleapis.com").Post("/v2/" + testQueuePath + "/tasks").
			Reply(http.StatusGatewayTimeout).JSON(map[string]any{"error": map[string]any{"code": 504, "message": "gateway timeout"}})
		ctService, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: ctTransport}))
		Expect(err).NotTo(HaveOccurred())
		w := makeWorker(ctService)
		task, err := NewActivityReviewTask(payload, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(w.HandleActivityReviewTask(WithMaxRetry(context.Background(), 0), task)).To(Succeed())
		Expect(ctTransport.Verify()).To(Succeed())

		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		Expect(json.Unmarshal(session.ActivitySummary, &summary)).To(Succeed())
		Expect(summary.ReviewState).To(Equal("running"))
		Expect(json.Unmarshal(session.ActivityReviewAttempts, &ledger)).To(Succeed())
		Expect(ledger.PollEnqueueStatus).To(Equal(activity.ReviewEnqueueUncertain))
		Expect(ledger.NextPollAt).NotTo(BeNil())
		graceEnds := ledger.NextPollAt.Add(activity.ReviewPollGraceAfter)
		can, _ := activity.EvaluateResume(&summary, session.ActivityReviewAttempts, false, graceEnds.Add(-time.Millisecond))
		Expect(can).To(BeFalse())
		can, reason := activity.EvaluateResume(&summary, session.ActivityReviewAttempts, false, graceEnds)
		Expect(can).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonPollStalled))
	})

	It("does not block recording merge analysis on definitive Cloud Tasks 403 rejection and records resumable failed state", func() {
		createChunkRow(0, 10)
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID)
		storageTransport.New(testhelpers.GCSBaseURL).
			Get("/storage/v1/b/test-bucket/o/" + object).
			Reply(200).
			JSON(map[string]any{"name": object, "bucket": "test-bucket", "generation": "19"})

		run := testhelpers.CreateRecordingMediaRun(conn, &db.RecordingMediaRun{
			ProfileID:        profile.ID,
			SessionID:        session.SessionID,
			Version:          db.RecordingMediaVersion,
			State:            "MERGED",
			MergedObject:     object,
			MergedGeneration: 19,
			MergedBytes:      1024,
			Intervals:        recordingJSON([]concatMediaInterval{{FilePath: fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_0.mp4", profile.ID, session.SessionID), Start: 0, End: 10}}),
			Payload:          recordingJSON(VideoAnalysisPayload{SessionID: session.SessionID, ProfileID: profile.ID, WorkoutType: WorkoutTypeWOD}),
		})
		chunk := testhelpers.CreateRecordingChunk(conn, &db.RecordingChunk{
			RunID:        run.ID,
			SourceURI:    fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_0.mp4", profile.ID, session.SessionID),
			AIDispatched: true,
		})
		entries := []db.RecordingMediaManifestEntry{{ChunkID: chunk.ID, SourceGeneration: chunk.SourceGeneration}}
		run.Manifest = recordingJSON(entries)
		Expect(conn.Model(&run).Update("manifest", run.Manifest).Error).To(Succeed())

		ctService := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusForbidden)
			_, _ = rw.Write([]byte(`{"error":{"code":403,"message":"permission denied"}}`))
		})
		w := makeWorker(ctService)

		Expect(w.coordinateRecordingAnalysis(context.Background(), run)).To(Succeed())

		Expect(conn.First(&run, run.ID).Error).To(Succeed())
		Expect(run.ActivityDispatched).To(BeTrue())
		Expect(run.State).To(Equal("PREPARING_ANALYSIS"))

		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeEmpty())

		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		var summary activity.Summary
		Expect(json.Unmarshal(session.ActivitySummary, &summary)).To(Succeed())
		Expect(summary.ReviewState).To(Equal("failed"))
		canResume, reason := activity.EvaluateResume(&summary, session.ActivityReviewAttempts, false, time.Now().UTC())
		Expect(canResume).To(BeTrue())
		Expect(reason).To(Equal(activity.ResumeReasonEnqueueFailed))
	})

	It("marks ambiguous CreateTask timeouts as uncertain queued without Redis fallback and allows resume after stale threshold", func() {
		createChunkRow(0, 10)
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID)
		storageTransport.New(testhelpers.GCSBaseURL).
			Get("/storage/v1/b/test-bucket/o/" + object).
			Reply(200).
			JSON(map[string]any{"name": object, "bucket": "test-bucket", "generation": "21"})

		timeoutHTTP := &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, context.DeadlineExceeded
			}),
		}
		ctService, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(timeoutHTTP))
		Expect(err).NotTo(HaveOccurred())
		w := makeWorker(ctService)

		err = w.enqueueActivityReview(
			context.Background(),
			VideoAnalysisPayload{ProfileID: profile.ID, SessionID: session.SessionID},
			"gs://test-bucket/"+object,
		)
		Expect(err).To(MatchError(errActivityReviewEnqueueFailed))

		pending, listErr := inspector.ListPendingTasks("default")
		Expect(listErr).NotTo(HaveOccurred())
		Expect(pending).To(BeEmpty())

		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		var summary activity.Summary
		Expect(json.Unmarshal(session.ActivitySummary, &summary)).To(Succeed())
		Expect(summary.ReviewState).To(Equal("queued"))

		ledger, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
		Expect(ok).To(BeTrue())
		Expect(ledger.EnqueueStatus).To(Equal(activity.ReviewEnqueueUncertain))
		Expect(ledger.QueuedAt).NotTo(BeNil())

		canNow, _ := activity.EvaluateResume(&summary, session.ActivityReviewAttempts, false, *ledger.QueuedAt)
		Expect(canNow).To(BeFalse())

		canAfter, reasonAfter := activity.EvaluateResume(&summary, session.ActivityReviewAttempts, false, ledger.QueuedAt.Add(activity.ReviewQueuedStaleAfter))
		Expect(canAfter).To(BeTrue())
		Expect(reasonAfter).To(Equal(activity.ResumeReasonQueueTimeout))
	})

	DescribeTable("drops stale RunSeq task deliveries before any GCS or Gemini work", func(taskSeq int) {
		row := createChunkRow(0, 10)
		srcVer := activity.SourceVersion([]db.ChunkAnalysisResult{row})
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID)

		now := time.Now().UTC()
		newerLedger := activity.ReviewWindowLedger{
			SourceVersion:   srcVer,
			MediaGeneration: 1,
			ReviewVersion:   activity.Version,
			Object:          object,
			RunSeq:          2,
			EnqueueStatus:   activity.ReviewEnqueueReserved,
			QueuedAt:        &now,
		}
		rawLedger, err := json.Marshal(newerLedger)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Model(&session).Update("activity_review_attempts", db.NullableJSONDocument(rawLedger)).Error).To(Succeed())

		w := makeWorker(nil)
		payload := ActivityReviewPayload{
			SessionID:     session.SessionID,
			ProfileID:     profile.ID,
			SourceVersion: srcVer,
			Object:        object,
			Generation:    1,
			RunSeq:        taskSeq,
		}
		task, err := NewActivityReviewTask(payload, 0)
		Expect(err).NotTo(HaveOccurred())
		if taskSeq == 0 {
			Expect(string(task.Payload())).NotTo(ContainSubstring("run_seq"))
		}

		ctx := context.Background()
		Expect(w.HandleActivityReviewTask(ctx, task)).To(Succeed())
		// An already-running delivery must also lose its write rights once
		// manual resume reserves a new sequence.
		Expect(w.saveActivityReview(ctx, payload, &activity.Summary{ReviewState: "failed"})).To(MatchError(errActivitySourceSuperseded))
		Expect(w.finalizeActivityReviewLedger(ctx, payload, "old-token")).To(MatchError(errActivitySourceSuperseded))
		Expect(w.recordActivityReviewExecutionFailure(ctx, payload, "old-token", "stale failure")).To(Succeed())
		Expect(storageTransport.Requests()).To(BeEmpty())
		Expect(transport.Requests()).To(BeEmpty())

		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		persisted, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
		Expect(ok).To(BeTrue())
		Expect(persisted.RunSeq).To(Equal(2))
		Expect([]byte(session.ActivityReviewAttempts)).To(MatchJSON(rawLedger))
	}, Entry("sequenced delivery", 1),
		Entry("pre-migration delivery", 0),
	)

	It("accepts a pre-migration activity delivery for an unsequenced ledger", func() {
		row := createChunkRow(0, 10)
		rows := []db.ChunkAnalysisResult{row}
		payload := ActivityReviewPayload{
			SessionID: session.SessionID, ProfileID: profile.ID,
			SourceVersion: activity.SourceVersion(rows),
			Generation:    1, Object: fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID),
		}
		var obs activity.Observations
		Expect(json.Unmarshal(liveTestObservations(2, 4), &obs)).To(Succeed())
		stored := activity.Build(rows, nil)
		stored.ReviewState = "queued"
		stored.MediaGeneration = "1"
		stored.Reviews = []activity.ReviewedChunk{{ChunkID: row.ID, State: "completed", Observations: obs}}
		slot := activity.ReviewWindowSlot{
			Key: "last-window", State: "completed", ChunkIDs: []uint{row.ID}, Indices: []int{0},
			Valid: true, CoreEnd: 10, WinEnd: 10, ReservedAttempts: activity.ReviewMaxWindowAttempts,
			ChunkReviews: stored.Reviews,
		}
		ledger := activity.ReviewWindowLedger{
			SourceVersion: payload.SourceVersion, MediaGeneration: payload.Generation, ReviewVersion: activity.Version,
			Planned: true, Windows: []activity.ReviewWindowSlot{slot},
		}
		rawSummary, err := json.Marshal(stored)
		Expect(err).NotTo(HaveOccurred())
		rawLedger, err := json.Marshal(ledger)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Model(&session).Updates(map[string]any{
			"activity_summary": db.JSONDocument(rawSummary), "activity_review_attempts": db.NullableJSONDocument(rawLedger),
		}).Error).To(Succeed())

		task, err := NewActivityReviewTask(payload, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(makeWorker(nil).HandleActivityReviewTask(context.Background(), task)).To(Succeed())
		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		var summary activity.Summary
		Expect(json.Unmarshal(session.ActivitySummary, &summary)).To(Succeed())
		Expect(summary.ReviewState).To(Equal("completed"))
	})

	It("keeps a matching legacy batch job active when reserving a sequenced run", func() {
		row := createChunkRow(0, 10)
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID)
		ledger := activity.ReviewWindowLedger{
			SourceVersion:   activity.SourceVersion([]db.ChunkAnalysisResult{row}),
			MediaGeneration: 5, ReviewVersion: activity.Version,
			Windows: []activity.ReviewWindowSlot{
				{Key: "w1", State: "pending", BatchJobName: "batches/current", ChunkIDs: []uint{row.ID}},
			},
			BatchJobs:         []activity.ReviewBatchJob{{JobName: "batches/current", WindowKeys: []string{"w1"}}},
			PendingCancelJobs: []string{"batches/obsolete"},
		}
		raw, err := json.Marshal(ledger)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Model(&session).Update("activity_review_attempts", db.NullableJSONDocument(raw)).Error).To(Succeed())
		storageTransport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/test-bucket/o/" + object).
			Reply(200).JSON(map[string]any{"name": object, "bucket": "test-bucket", "generation": "5"})
		svc := newTestCloudTasksService(func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			_, _ = rw.Write([]byte(`{}`))
		})
		w := makeWorker(svc)
		Expect(w.enqueueActivityReview(context.Background(), VideoAnalysisPayload{ProfileID: profile.ID, SessionID: session.SessionID}, "gs://test-bucket/"+object)).To(Succeed())
		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		next, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
		Expect(ok).To(BeTrue())
		Expect(next.RunSeq).To(Equal(1))
		Expect(next.PendingCancelJobs).To(Equal(ledger.PendingCancelJobs))
		Expect(next.BatchJobs).To(Equal(ledger.BatchJobs))
	})

	DescribeTable("finishes a resumed summary without additional media or AI calls", func(windowState, finalState string) {
		row := createChunkRow(0, 10)
		rows := []db.ChunkAnalysisResult{row}
		p := ActivityReviewPayload{
			SessionID: session.SessionID, ProfileID: profile.ID, SourceVersion: activity.SourceVersion(rows),
			Object: fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID), Generation: 5, RunSeq: 2,
		}
		slot := activity.ReviewWindowSlot{
			Key: "last-window", State: windowState, ChunkIDs: []uint{row.ID}, Indices: []int{0},
			Valid: true, CoreEnd: 10, WinEnd: 10, ReservedAttempts: activity.ReviewMaxWindowAttempts,
		}
		stored := activity.Build(rows, nil)
		stored.ReviewState = "queued"
		stored.MediaGeneration = "5"
		if windowState == "completed" {
			var obs activity.Observations
			Expect(json.Unmarshal(liveTestObservations(2, 4), &obs)).To(Succeed())
			stored.Reviews = []activity.ReviewedChunk{{ChunkID: row.ID, State: "completed", Observations: obs}}
			slot.ChunkReviews = stored.Reviews
		}
		ledger := activity.ReviewWindowLedger{
			SourceVersion: p.SourceVersion, MediaGeneration: p.Generation, ReviewVersion: activity.Version,
			Planned: true, RunSeq: p.RunSeq, Windows: []activity.ReviewWindowSlot{slot},
		}
		rawSummary, err := json.Marshal(stored)
		Expect(err).NotTo(HaveOccurred())
		rawLedger, err := json.Marshal(ledger)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Model(&session).Updates(map[string]any{
			"activity_summary": db.JSONDocument(rawSummary), "activity_review_attempts": db.NullableJSONDocument(rawLedger),
		}).Error).To(Succeed())

		task, err := NewActivityReviewTask(p, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(makeWorker(nil).HandleActivityReviewTask(context.Background(), task)).To(Succeed())
		Expect(storageTransport.Requests()).To(BeEmpty())
		Expect(transport.Requests()).To(BeEmpty())
		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		var result activity.Summary
		Expect(json.Unmarshal(session.ActivitySummary, &result)).To(Succeed())
		Expect(result.ReviewState).To(Equal(finalState))
		persisted, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
		Expect(ok).To(BeTrue())
		Expect(persisted.Windows).To(HaveLen(1))
		Expect(persisted.Windows[0].ReservedAttempts).To(Equal(activity.ReviewMaxWindowAttempts))
	},
		Entry("publishes the last saved result", "completed", "completed"),
		Entry("closes the exhausted last attempt", "pending", "partial"),
	)

	It("resumes only unexhausted pending windows while preserving completed windows and exhausted attempt budgets", func() {
		createChunk := func(start, end float64) db.ChunkAnalysisResult {
			row := liveTestRow(0, start, end)
			row.ID = 0
			row.ProfileID = profile.ID
			row.SessionID = session.SessionID
			row.FilePath = fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_%g.mp4", profile.ID, session.SessionID, start)
			return testhelpers.CreateChunkAnalysisResult(conn, &row)
		}
		c1 := createChunk(0, 10)
		c2 := createChunk(20, 30)
		c3 := createChunk(40, 50)
		rows := []db.ChunkAnalysisResult{c1, c2, c3}
		srcVer := activity.SourceVersion(rows)
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID)

		var obs1 activity.Observations
		Expect(json.Unmarshal(liveTestObservations(2, 4), &obs1)).To(Succeed())
		completedReview := activity.ReviewedChunk{
			ChunkID:      c1.ID,
			State:        "completed",
			Observations: obs1,
		}

		expired := time.Now().UTC().Add(-10 * time.Minute)
		now := time.Now().UTC()
		batches := buildActivityReviewBatches(rows, map[uint]bool{})
		Expect(batches).To(HaveLen(3))

		ledger := activity.ReviewWindowLedger{
			SourceVersion:   srcVer,
			MediaGeneration: 5,
			ReviewVersion:   activity.Version,
			Planned:         true,
			Object:          object,
			RunSeq:          2,
			EnqueueStatus:   activity.ReviewEnqueueDispatched,
			QueuedAt:        &now,
			Windows: []activity.ReviewWindowSlot{
				{
					Key:          formatActivityReviewWindowKey(ActivityReviewPayload{SessionID: session.SessionID, ProfileID: profile.ID, SourceVersion: srcVer, Object: object, Generation: 5}, batches[0], rows),
					ChunkIDs:     []uint{c1.ID},
					Indices:      []int{0},
					WinStart:     batches[0].WinStart,
					WinEnd:       batches[0].WinEnd,
					CoreStart:    batches[0].CoreStart,
					CoreEnd:      batches[0].CoreEnd,
					Valid:        true,
					State:        "completed",
					ChunkReviews: []activity.ReviewedChunk{completedReview},
				},
				{
					Key:            formatActivityReviewWindowKey(ActivityReviewPayload{SessionID: session.SessionID, ProfileID: profile.ID, SourceVersion: srcVer, Object: object, Generation: 5}, batches[1], rows),
					ChunkIDs:       []uint{c2.ID},
					Indices:        []int{1},
					WinStart:       batches[1].WinStart,
					WinEnd:         batches[1].WinEnd,
					CoreStart:      batches[1].CoreStart,
					CoreEnd:        batches[1].CoreEnd,
					Valid:          true,
					State:          "pending",
					LeaseToken:     "crashed-worker",
					LeaseExpiresAt: &expired,
				},
				{
					Key:              formatActivityReviewWindowKey(ActivityReviewPayload{SessionID: session.SessionID, ProfileID: profile.ID, SourceVersion: srcVer, Object: object, Generation: 5}, batches[2], rows),
					ChunkIDs:         []uint{c3.ID},
					Indices:          []int{2},
					WinStart:         batches[2].WinStart,
					WinEnd:           batches[2].WinEnd,
					CoreStart:        batches[2].CoreStart,
					CoreEnd:          batches[2].CoreEnd,
					Valid:            true,
					State:            "pending",
					ReservedAttempts: activity.ReviewMaxWindowAttempts,
				},
			},
		}
		summary := activity.Build(rows, &activity.Summary{
			SourceVersion:   srcVer,
			MediaGeneration: "5",
			ReviewVersion:   activity.Version,
			ReviewState:     "queued",
			Reviews:         []activity.ReviewedChunk{completedReview},
		})
		rawSummary, err := json.Marshal(summary)
		Expect(err).NotTo(HaveOccurred())
		rawLedger, err := json.Marshal(ledger)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Model(&session).Updates(map[string]any{
			"activity_summary":         db.JSONDocument(rawSummary),
			"activity_review_attempts": db.NullableJSONDocument(rawLedger),
		}).Error).To(Succeed())

		testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+object, []byte("video"))
		transport.New(geminiBase).Post("/upload/v1beta/files").Reply(200).Header("X-Goog-Upload-Url", geminiBase+"/upload-resume").JSON(map[string]any{})
		transport.New(geminiBase).Post("/upload-resume").Reply(200).Header("X-Goog-Upload-Status", "final").JSON(map[string]any{"file": map[string]any{"name": "files/resume-test", "uri": geminiBase + "/files/resume-test"}})
		transport.New(geminiBase).Get("/v1beta/files/resume-test").Reply(200).JSON(map[string]any{"name": "files/resume-test", "state": "ACTIVE", "videoMetadata": map[string]any{"videoDuration": "50s"}})

		var generateCalls atomic.Int32
		transport.New(geminiBase).Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
			Reply(200).
			JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": func() string {
				generateCalls.Add(1)
				return "```movement_observations\n" + string(liveTestObservations(22, 24)) + "\n```"
			}()}}}}}})
		transport.New(geminiBase).Delete("/v1beta/files/resume-test").Reply(200).JSON(map[string]any{})

		w := makeWorker(nil)
		payloadBytes, err := json.Marshal(ActivityReviewPayload{
			SessionID:     session.SessionID,
			ProfileID:     profile.ID,
			SourceVersion: srcVer,
			Object:        object,
			Generation:    5,
			RunSeq:        2,
		})
		Expect(err).NotTo(HaveOccurred())

		Expect(w.HandleActivityReviewTask(context.Background(), asynq.NewTask(TypeActivityReview, payloadBytes))).To(Succeed())
		Expect(generateCalls.Load()).To(Equal(int32(1)))
		Expect(transport.Verify()).To(Succeed())
		Expect(storageTransport.Verify()).To(Succeed())

		Expect(conn.First(&session, session.ID).Error).To(Succeed())
		var updatedSummary activity.Summary
		Expect(json.Unmarshal(session.ActivitySummary, &updatedSummary)).To(Succeed())
		Expect(updatedSummary.ReviewState).To(Equal("partial"))
		Expect(updatedSummary.Movements).To(HaveLen(1))
		// c1 (preserved completed review) + c2 (newly reviewed) + c3 (provisional fallback after exhaustion)
		Expect(updatedSummary.Movements[0].Count).To(Equal(3))
		Expect(updatedSummary.Reviews).To(HaveLen(3))
		Expect(updatedSummary.Reviews[0].State).To(Equal("completed"))
		Expect(updatedSummary.Reviews[0].Observations.Events[0].Start).To(Equal(2.0))
		Expect(updatedSummary.Reviews[1].State).To(Equal("completed"))
		Expect(updatedSummary.Reviews[1].Observations.Events[0].Start).To(Equal(22.0))
		Expect(updatedSummary.Reviews[2].State).To(Equal("failed"))

		persisted, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
		Expect(ok).To(BeTrue())
		Expect(persisted.Windows).To(HaveLen(3))
		Expect(persisted.Windows[2].State).To(Equal("failed"))
		Expect(persisted.Windows[2].ReservedAttempts).To(Equal(activity.ReviewMaxWindowAttempts))

		// Exhausted w3 stays exhausted -> manual resume must remain false without resetting budget.
		canResume, _ := activity.EvaluateResume(&updatedSummary, session.ActivityReviewAttempts, false, time.Now().UTC())
		Expect(canResume).To(BeFalse())
	})
})
