package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/workoutprogress"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"gorm.io/gorm"
)

var _ = Describe("HandleVideoAnalysisTask (recording Pass 2 polling)", Ordered, ContinueOnFailure, func() {
	var (
		conn          *gorm.DB
		taskTransport *testhelpers.MockTransport
		transport     *testhelpers.MockTransport
		w             *Worker
		run           db.RecordingMediaRun
		prep          db.AnalysisVideoPreparation
		first         *Task
		fileURI       string
	)
	const sid = "WARMUP-20261221-01JRECORDINGPASS2POLL00000"
	ctx := context.Background()
	media := []byte("prepared recording")
	pending := json.RawMessage(`{"name":"batches/recording-pass2","metadata":{"state":"JOB_STATE_RUNNING"}}`)
	unavailable := json.RawMessage(`{"error":{"code":503,"status":"UNAVAILABLE","message":"transient outage"}}`)

	observation := "Air Squat\n```workout_observations\n" + `{
			"intervals": [{
				"start_secs":0,"end_secs":20,"movement":"Air Squat","activity":"exercise","target_confirmed":true,
				"rep_events":[{"movement":"Air Squat","unit":"reps","start_secs":1,"end_secs":3,"complete":true,"evidence":"clear rep"}],
				"form_observations":[],"rom_observations":[],"pace_observations":[]
			}],
			"unassessed":[]
		}` + "\n```"

	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		transport = testhelpers.NewMockTransport()
		storage, err := testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		taskTransport = testhelpers.NewTaskTransport()
		w = NewWorker(conn, storage, "test-bucket", newTestGeminiClient(transport), newTestTaskClient(taskTransport), zap.NewNop())
		w.GeminiBatchTimeout = 5 * time.Minute
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		taskTransport.Reset()
		transport.Reset()
		w.GeminiBatchEnabled = true

		profile := testhelpers.CreateProfile(conn, &db.Profile{})
		testhelpers.CreateSession(conn, &db.Session{
			SessionID: sid, ProfileID: profile.ID, WorkoutType: WorkoutTypeWarmup,
		})
		prefix := fmt.Sprintf("videos/%d/%s/", profile.ID, sid)
		testhelpers.CreateChunkAnalysisResult(conn, &db.ChunkAnalysisResult{
			SessionID: sid, ProfileID: profile.ID, FilePath: "gs://test-bucket/" + prefix + "chunk_0.mp4",
			Status: "COMPLETED", ExerciseType: "Air Squat",
			ObservedSignals: `{"movement":"Air Squat","activity_state":"exercise"}`,
			StartSecs:       ptr(0.0), EndSecs: ptr(20.0), MediaStartSecs: ptr(0.0), MediaEndSecs: ptr(20.0),
		})
		payload := VideoAnalysisPayload{SessionID: sid, ProfileID: profile.ID, WorkoutType: WorkoutTypeWarmup}
		run = testhelpers.CreateRecordingMediaRun(conn, &db.RecordingMediaRun{
			SessionID: sid, ProfileID: profile.ID, Version: db.RecordingMediaVersion,
			State: recordingCloudAnalysisState, VideoAnalysisCheckAt: ptr(time.Now().Add(time.Minute)), AnalysisDispatched: true, Payload: recordingJSON(payload),
			MergedObject: prefix + "merged.mp4", MergedGeneration: 51, MergedBytes: 1024,
		})
		prep = testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: run.ID, SourceObject: run.MergedObject, SourceGeneration: run.MergedGeneration,
			PresetVersion: RecordingAnalysisPreset, State: "READY",
			OutputObject: prefix + "derived/analysis/1/prepared.mp4", OutputGeneration: 52, OutputBytes: int64(len(media)),
		})
		payload.MediaRunID, payload.AnalysisPreparationID = run.ID, prep.ID
		payload.FilePath, payload.SourceGeneration = "gs://test-bucket/"+prep.OutputObject, prep.OutputGeneration
		payload.MediaDispatchVersion = run.DispatchVersion
		first = makeVideoAnalysisTask(payload)
		testhelpers.MockGCSDownloadWithBody(transport, payload.FilePath, media)
		testhelpers.MockGCSListObjects(transport, "test-bucket", run.MergedObject, []string{run.MergedObject})
		fileURI = mockGeminiFileUpload(transport, "files/recording-pass2", "20s")
	})

	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
		// Reject unexpected requests even if a best-effort cleanup swallowed the error.
		Expect(transport.Requests()).To(HaveLen(len(transport.Expectations)))
	})

	mockBatchCreate := func(status int, body json.RawMessage) {
		transport.New(testGeminiBaseURL).
			Post("/v1beta/models/" + gemini.ModelHelium + ":batchGenerateContent").
			MatchBodyContains(fileURI).
			Reply(status).JSON(body)
	}

	scheduledPoll := func(version int64, attempts int) testhelpers.TaskRequest {
		GinkgoHelper()
		Expect(transport.Verify()).To(Succeed())
		var waiting db.RecordingMediaRun
		Expect(conn.First(&waiting, run.ID).Error).To(Succeed())
		Expect(waiting.State).To(Equal(recordingCloudPollState))
		Expect(waiting.DispatchVersion).To(Equal(version))
		Expect(waiting.AnalysisAttempts).To(Equal(attempts))
		Expect(waiting.LeaseToken).To(BeEmpty())
		Expect(waiting.LeaseExpiresAt).To(BeNil())
		Expect(waiting.NextAttemptAt).To(HaveValue(BeTemporally(">", time.Now())))
		var saved db.AnalysisVideoPreparation
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		Expect(string(saved.Pass2Batch)).To(ContainSubstring("batches/recording-pass2"))
		var terminal int64
		Expect(conn.Model(&db.AnalysisResult{}).Where("session_id = ? AND status IN ?", sid,
			[]string{"COMPLETED", "FAILED"}).Count(&terminal).Error).To(Succeed())
		Expect(terminal).To(BeZero())

		id := recordingAnalysisTaskID(run.ID, prep.ID, version)
		tasks := testhelpers.CloudTaskRequests(taskTransport)
		Expect(tasks).NotTo(BeEmpty())
		info := tasks[len(tasks)-1]
		Expect(info.Name).To(HaveSuffix("/tasks/" + sanitizeCloudTaskID(id)))
		Expect(info.Type).To(Equal(TypeRecordingPass2Poll))
		Expect(info.TimeoutSeconds).To(Equal(int64(180)))
		Expect(info.ScheduleTime).To(BeTemporally("~", *waiting.NextAttemptAt, time.Second))
		return info
	}

	takePoll := func(info testhelpers.TaskRequest) *Task {
		GinkgoHelper()
		Expect(conn.Model(&run).Update("next_attempt_at", time.Now().Add(-time.Minute)).Error).To(Succeed())
		return NewTask(info.Type, info.Payload)
	}

	takePending := func(kind, state string, timeout time.Duration) *Task {
		GinkgoHelper()
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(len(transport.Expectations)))
		var current db.RecordingMediaRun
		Expect(conn.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal(state))
		Expect(current.LeaseToken).To(BeEmpty())
		Expect(current.LeaseExpiresAt).To(BeNil())
		tasks := testhelpers.CloudTaskRequests(taskTransport)
		Expect(tasks).NotTo(BeEmpty())
		info := tasks[len(tasks)-1]
		Expect(info.Type).To(Equal(kind))
		Expect(info.TimeoutSeconds).To(Equal(int64(timeout.Seconds())))
		return NewTask(info.Type, info.Payload)
	}

	expireBatch := func() {
		GinkgoHelper()
		var saved db.AnalysisVideoPreparation
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		var plan pass2BatchState
		Expect(json.Unmarshal(saved.Pass2Batch, &plan)).To(Succeed())
		Expect(plan.Jobs).To(HaveLen(1))
		plan.Jobs[0].Deadline = time.Now().Add(-time.Minute)
		Expect(conn.Model(&saved).Update("pass2_batch", recordingJSON(plan)).Error).To(Succeed())
	}

	mockBatchResult := func() {
		transport.New(testGeminiBaseURL).Get("/v1beta/batches/recording-pass2").
			Reply(http.StatusOK).JSON(json.RawMessage(fmt.Sprintf(`{
				"name":"batches/recording-pass2",
				"metadata":{
					"state":"JOB_STATE_SUCCEEDED",
					"output":{"inlinedResponses":{"inlinedResponses":[{"response":{
						"candidates":[{"content":{"parts":[{"text":%q}]}}],
						"usageMetadata":{"promptTokenCount":500,"candidatesTokenCount":100,"totalTokenCount":600}
					}}]}}
				}
			}`, observation)))
	}
	deliverSegment := func() *Task {
		GinkgoHelper()
		task := takePending(TypeRecordingPass2Segment, recordingCloudSegmentsState, 10*time.Minute)
		mockGeminiGenerateContent(transport, gemini.ModelHelium, observation).MatchBodyContains(fileURI)
		Expect(w.handleCloudRecordingAnalysis(ctx, task)).To(Succeed())
		return task
	}
	mockFinalize := func() {
		GinkgoHelper()
		mockGeminiGenerateContent(transport, gemini.ModelHelium, `{
			"overall":85,"form":85,"intensity":80,"consistency":85,
			"movements":{"Air Squat":{"form":85,"intensity":80}},"summary":"batch final summary"
		}`).MatchBodyContains("workout_progress")
	}
	deliverFinalize := func() *Task {
		GinkgoHelper()
		task := takePending(TypeRecordingFinalize, recordingCloudFinalizeState, 15*time.Minute)
		mockFinalize()
		Expect(w.handleCloudRecordingAnalysis(ctx, task)).To(Succeed())
		return task
	}

	Context("Cloud Tasks recording analysis, video:pass2_poll, video:pass2_segment and video:finalize", func() {
		const analysisPath = "projects/test/locations/as/queues/video-analysis"
		const queuePath = "projects/test/locations/as/queues/pass2-poll"
		const segmentPath = "projects/test/locations/as/queues/pass2-segment"
		const finalizePath = "projects/test/locations/as/queues/video-finalize"
		var requests []*cloudtasks.Task
		var responseCode int

		route := func(types ...string) {
			service := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
				Expect(r.Method).To(Equal(http.MethodPost))
				Expect(r.URL.Path).To(BeElementOf(
					"/v2/"+analysisPath+"/tasks", "/v2/"+queuePath+"/tasks",
					"/v2/"+segmentPath+"/tasks", "/v2/"+finalizePath+"/tasks",
				))
				var create cloudtasks.CreateTaskRequest
				Expect(json.NewDecoder(r.Body).Decode(&create)).To(Succeed())
				requests = append(requests, create.Task)
				rw.WriteHeader(responseCode)
				_, _ = rw.Write([]byte("{}"))
			})
			w.QueueClient = NewCloudTasksClient(service, CloudTasksConfig{
				QueuePaths: map[string]string{
					TypeVideoAnalysis:         analysisPath,
					TypeRecordingPass2Poll:    queuePath,
					TypeRecordingPass2Segment: segmentPath,
					TypeRecordingFinalize:     finalizePath,
				},
				EnabledTypes: types,
				TargetURL:    "https://worker.run.app/tasks", ServiceAccount: "worker@example.com",
			})
		}

		BeforeEach(func() {
			original := w.QueueClient
			requests = nil
			responseCode = http.StatusOK
			route(TypeRecordingPass2Poll)
			DeferCleanup(func() { w.QueueClient = original })
		})

		delivery := func(index int) []byte {
			GinkgoHelper()
			Expect(requests).To(HaveLen(index + 1))
			task := requests[index]
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			Expect(current.State).To(Equal(recordingCloudPollState))
			Expect(current.AnalysisAttempts).To(Equal(1))
			Expect(current.LeaseToken).To(BeEmpty())
			Expect(current.NextAttemptAt).NotTo(BeNil())
			Expect(current.Pass2PollCheckAt).To(HaveValue(BeTemporally(">", *current.NextAttemptAt)))
			id := recordingAnalysisTaskID(run.ID, prep.ID, current.DispatchVersion)
			Expect(task.Name).To(Equal(queuePath + "/tasks/" + sanitizeCloudTaskID(id)))
			Expect(task.DispatchDeadline).To(Equal("180s"))
			Expect(task.ScheduleTime).To(Equal(current.NextAttemptAt.UTC().Format(time.RFC3339Nano)))
			body, err := base64.StdEncoding.DecodeString(task.HttpRequest.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(conn.Model(&run).Update("next_attempt_at", time.Now().Add(-time.Minute)).Error).To(Succeed())
			return body
		}

		postWithContext := func(requestCtx context.Context, body []byte) {
			GinkgoHelper()
			req := httptest.NewRequestWithContext(requestCtx, http.MethodPost, "/tasks", bytes.NewReader(body))
			req.Header.Set(cloudTasksRetryHeader, "4")
			rec := httptest.NewRecorder()
			w.NewHTTPTaskHandler().ServeHTTP(rec, req)
			Expect(rec.Code).To(Equal(http.StatusOK))
		}

		post := func(body []byte) {
			GinkgoHelper()
			postWithContext(ctx, body)
		}
		deliverFirstSegment := func() {
			GinkgoHelper()
			Expect(requests).To(HaveLen(1))
			body, err := base64.StdEncoding.DecodeString(requests[0].HttpRequest.Body)
			Expect(err).NotTo(HaveOccurred())
			mockGeminiGenerateContent(transport, gemini.ModelHelium, observation).MatchBodyContains(fileURI)
			post(body)
			post(body)
		}

		finalizeDelivery := func(index int) []byte {
			GinkgoHelper()
			Expect(requests).To(HaveLen(index + 1))
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			Expect(current.State).To(Equal(recordingCloudFinalizeState))
			Expect(current.LeaseToken).To(BeEmpty())
			Expect(current.NextAttemptAt).To(BeNil())
			Expect(current.Pass2PollCheckAt).To(BeNil())
			Expect(current.FinalizeCheckAt).NotTo(BeNil())
			Expect(current.FinalizeExecutionBackend).To(BeEmpty())
			task := requests[index]
			id := recordingAnalysisTaskID(run.ID, prep.ID, current.DispatchVersion)
			Expect(task.Name).To(Equal(finalizePath + "/tasks/" + sanitizeCloudTaskID(id)))
			Expect(task.DispatchDeadline).To(Equal("900s"))
			Expect(task.ScheduleTime).To(BeEmpty())
			body, err := base64.StdEncoding.DecodeString(task.HttpRequest.Body)
			Expect(err).NotTo(HaveOccurred())
			return body
		}

		analysisDelivery := func(index int, state string) []byte {
			GinkgoHelper()
			Expect(requests).To(HaveLen(index + 1))
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			Expect(current.State).To(Equal(state))
			Expect(current.AnalysisDispatched).To(BeTrue())
			Expect(current.VideoAnalysisCheckAt).NotTo(BeNil())
			Expect(current.LeaseToken).To(BeEmpty())
			task := requests[index]
			id := recordingAnalysisTaskID(run.ID, prep.ID, current.DispatchVersion)
			Expect(task.Name).To(Equal(analysisPath + "/tasks/" + sanitizeCloudTaskID(id)))
			Expect(task.DispatchDeadline).To(Equal("1200s"))
			body, err := base64.StdEncoding.DecodeString(task.HttpRequest.Body)
			Expect(err).NotTo(HaveOccurred())
			var envelope CloudTasksTaskEnvelope
			Expect(json.Unmarshal(body, &envelope)).To(Succeed())
			Expect(envelope.Type).To(Equal(TypeVideoAnalysis))
			return body
		}

		startAnalysis := func() []byte {
			GinkgoHelper()
			uri := fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_0.mp4", run.ProfileID, sid)
			chunk := testhelpers.CreateRecordingChunk(conn, &db.RecordingChunk{
				RunID: run.ID, ProfileID: run.ProfileID, SessionID: sid, SourceURI: uri, AIDispatched: true,
			})
			Expect(conn.Model(&run).Updates(map[string]any{
				"state": "READY_FOR_ANALYSIS", "video_analysis_check_at": nil,
				"analysis_dispatched": false, "activity_dispatched": true,
				"manifest":  recordingJSON([]db.RecordingMediaManifestEntry{{ChunkID: chunk.ID, SourceGeneration: chunk.SourceGeneration}}),
				"intervals": recordingJSON([]concatMediaInterval{{FilePath: uri, End: 20}}),
			}).Error).To(Succeed())
			var ready db.RecordingMediaRun
			Expect(conn.First(&ready, run.ID).Error).To(Succeed())
			// Two coordinators can observe the same undispatched run.
			for range 2 {
				Expect(w.coordinateRecordingAnalysis(ctx, ready)).To(Succeed())
			}
			return analysisDelivery(0, recordingCloudAnalysisState)
		}

		It("runs initial analysis once after DB admission retries, then polls and finalizes over HTTP", func() {
			route(TypeVideoAnalysis, TypeRecordingPass2Poll, TypeRecordingFinalize)
			body := startAnalysis()
			var waiting db.RecordingMediaRun
			Expect(conn.First(&waiting, run.ID).Error).To(Succeed())
			Expect(waiting.VideoAnalysisExecutionBackend).To(BeEmpty())
			Expect(waiting.AnalysisAttempts).To(BeZero())
			mockBatchCreate(http.StatusOK, pending)
			post(body)
			post(body)
			poll := delivery(1)
			mockBatchResult()
			post(poll)
			finalize := finalizeDelivery(2)
			mockFinalize()
			post(finalize)
			var completed db.RecordingMediaRun
			Expect(conn.First(&completed, run.ID).Error).To(Succeed())
			Expect(completed.State).To(Equal("COMPLETED"))
			Expect(completed.VideoAnalysisExecutionBackend).To(Equal("cloud_tasks"))
			Expect(completed.VideoAnalysisCheckAt).To(BeNil())
			Expect(completed.Pass2PollExecutionBackend).To(Equal("cloud_tasks"))
			Expect(completed.FinalizeExecutionBackend).To(Equal("cloud_tasks"))
			Expect(completed.AnalysisAttempts).To(Equal(1))
		})

		DescribeTable("pins deferred video:analysis submissions and drains a historical poll preference on Cloud Tasks", func(state string) {
			route(TypeVideoAnalysis, TypeRecordingPass2Poll)
			body := startAnalysis()
			short, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			postWithContext(short, body)
			submit := analysisDelivery(1, recordingCloudSubmitCloudPollState)
			if state != recordingCloudSubmitCloudPollState {
				Expect(conn.Model(&run).Update("state", state).Error).To(Succeed())
			}
			route()
			mockBatchCreate(http.StatusOK, pending)
			post(submit)
			post(submit)
			delivery(2)
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			Expect(current.VideoAnalysisExecutionBackend).To(Equal("cloud_tasks"))
			Expect(current.VideoAnalysisCheckAt).To(BeNil())
			Expect(current.AnalysisAttempts).To(Equal(1))
		},
			Entry("current delivery", recordingCloudSubmitCloudPollState),
			Entry("legacy cloud submission", recordingCloudSubmitRedisPollState),
		)

		It("keeps later waves on Cloud Tasks after a poll without repeating an uncertain submission", func() {
			route(TypeVideoAnalysis, TypeRecordingPass2Poll)
			body := startAnalysis()
			mockBatchCreate(http.StatusOK, pending)
			post(body)
			poll := delivery(1)
			// Replace the first wave with an unpaid job left for the next submission.
			var saved db.AnalysisVideoPreparation
			Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
			plan, err := loadRecordingPass2(saved)
			Expect(err).NotTo(HaveOccurred())
			plan.Jobs[0].Name = ""
			plan.Jobs[0].Deadline = time.Time{}
			Expect(conn.Model(&saved).Update("pass2_batch", recordingJSON(plan)).Error).To(Succeed())
			route()
			post(poll)
			submit := analysisDelivery(2, recordingCloudSubmitCloudPollState)
			mockBatchCreate(http.StatusServiceUnavailable, unavailable)
			post(submit)
			post(submit)
			var failed db.RecordingMediaRun
			Expect(conn.First(&failed, run.ID).Error).To(Succeed())
			Expect(failed.State).To(Equal("FAILED"))
			Expect(failed.FailedStage).To(Equal("analysis"))
			Expect(failed.AnalysisAttempts).To(Equal(1))
			Expect(failed.VideoAnalysisCheckAt).To(BeNil())
			Expect(requests).To(HaveLen(3))
		})

		It("requires manual retry after a rejected initial dispatch", func() {
			transport.Reset()
			route(TypeVideoAnalysis)
			responseCode = http.StatusForbidden
			Expect(conn.Model(&run).Updates(map[string]any{"state": "READY_FOR_ANALYSIS", "analysis_dispatched": false, "video_analysis_check_at": nil}).Error).To(Succeed())
			var p VideoAnalysisPayload
			Expect(json.Unmarshal(first.Payload, &p)).To(Succeed())
			Expect(w.dispatchInitialRecordingAnalysis(ctx, p, run, prep)).To(Succeed())
			var failed db.RecordingMediaRun
			Expect(conn.First(&failed, run.ID).Error).To(Succeed())
			Expect(failed.State).To(Equal("FAILED"))
			Expect(failed.FailedStage).To(Equal("analysis"))
			Expect(failed.AnalysisAttempts).To(BeZero())
			Expect(failed.VideoAnalysisExecutionBackend).To(BeEmpty())
			Expect(failed.VideoAnalysisCheckAt).To(BeNil())
			Expect(requests).To(HaveLen(1))
		})

		It("recovers an unreserved initial handoff on its original queue after rollback", func() {
			route(TypeVideoAnalysis)
			startAnalysis()
			Expect(conn.Model(&run).Update("video_analysis_check_at", nil).Error).To(Succeed())
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			route()
			for range 2 {
				Expect(w.recoverRecordingVideoAnalysis(ctx, current)).To(Succeed())
			}
			body := analysisDelivery(1, recordingCloudAnalysisState)
			Expect(requests[0].Name).To(Equal(requests[1].Name))
			mockBatchCreate(http.StatusOK, pending)
			post(body)
			delivery(2)
		})

		DescribeTable("runs a pinned cloud segment and finalizes exactly once", func(batchEnabled bool, pollBackend string) {
			w.GeminiBatchEnabled = batchEnabled
			route(TypeVideoAnalysis, TypeRecordingPass2Poll, TypeRecordingPass2Segment, TypeRecordingFinalize)
			initial := startAnalysis()
			if batchEnabled {
				mockBatchCreate(http.StatusOK, pending)
			}
			post(initial)
			segmentIndex := 1
			if batchEnabled {
				transport.New(testGeminiBaseURL).Get("/v1beta/batches/recording-pass2").
					Reply(http.StatusOK).BodyString(`{"name":"batches/recording-pass2","metadata":{"state":"JOB_STATE_FAILED"}}`)
				poll := delivery(1)
				post(poll)
				post(poll)
				segmentIndex++
			}

			var waiting db.RecordingMediaRun
			Expect(conn.First(&waiting, run.ID).Error).To(Succeed())
			Expect(waiting.State).To(Equal(recordingCloudSegmentsState))
			Expect(waiting.Pass2SegmentExecutionBackend).To(BeEmpty())
			Expect(waiting.LeaseToken).To(BeEmpty())
			Expect(requests).To(HaveLen(segmentIndex + 1))
			task := requests[segmentIndex]
			id := segmentTaskID(recordingAnalysisTaskID(run.ID, prep.ID, waiting.DispatchVersion), 0)
			Expect(task.Name).To(Equal(segmentPath + "/tasks/" + sanitizeCloudTaskID(id)))
			Expect(task.DispatchDeadline).To(Equal("600s"))
			body, err := base64.StdEncoding.DecodeString(task.HttpRequest.Body)
			Expect(err).NotTo(HaveOccurred())
			var envelope CloudTasksTaskEnvelope
			Expect(json.Unmarshal(body, &envelope)).To(Succeed())
			Expect(envelope.Type).To(Equal(TypeRecordingPass2Segment))
			Expect(envelope.MaxRetry).To(BeZero())

			// Producer changes leave an existing window on its reserved queue.
			route(TypeRecordingFinalize)
			mockGeminiGenerateContent(transport, gemini.ModelHelium, observation).MatchBodyContains(fileURI)
			post(body)
			post(body)
			finalize := finalizeDelivery(segmentIndex + 1)
			var saved db.AnalysisVideoPreparation
			Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
			texts, err := pass2CheckpointTexts(saved.Pass2Checkpoint)
			Expect(err).NotTo(HaveOccurred())
			Expect(texts).To(ContainElement(observation))

			mockFinalize()
			post(finalize)
			post(finalize)
			Expect(requests).To(HaveLen(segmentIndex + 2))
			var completed db.RecordingMediaRun
			Expect(conn.First(&completed, run.ID).Error).To(Succeed())
			Expect(completed.State).To(Equal("COMPLETED"))
			Expect(completed.AnalysisAttempts).To(Equal(1))
			Expect(completed.Pass2PollExecutionBackend).To(Equal(pollBackend))
			Expect(completed.Pass2SegmentExecutionBackend).To(Equal("cloud_tasks"))
			Expect(completed.FinalizeExecutionBackend).To(Equal("cloud_tasks"))
		},
			Entry("after a terminal batch failure", true, "cloud_tasks"),
			Entry("when batching is disabled", false, ""),
		)

		It("pins the cloud finalizer across rollback and ignores duplicate HTTP deliveries", func() {
			route(TypeRecordingPass2Poll, TypeRecordingFinalize)
			mockBatchCreate(http.StatusOK, pending)
			Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
			mockBatchResult()
			poll := delivery(0)
			post(poll)
			post(poll)
			body := finalizeDelivery(1)
			var envelope CloudTasksTaskEnvelope
			Expect(json.Unmarshal(body, &envelope)).To(Succeed())
			Expect(envelope.Type).To(Equal(TypeRecordingFinalize))
			route()
			mockFinalize()
			post(body)
			post(body)
			var completed db.RecordingMediaRun
			Expect(conn.First(&completed, run.ID).Error).To(Succeed())
			Expect(completed.State).To(Equal("COMPLETED"))
			Expect(completed.Pass2PollExecutionBackend).To(Equal("cloud_tasks"))
			Expect(completed.FinalizeExecutionBackend).To(Equal("cloud_tasks"))
			Expect(completed.FinalizeCheckAt).To(BeNil())
			Expect(completed.LeaseToken).To(BeEmpty())
			Expect(completed.AnalysisAttempts).To(Equal(1))
		})

		It("stops redelivery after a lost paid claim even before the recovery tick", func() {
			w.GeminiBatchEnabled = false
			route(TypeRecordingFinalize)
			Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
			deliverFirstSegment()
			body := finalizeDelivery(1)
			Expect(conn.Model(&run).Updates(map[string]any{
				"lease_token": "previous-finalizer", "lease_expires_at": time.Now().Add(-time.Second),
				"finalize_execution_backend": "cloud_tasks",
			}).Error).To(Succeed())
			post(body)
			post(body)
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			Expect(current.State).To(Equal("FAILED"))
			Expect(current.FailedStage).To(Equal("analysis"))
			Expect(current.LeaseToken).To(BeEmpty())
			Expect(current.FinalizeCheckAt).To(BeNil())
			Expect(requests).To(HaveLen(2))
		})

		It("recovers an unreserved cloud finalizer once after the last synchronous segment", func() {
			w.GeminiBatchEnabled = false
			route(TypeRecordingFinalize)
			Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
			deliverFirstSegment()
			finalizeDelivery(1)
			// Simulate a crash after handoff, before reserving the named task.
			Expect(conn.Model(&run).Update("finalize_check_at", nil).Error).To(Succeed())
			var waiting db.RecordingMediaRun
			Expect(conn.First(&waiting, run.ID).Error).To(Succeed())
			route()
			for range 2 {
				Expect(w.recoverRecordingVideoAnalysis(ctx, waiting)).To(Succeed())
			}
			body := finalizeDelivery(2)
			Expect(requests[2].Name).To(Equal(requests[1].Name))
			mockFinalize()
			post(body)
			var completed db.RecordingMediaRun
			Expect(conn.First(&completed, run.ID).Error).To(Succeed())
			Expect(completed.State).To(Equal("COMPLETED"))
			Expect(completed.Pass2PollExecutionBackend).To(BeEmpty())
			Expect(completed.FinalizeExecutionBackend).To(Equal("cloud_tasks"))
		})

		It("retains checkpoints for manual retry when the cloud finalizer is rejected", func() {
			route(TypeRecordingFinalize)
			mockBatchCreate(http.StatusOK, pending)
			Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
			poll := delivery(0)
			mockBatchResult()
			responseCode = http.StatusForbidden
			post(poll)
			Expect(requests).To(HaveLen(2))
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			Expect(current.State).To(Equal("FAILED"))
			Expect(current.FailedStage).To(Equal("analysis"))
			Expect(current.Pass2PollExecutionBackend).To(Equal("cloud_tasks"))
			Expect(current.FinalizeExecutionBackend).To(BeEmpty())
			Expect(current.FinalizeCheckAt).To(BeNil())
			var saved db.AnalysisVideoPreparation
			Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
			texts, err := pass2CheckpointTexts(saved.Pass2Checkpoint)
			Expect(err).NotTo(HaveOccurred())
			Expect(texts).To(ContainElement(observation))
		})

		It("keeps delayed polls on HTTP after rollback and finalizes once", func() {
			mockBatchCreate(http.StatusOK, pending)
			Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
			body := delivery(0)
			var envelope CloudTasksTaskEnvelope
			Expect(json.Unmarshal(body, &envelope)).To(Succeed())
			Expect(envelope.Type).To(Equal(TypeRecordingPass2Poll))
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			Expect(current.Pass2PollExecutionBackend).To(BeEmpty())
			route()
			transport.New(testGeminiBaseURL).Get("/v1beta/batches/recording-pass2").Reply(http.StatusOK).JSON(pending)
			post(body)
			post(body)
			next := delivery(1)
			mockBatchResult()
			post(next)
			post(next)
			finalize := finalizeDelivery(2)
			mockFinalize()
			post(finalize)
			post(finalize)
			Expect(requests).To(HaveLen(3))
			var completed db.RecordingMediaRun
			Expect(conn.First(&completed, run.ID).Error).To(Succeed())
			Expect(completed.State).To(Equal("COMPLETED"))
			Expect(completed.Pass2PollExecutionBackend).To(Equal("cloud_tasks"))
			Expect(completed.Pass2PollCheckAt).To(BeNil())
			Expect(completed.FinalizeExecutionBackend).To(Equal("cloud_tasks"))
			Expect(completed.AnalysisAttempts).To(Equal(1))
		})

		It("keeps a current poll pending when the HTTP request arrives early", func() {
			mockBatchCreate(http.StatusOK, pending)
			Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
			Expect(requests).To(HaveLen(1))
			body, err := base64.StdEncoding.DecodeString(requests[0].HttpRequest.Body)
			Expect(err).NotTo(HaveOccurred())
			rec := httptest.NewRecorder()
			w.NewHTTPTaskHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
			Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
			Expect(rec.Header().Get("Retry-After")).To(Equal("10"))
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			Expect(current.State).To(Equal(recordingCloudPollState))
			Expect(current.LeaseToken).To(BeEmpty())
			Expect(current.Pass2PollExecutionBackend).To(BeEmpty())
			Expect(current.NextAttemptAt).NotTo(BeNil())
		})

		It("stops for manual recovery on rejected delivery", func() {
			responseCode = http.StatusForbidden
			mockBatchCreate(http.StatusOK, pending)
			Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
			Expect(requests).To(HaveLen(1))
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			Expect(current.State).To(Equal("FAILED"))
			Expect(current.Pass2PollExecutionBackend).To(BeEmpty())
			Expect(current.FailedStage).To(Equal("analysis"))
		})

		It("reserves a lost poll once and preserves its backend across a deferred submission", func() {
			short, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			Expect(w.handleCloudRecordingAnalysis(short, first)).To(Succeed())
			submit := analysisDelivery(0, recordingCloudSubmitCloudPollState)
			route()
			mockBatchCreate(http.StatusOK, pending)
			post(submit)
			Expect(requests).To(HaveLen(2))
			// Simulate a crash between committing the handoff and reserving the delivery.
			Expect(conn.Model(&run).Update("pass2_poll_check_at", nil).Error).To(Succeed())
			var current db.RecordingMediaRun
			Expect(conn.First(&current, run.ID).Error).To(Succeed())
			for range 2 {
				Expect(w.recoverRecordingVideoAnalysis(ctx, current)).To(Succeed())
			}
			Expect(requests).To(HaveLen(3))
			Expect(requests[2].Name).To(Equal(requests[1].Name))
			Expect(requests[2].ScheduleTime).To(Equal(requests[1].ScheduleTime))
		})
	})

	It("defers a near-timeout submission and keeps the poll delivery free of paid creates", func() {
		short, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		Expect(w.handleCloudRecordingAnalysis(short, first)).To(Succeed())
		submit := takePending(TypeVideoAnalysis, recordingCloudSubmitCloudPollState, 20*time.Minute)
		var saved db.AnalysisVideoPreparation
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		plan, err := loadRecordingPass2(saved)
		Expect(err).NotTo(HaveOccurred())
		Expect(plan.Jobs).To(HaveLen(1))
		Expect(plan.Jobs[0].Deadline).To(BeZero())
		mockBatchCreate(http.StatusOK, pending)
		bounded, stop := context.WithTimeout(ctx, 3*time.Minute)
		defer stop()
		Expect(w.handleCloudRecordingAnalysis(bounded, submit)).To(Succeed())
		scheduledPoll(run.DispatchVersion+2, 1)
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		plan, err = loadRecordingPass2(saved)
		Expect(err).NotTo(HaveOccurred())
		Expect(plan.Jobs[0].Deadline).To(BeTemporally(">", time.Now().Add(4*time.Minute)))
	})

	It("hands off unsubmitted windows after draining a pre-split poll", func() {
		mockBatchCreate(http.StatusOK, pending)
		Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
		poll := takePoll(scheduledPoll(run.DispatchVersion+1, 1))
		var saved db.AnalysisVideoPreparation
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		plan, err := loadRecordingPass2(saved)
		Expect(err).NotTo(HaveOccurred())
		// A pre-split worker stopped before it could submit the first batch.
		plan.Jobs[0].Name = ""
		plan.Jobs[0].Deadline = time.Time{}
		Expect(conn.Model(&saved).Update("pass2_batch", recordingJSON(plan)).Error).To(Succeed())
		Expect(w.handleCloudRecordingAnalysis(ctx, poll)).To(Succeed())
		takePending(TypeVideoAnalysis, recordingCloudSubmitCloudPollState, 20*time.Minute)
	})

	It("releases the lease between scheduled polls and publishes the original recording exactly once", func() {
		mockBatchCreate(http.StatusOK, pending)
		Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
		poll := takePoll(scheduledPoll(run.DispatchVersion+1, 1))
		// Neither a stale delivery nor an initial analysis task with the current
		// dispatch version may consume the saved poll.
		Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
		Expect(w.handleCloudRecordingAnalysis(ctx, NewTask(TypeVideoAnalysis, poll.Payload))).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(len(transport.Expectations)))
		w.GeminiBatchEnabled = false // Drain already-submitted work after configuration changes.
		transport.New(testGeminiBaseURL).Get("/v1beta/batches/recording-pass2").
			Reply(http.StatusOK).JSON(pending)
		Expect(w.handleCloudRecordingAnalysis(ctx, poll)).To(Succeed())
		last := takePoll(scheduledPoll(run.DispatchVersion+2, 1))
		// A late delivery can still collect a successful result at the deadline.
		expireBatch()

		mockBatchResult()
		Expect(w.handleCloudRecordingAnalysis(ctx, last)).To(Succeed())
		Expect(w.handleCloudRecordingAnalysis(ctx, last)).To(Succeed())
		finalize := deliverFinalize()
		Expect(w.handleCloudRecordingAnalysis(ctx, finalize)).To(Succeed())

		var completed db.RecordingMediaRun
		Expect(conn.First(&completed, run.ID).Error).To(Succeed())
		Expect(completed.State).To(Equal("COMPLETED"))
		Expect(completed.AnalysisAttempts).To(Equal(1))
		Expect(completed.NextAttemptAt).To(BeNil())
		Expect(completed.LeaseToken).To(BeEmpty())
		var published db.AnalysisVideoPreparation
		Expect(conn.First(&published, prep.ID).Error).To(Succeed())
		Expect(published.Pass2Batch).To(BeEmpty())
		Expect([]byte(published.Pass2Checkpoint)).To(MatchJSON("{}"))
		var result db.AnalysisResult
		Expect(conn.Where("session_id = ?", sid).First(&result).Error).To(Succeed())
		Expect(result.Status).To(Equal("COMPLETED"))
		Expect(result.GeminiFileURI).To(Equal(fileURI))
		progress, err := workoutprogress.Decode(result.WorkoutProgress)
		Expect(err).NotTo(HaveOccurred())
		Expect(progress.MediaSourceID).To(Equal(fmt.Sprintf("media-sha256:%x", sha256.Sum256(media))))
		Expect(progress.Intervals).To(HaveLen(1))
		Expect(progress.Intervals[0].RepEvents).To(HaveLen(1))
		var usages int64
		Expect(conn.Model(&db.TokenUsage{}).Where("session_id = ? AND task_type = ?", sid, "video:segment:batch").
			Count(&usages).Error).To(Succeed())
		Expect(usages).To(Equal(int64(1)))
	})

	It("at the attempt limit reschedules the same job after a transient GET error", func() {
		Expect(conn.Model(&run).Update("analysis_attempts", recordingMediaMaxAttempts-1).Error).To(Succeed())
		mockBatchCreate(http.StatusOK, pending)
		Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
		version := run.DispatchVersion + 1
		poll := takePoll(scheduledPoll(version, recordingMediaMaxAttempts))
		transport.New(testGeminiBaseURL).Get("/v1beta/batches/recording-pass2").
			Reply(http.StatusServiceUnavailable).JSON(unavailable)
		Expect(w.handleCloudRecordingAnalysis(ctx, poll)).To(Succeed())
		scheduledPoll(version+1, recordingMediaMaxAttempts)
	})

	It("collects a late success after cancellation failed without submitting the windows again", func() {
		mockBatchCreate(http.StatusOK, pending)
		Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
		poll := takePoll(scheduledPoll(run.DispatchVersion+1, 1))
		expireBatch()
		transport.New(testGeminiBaseURL).Get("/v1beta/batches/recording-pass2").
			Reply(http.StatusOK).JSON(pending)
		transport.New(testGeminiBaseURL).Post("/v1beta/batches/recording-pass2:cancel").
			Reply(http.StatusServiceUnavailable).JSON(unavailable)
		Expect(w.handleCloudRecordingAnalysis(ctx, poll)).To(Succeed())
		last := takePoll(scheduledPoll(run.DispatchVersion+2, 1))
		mockBatchResult()
		Expect(w.handleCloudRecordingAnalysis(ctx, last)).To(Succeed())
		deliverFinalize()
		var completed db.RecordingMediaRun
		Expect(conn.First(&completed, run.ID).Error).To(Succeed())
		Expect(completed.State).To(Equal("COMPLETED"))
		var published db.AnalysisVideoPreparation
		Expect(conn.First(&published, prep.ID).Error).To(Succeed())
		Expect(published.Pass2Cleanup).To(BeNil())
		Expect(published.Pass2Batch).To(BeNil())
	})

	It("waits for terminal cancellation before starting synchronous analysis", func() {
		mockBatchCreate(http.StatusOK, pending)
		Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
		expireBatch()
		for i := int64(1); i <= 2; i++ {
			poll := takePoll(scheduledPoll(run.DispatchVersion+i, 1))
			transport.New(testGeminiBaseURL).Get("/v1beta/batches/recording-pass2").
				Reply(http.StatusOK).JSON(pending)
			if i == 1 {
				transport.New(testGeminiBaseURL).Post("/v1beta/batches/recording-pass2:cancel").
					Reply(http.StatusOK).BodyString("{}")
			}
			Expect(w.handleCloudRecordingAnalysis(ctx, poll)).To(Succeed())
		}
		last := takePoll(scheduledPoll(run.DispatchVersion+3, 1))
		transport.New(testGeminiBaseURL).Get("/v1beta/batches/recording-pass2").
			Reply(http.StatusOK).BodyString(`{"name":"batches/recording-pass2","metadata":{"state":"JOB_STATE_CANCELLED"}}`)
		Expect(w.handleCloudRecordingAnalysis(ctx, last)).To(Succeed())
		deliverSegment()
		deliverFinalize()
		var completed db.RecordingMediaRun
		Expect(conn.First(&completed, run.ID).Error).To(Succeed())
		Expect(completed.State).To(Equal("COMPLETED"))
	})

	It("stops for manual retry and retains the cleanup identity after repeated cancellation errors", func() {
		mockBatchCreate(http.StatusOK, pending)
		Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
		expireBatch()
		for i := 1; i <= maxPass2CancelChecks+1; i++ {
			poll := takePoll(scheduledPoll(run.DispatchVersion+int64(i), 1))
			transport.New(testGeminiBaseURL).Get("/v1beta/batches/recording-pass2").
				Reply(http.StatusOK).JSON(pending)
			if i > maxPass2CancelChecks {
				Expect(w.handleCloudRecordingAnalysis(ctx, poll)).To(MatchError(ErrSkipRetry))
				break
			}
			transport.New(testGeminiBaseURL).Post("/v1beta/batches/recording-pass2:cancel").
				Reply(http.StatusServiceUnavailable).JSON(unavailable)
			Expect(w.handleCloudRecordingAnalysis(ctx, poll)).To(Succeed())
		}
		var failed db.RecordingMediaRun
		Expect(conn.First(&failed, run.ID).Error).To(Succeed())
		Expect(failed.State).To(Equal("FAILED"))
		Expect(failed.FailedStage).To(Equal("analysis"))
		var stopped db.AnalysisVideoPreparation
		Expect(conn.First(&stopped, prep.ID).Error).To(Succeed())
		Expect(stopped.Pass2Batch).To(BeNil())
		Expect(string(stopped.Pass2Cleanup)).To(ContainSubstring("batches/recording-pass2"))

		// The remote job won the cancellation race after the run had failed.
		mockBatchResult()
		mockGeminiFileDelete(transport, "files/recording-pass2")
		w.cleanupStoppedPass2Batches(ctx)
		var cleaned db.AnalysisVideoPreparation
		Expect(conn.First(&cleaned, prep.ID).Error).To(Succeed())
		Expect(cleaned.Pass2Cleanup).To(BeNil())
		texts, err := pass2CheckpointTexts(cleaned.Pass2Checkpoint)
		Expect(err).NotTo(HaveOccurred())
		Expect(texts).To(ContainElement(observation))
		var usages int64
		Expect(conn.Model(&db.TokenUsage{}).Where("session_id = ? AND task_type = ?", sid, "video:segment:batch").
			Count(&usages).Error).To(Succeed())
		Expect(usages).To(Equal(int64(1)))
		Expect(conn.First(&failed, run.ID).Error).To(Succeed())
		Expect(failed.State).To(Equal("FAILED"))
	})

	It("stops for manual retry after an ambiguous batch submission instead of issuing a second paid request", func() {
		mockBatchCreate(http.StatusServiceUnavailable, unavailable)
		err := w.handleCloudRecordingAnalysis(ctx, first)
		Expect(errors.Is(err, ErrSkipRetry)).To(BeTrue(), "unexpected submission result: %v", err)
		var failed db.RecordingMediaRun
		Expect(conn.First(&failed, run.ID).Error).To(Succeed())
		Expect(failed.State).To(Equal("FAILED"))
		Expect(failed.FailedStage).To(Equal("analysis"))
		Expect(failed.LeaseToken).To(BeEmpty())
		Expect(failed.NextAttemptAt).To(BeNil())
		var stopped db.AnalysisVideoPreparation
		Expect(conn.First(&stopped, prep.ID).Error).To(Succeed())
		Expect(stopped.Pass2Batch).To(BeNil())
		Expect(string(stopped.Pass2Cleanup)).To(ContainSubstring("files/recording-pass2"))
		var result db.AnalysisResult
		Expect(conn.Where("session_id = ?", sid).First(&result).Error).To(Succeed())
		Expect(result.Status).To(Equal("FAILED"))
		Expect(w.handleCloudRecordingAnalysis(ctx, first)).To(Succeed())
		Expect(testhelpers.CloudTaskRequests(taskTransport)).To(BeEmpty())
	})
})
