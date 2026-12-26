package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

func newTestCloudTasksService(handler http.HandlerFunc) *cloudtasks.Service {
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler(rec, r)
			return rec.Result(), nil
		}),
	}
	svc, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(httpClient))
	Expect(err).NotTo(HaveOccurred())
	return svc
}

type stubQueueClient struct {
	tasks []*asynq.Task
	opts  [][]asynq.Option
	err   error
	info  *asynq.TaskInfo
}

func (s *stubQueueClient) Enqueue(task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	s.tasks = append(s.tasks, task)
	s.opts = append(s.opts, opts)
	if s.err != nil {
		return nil, s.err
	}
	if s.info != nil {
		return s.info, nil
	}
	taskType := ""
	var payload []byte
	if task != nil {
		taskType = task.Type()
		payload = task.Payload()
	}
	return &asynq.TaskInfo{
		ID:      "redis-fallback-id",
		Type:    taskType,
		Payload: payload,
	}, nil
}

func hasTaskIDOption(opts []asynq.Option) bool {
	for _, opt := range opts {
		if opt != nil && opt.Type() == asynq.TaskIDOpt {
			return true
		}
	}
	return false
}

var _ = Describe("POST /tasks DB admission", Ordered, ContinueOnFailure, func() {
	const sessionID = "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
	recording := VideoAnalysisPayload{
		MediaRunID: 1, AnalysisPreparationID: 2, ProfileID: 10, SessionID: sessionID, SourceGeneration: 3,
	}
	segment := recording
	segment.Pass2WindowIndex = ptr(0)
	var w *Worker

	BeforeAll(func() {
		w = &Worker{DB: ensureWorkerTestDB(), logger: zap.NewNop()}
	})

	DescribeTable("returns 503 before claiming work when both connections are busy", func(kind string, payload any) {
		pool, err := w.DB.DB()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.SetMaxOpenConns, pool.Stats().MaxOpenConnections)
		pool.SetMaxOpenConns(2)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for range 2 {
			conn, err := pool.Conn(ctx)
			Expect(err).NotTo(HaveOccurred())
			defer conn.Close()
		}

		body := recordingJSON(CloudTasksTaskEnvelope{
			Type: kind, Payload: json.RawMessage(recordingJSON(payload)),
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/tasks", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		w.NewHTTPTaskHandler().ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(rec.Header().Get("Retry-After")).To(Equal("30"))
		Expect(rec.Body.String()).To(MatchJSON(`{"status":"db_busy"}`))
	},
		Entry("activity review", TypeActivityReview, ActivityReviewPayload{
			ProfileID: 10, SessionID: sessionID, Generation: 17, SourceVersion: "src",
			Object: "videos/10/" + sessionID + "/merged.mp4", RunSeq: 1,
		}),
		Entry("chunk analysis", TypeChunkAnalysisWithSession, VideoAnalysisWithSessionPayload{
			MediaRunID: 1, RecordingChunkID: 2, SourceGeneration: 3, MediaDispatchVersion: 1,
			ProfileID: 10, SessionID: sessionID, FilePath: "gs://bucket/videos/10/" + sessionID + "/chunk.mp4",
			EndSecs: 10,
		}),
		Entry("recording coordinate", TypeCoordinateRecordingMedia, recordingCoordinateTask{
			RunID: 1, DispatchVersion: 0, CoordinateSeq: 1,
		}),
		Entry("prepare analysis", TypePrepareAnalysisVideo, recordingMediaTask{
			RunID: 1, PreparationID: 2, DispatchVersion: 0,
		}),
		Entry("Pass 2 poll", TypeRecordingPass2Poll, recording),
		Entry("Pass 2 segment", TypeRecordingPass2Segment, segment),
		Entry("video finalization", TypeRecordingFinalize, recording),
		Entry("recording analysis", TypeVideoAnalysis, recording),
		Entry("sensor telemetry", TypeSensorTelemetry, SensorTelemetryPayload{
			AnalysisResultID: 1, ProfileID: 10, Version: 1, RequestID: "req", CloudTaskID: "sensor-1",
		}),
		Entry("summary", TypeAnalysisSummary, enrichmentTask{SessionID: sessionID, RunID: "run", Phase: "summary"}),
		Entry("prepare", TypeAnalysisEnrichment, enrichmentTask{SessionID: sessionID, RunID: "run", Phase: "prepare"}),
		Entry("highlight", TypeAnalysisEnrichment, enrichmentTask{SessionID: sessionID, RunID: "run", Phase: "highlight"}),
		Entry("cleanup", TypeAnalysisEnrichment, enrichmentTask{SessionID: sessionID, RunID: "run", Phase: "cleanup"}),
		Entry("hardsub", TypeGenerateHardSub, HardSubPayload{ProfileID: 10, SessionID: sessionID, RunID: "hardsub-1"}),
		Entry("injury analysis", TypeInjuryAnalysis, InjuryAnalysisPayload{ProfileID: 10, SessionID: sessionID, RunID: "injury-1"}),
	)
})

var _ = Describe("sanitizeCloudTaskID", func() {
	It("returns empty string for empty or whitespace input", func() {
		Expect(sanitizeCloudTaskID("")).To(Equal(""))
		Expect(sanitizeCloudTaskID("   ")).To(Equal(""))
	})

	It("maps arbitrary characters onto Cloud Tasks alphabet and caps length at 500", func() {
		pattern := regexp.MustCompile(`^[A-Za-z0-9_-]{1,500}$`)

		colonID := sanitizeCloudTaskID("activity:10:WOD-20260407-01JQXYZ:v1:2")
		Expect(pattern.MatchString(colonID)).To(BeTrue())
		Expect(colonID).To(ContainSubstring("activity_10_WOD-20260407-01JQXYZ_v1_2_"))

		longRaw := strings.Repeat("a:b/", 200)
		longSanitized := sanitizeCloudTaskID(longRaw)
		Expect(len(longSanitized)).To(Equal(500))
		Expect(pattern.MatchString(longSanitized)).To(BeTrue())
	})

	It("prevents collisions between distinct inputs and is deterministic", func() {
		idColon := sanitizeCloudTaskID("a:b")
		idUnderscore := sanitizeCloudTaskID("a_b")
		Expect(idColon).NotTo(Equal(idUnderscore))
		Expect(idColon).To(Equal(sanitizeCloudTaskID("a:b")))
		Expect(idUnderscore).To(Equal(sanitizeCloudTaskID("a_b")))
	})
})

var _ = Describe("RoutingQueueClient", func() {
	const testQueuePath = "projects/my-proj/locations/asia-northeast3/queues/activity-review"

	const sensorQueue = "projects/p/locations/l/queues/sensor"
	const summaryQueue = "projects/p/locations/l/queues/summary"
	const prepareChunkQueue = "projects/p/locations/l/queues/prepare-chunk"
	const prepareAnalysisQueue = "projects/p/locations/l/queues/prepare-analysis"
	const pass2PollQueue = "projects/p/locations/l/queues/pass2-poll"
	const pass2SegmentQueue = "projects/p/locations/l/queues/pass2-segment"
	const finalizeQueue = "projects/p/locations/l/queues/finalize"
	const videoAnalysisQueue = "projects/p/locations/l/queues/video-analysis"
	const chunkAnalysisQueue = "projects/p/locations/l/queues/chunk-analysis"
	const coordinateQueue = "projects/p/locations/l/queues/media-coordinate"
	const injuryQueue = "projects/p/locations/l/queues/injury-analysis"

	DescribeTable("creates a named dispatch on its dedicated queue", func(taskType, queue, taskID string) {
		fullName := queue + "/tasks/" + sanitizeCloudTaskID(taskID)
		transport := testhelpers.NewMockTransport()
		transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + queue + "/tasks").
			MatchBodyContains(fullName).Reply(http.StatusOK).JSON(cloudtasks.Task{Name: fullName})
		svc, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: transport}))
		Expect(err).NotTo(HaveOccurred())
		client := NewRoutingQueueClient(nil, svc, CloudTasksConfig{
			EnabledTypes: []string{taskType},
			QueuePaths: map[string]string{
				TypeActivityReview:        testQueuePath,
				TypeSensorTelemetry:       sensorQueue,
				TypeAnalysisSummary:       summaryQueue,
				TypePrepareRecordingChunk: prepareChunkQueue,
				TypeRecordingPass2Poll:    pass2PollQueue,
				TypeRecordingFinalize:     finalizeQueue,
			},
			TargetURL: "https://worker.run.app/tasks",
		})
		task := asynq.NewTask(taskType, []byte(`{"session_id":"WOD-1"}`))
		_, err = client.Enqueue(task, asynq.TaskID(taskID))
		Expect(err).NotTo(HaveOccurred())
		Expect(transport.Verify()).To(Succeed())
	},
		Entry("sensor telemetry", TypeSensorTelemetry, sensorQueue, "sensor:4:retry"),
		Entry("analysis summary", TypeAnalysisSummary, summaryQueue, "summary:run-1"),
		Entry("chunk preparation", TypePrepareRecordingChunk, prepareChunkQueue, "recording:4:media:prepare_chunk:8:1"),
		Entry("Pass 2 poll", TypeRecordingPass2Poll, pass2PollQueue, recordingAnalysisTaskID(4, 8, 1)),
		Entry("video finalization", TypeRecordingFinalize, finalizeQueue, recordingAnalysisTaskID(4, 8, 2)),
	)

	recording := VideoAnalysisPayload{MediaRunID: 4, AnalysisPreparationID: 8, MediaDispatchVersion: 2}
	segment := recording
	segment.Pass2WindowIndex = ptr(0)
	chunk := VideoAnalysisWithSessionPayload{MediaRunID: 4, RecordingChunkID: 8, SourceGeneration: 3, MediaDispatchVersion: 2}
	coord := recordingCoordinateTask{RunID: 4, DispatchVersion: 2, CoordinateSeq: 5}
	prep := recordingMediaTask{RunID: 4, PreparationID: 8, DispatchVersion: 0}
	injury := InjuryAnalysisPayload{RunID: "injury-1", SessionID: "WOD-1", ProfileID: 10, FilePath: "gs://b/v.mp4", Injuries: []string{"Knee"}}
	DescribeTable("keeps recording deadlines, schedules and OIDC targets when draining after rollback", func(taskType, queue string, timeout time.Duration, payload any) {
		ctx := context.Background()
		id := recordingAnalysisTaskID(4, 8, 2)
		transport := testhelpers.NewMockTransport()
		scheduled := time.Now().UTC().Add(45 * time.Second).Truncate(time.Second)
		transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + queue + "/tasks").
			Reply(http.StatusOK).JSON(cloudtasks.Task{})
		svc, err := cloudtasks.NewService(ctx, option.WithHTTPClient(&http.Client{Transport: transport}))
		Expect(err).NotTo(HaveOccurred())
		client := NewRoutingQueueClient(nil, svc, CloudTasksConfig{
			QueuePaths: map[string]string{
				TypePrepareAnalysisVideo:     prepareAnalysisQueue,
				TypeRecordingPass2Poll:       pass2PollQueue,
				TypeRecordingPass2Segment:    pass2SegmentQueue,
				TypeRecordingFinalize:        finalizeQueue,
				TypeVideoAnalysis:            videoAnalysisQueue,
				TypeChunkAnalysisWithSession: chunkAnalysisQueue,
				TypeCoordinateRecordingMedia: coordinateQueue,
				TypeInjuryAnalysis:           injuryQueue,
			},
			TargetURL:      "https://worker.run.app/tasks",
			ServiceAccount: "run-sa@my-proj.iam.gserviceaccount.com",
		})
		Expect(client.RoutesToCloudTasks(taskType)).To(BeFalse())
		task := asynq.NewTask(taskType, recordingJSON(payload))
		_, err = client.enqueueCloudTaskContext(ctx, task, asynq.TaskID(id), asynq.ProcessAt(scheduled),
			asynq.Timeout(timeout), asynq.MaxRetry(0))
		Expect(err).NotTo(HaveOccurred())
		Expect(transport.Verify()).To(Succeed())

		var request cloudtasks.CreateTaskRequest
		Expect(json.Unmarshal(transport.Requests()[0].Body, &request)).To(Succeed())
		Expect(request.Task.Name).To(Equal(queue + "/tasks/" + sanitizeCloudTaskID(id)))
		Expect(request.Task.ScheduleTime).To(Equal(scheduled.Format(time.RFC3339Nano)))
		Expect(request.Task.DispatchDeadline).To(Equal(fmt.Sprintf("%ds", timeout/time.Second)))
		Expect(request.Task.HttpRequest.OidcToken.Audience).To(Equal("https://worker.run.app"))
		Expect(request.Task.HttpRequest.OidcToken.ServiceAccountEmail).To(Equal("run-sa@my-proj.iam.gserviceaccount.com"))
		decoded, err := base64.StdEncoding.DecodeString(request.Task.HttpRequest.Body)
		Expect(err).NotTo(HaveOccurred())
		var envelope CloudTasksTaskEnvelope
		Expect(json.Unmarshal(decoded, &envelope)).To(Succeed())
		Expect(envelope.Type).To(Equal(taskType))
		Expect(envelope.TimeoutSeconds).To(Equal(int64(timeout / time.Second)))
		Expect(envelope.MaxRetry).To(BeZero())
		Expect([]byte(envelope.Payload)).To(MatchJSON(task.Payload()))
	},
		Entry("Pass 2 poll", TypeRecordingPass2Poll, pass2PollQueue, 3*time.Minute, recording),
		Entry("Pass 2 segment", TypeRecordingPass2Segment, pass2SegmentQueue, 10*time.Minute, segment),
		Entry("video finalization", TypeRecordingFinalize, finalizeQueue, 15*time.Minute, recording),
		Entry("recording analysis", TypeVideoAnalysis, videoAnalysisQueue, 20*time.Minute, recording),
		Entry("chunk analysis", TypeChunkAnalysisWithSession, chunkAnalysisQueue, 10*time.Minute, chunk),
		Entry("recording coordinate", TypeCoordinateRecordingMedia, coordinateQueue, time.Minute, coord),
		Entry("prepare analysis", TypePrepareAnalysisVideo, prepareAnalysisQueue, 2*time.Minute, prep),
		Entry("injury analysis", TypeInjuryAnalysis, injuryQueue, 15*time.Minute, injury),
	)

	DescribeTable("keeps generic analysis and segment enqueues on Asynq when recording routing is enabled", func(kind string, payload any, timeout time.Duration) {
		redis := &stubQueueClient{}
		client := NewRoutingQueueClient(redis, nil, CloudTasksConfig{
			EnabledTypes: []string{kind},
			QueuePaths: map[string]string{
				TypePrepareAnalysisVideo:     prepareAnalysisQueue,
				TypeVideoAnalysis:            videoAnalysisQueue,
				TypeChunkAnalysisWithSession: chunkAnalysisQueue,
				TypeRecordingPass2Segment:    pass2SegmentQueue,
				TypeCoordinateRecordingMedia: coordinateQueue,
				TypeInjuryAnalysis:           injuryQueue,
			},
		})
		Expect(client.RoutesToCloudTasks(kind)).To(BeTrue())
		task := asynq.NewTask(kind, recordingJSON(payload), asynq.Timeout(timeout))
		_, err := client.Enqueue(task, asynq.TaskID("existing-analysis"))
		Expect(err).NotTo(HaveOccurred())
		Expect(redis.tasks).To(ConsistOf(BeIdenticalTo(task)))
		Expect(hasTaskIDOption(redis.opts[0])).To(BeTrue())
	},
		Entry("legacy analysis", TypeVideoAnalysis, VideoAnalysisPayload{SessionID: "WOD-1"}, time.Hour),
		Entry("existing Redis recording", TypeVideoAnalysis, recording, 20*time.Minute),
		Entry("existing Redis segment", TypeRecordingPass2Segment, segment, 10*time.Minute),
		Entry("legacy chunk", TypeChunkAnalysisWithSession, VideoAnalysisWithSessionPayload{SessionID: "WOD-1"}, 30*time.Minute),
		Entry("existing Redis chunk", TypeChunkAnalysisWithSession, chunk, 30*time.Minute),
		Entry("existing Redis coordinate", TypeCoordinateRecordingMedia, recordingMediaTask{RunID: 4}, time.Minute),
		Entry("existing Redis prepare analysis", TypePrepareAnalysisVideo, prep, 45*time.Minute),
		Entry("legacy injury analysis", TypeInjuryAnalysis, injury, 15*time.Minute),
	)

	It("rejects the HTTP-only summary type when disabled without publishing it to Redis", func() {
		fallback := &stubQueueClient{}
		client := NewRoutingQueueClient(fallback, nil, CloudTasksConfig{
			QueuePaths: map[string]string{TypeAnalysisSummary: summaryQueue},
		})
		_, err := client.Enqueue(asynq.NewTask(TypeAnalysisSummary, []byte(`{}`)))
		Expect(err).To(MatchError(ErrCloudTasksConfigIncomplete))
		Expect(fallback.tasks).To(BeEmpty())
	})

	It("returns ErrRedisQueueDisabled when fallback is nil for non-Cloud-Tasks types", func() {
		client := NewRoutingQueueClient(nil, nil, CloudTasksConfig{})
		_, err := client.Enqueue(asynq.NewTask("video:segment", []byte(`{"session_id":"s1"}`)))
		Expect(err).To(MatchError(ErrRedisQueueDisabled))
	})

	It("forwards non-enabled task types directly to the Redis fallback without calling Cloud Tasks", func() {
		calledCT := false
		svc := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			calledCT = true
			rw.WriteHeader(http.StatusInternalServerError)
		})

		fallback := &stubQueueClient{}
		client := NewRoutingQueueClient(fallback, svc, CloudTasksConfig{
			EnabledTypes:   []string{TypeActivityReview},
			QueuePaths:     map[string]string{TypeActivityReview: testQueuePath},
			TargetURL:      "https://worker-http.run.app/tasks",
			ServiceAccount: "run-sa@my-proj.iam.gserviceaccount.com",
		})

		task := asynq.NewTask("video:segment", []byte(`{"session_id":"s1"}`))
		info, err := client.Enqueue(task, asynq.TaskID("seg:1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.ID).To(Equal("redis-fallback-id"))
		Expect(calledCT).To(BeFalse())
		Expect(fallback.tasks).To(HaveLen(1))
		Expect(fallback.tasks[0].Type()).To(Equal("video:segment"))
		Expect(hasTaskIDOption(fallback.opts[0])).To(BeTrue())
	})

	It("dispatches enabled activity:review tasks to Cloud Tasks with envelope, OIDC, deadline clamping, and schedule time", func() {
		var capturedPath string
		var capturedReq cloudtasks.CreateTaskRequest
		scheduled := time.Now().UTC().Add(time.Minute)
		svc := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			capturedPath = r.URL.Path
			body, readErr := io.ReadAll(r.Body)
			Expect(readErr).NotTo(HaveOccurred())
			Expect(json.Unmarshal(body, &capturedReq)).To(Succeed())

			rw.Header().Set("Content-Type", "application/json")
			Expect(json.NewEncoder(rw).Encode(&cloudtasks.Task{
				Name:         testQueuePath + "/tasks/created-task-id",
				ScheduleTime: scheduled.Format(time.RFC3339Nano),
			})).To(Succeed())
		})

		fallback := &stubQueueClient{}
		client := NewRoutingQueueClient(fallback, svc, CloudTasksConfig{
			EnabledTypes:   []string{TypeActivityReview},
			QueuePaths:     map[string]string{TypeActivityReview: testQueuePath},
			TargetURL:      "https://worker-http-abc.a.run.app/tasks",
			ServiceAccount: "run-sa@my-proj.iam.gserviceaccount.com",
			Logger:         zap.NewNop(),
		})

		rawTaskID := "activity-poll:10:WOD-20260407-01JQXYZ:v1:2:1"
		payloadBytes := []byte(`{"session_id":"WOD-20260407-01JQXYZ","profile_id":10}`)
		task := asynq.NewTask(TypeActivityReview, payloadBytes)

		info, err := client.Enqueue(
			task,
			asynq.TaskID(rawTaskID),
			asynq.ProcessIn(45*time.Second),
			asynq.MaxRetry(4),
			asynq.Timeout(45*time.Minute),
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(fallback.tasks).To(BeEmpty())
		Expect(info.Type).To(Equal(TypeActivityReview))
		Expect(info.ID).To(Equal("created-task-id"))
		Expect(info.NextProcessAt).To(BeTemporally("==", scheduled))

		Expect(capturedPath).To(Equal("/v2/" + testQueuePath + "/tasks"))
		Expect(capturedReq.Task).NotTo(BeNil())
		Expect(capturedReq.Task.Name).To(Equal(testQueuePath + "/tasks/" + sanitizeCloudTaskID(rawTaskID)))
		Expect(capturedReq.Task.DispatchDeadline).To(Equal("1800s")) // clamped to 30m max
		Expect(capturedReq.Task.ScheduleTime).NotTo(BeEmpty())
		_, parseErr := time.Parse(time.RFC3339Nano, capturedReq.Task.ScheduleTime)
		Expect(parseErr).NotTo(HaveOccurred())

		httpReq := capturedReq.Task.HttpRequest
		Expect(httpReq).NotTo(BeNil())
		Expect(httpReq.HttpMethod).To(Equal(http.MethodPost))
		Expect(httpReq.Url).To(Equal("https://worker-http-abc.a.run.app/tasks"))
		Expect(httpReq.Headers).To(HaveKeyWithValue("Content-Type", "application/json"))
		Expect(httpReq.OidcToken).NotTo(BeNil())
		Expect(httpReq.OidcToken.ServiceAccountEmail).To(Equal("run-sa@my-proj.iam.gserviceaccount.com"))
		Expect(httpReq.OidcToken.Audience).To(Equal("https://worker-http-abc.a.run.app"))

		decodedBody, err := base64.StdEncoding.DecodeString(httpReq.Body)
		Expect(err).NotTo(HaveOccurred())
		var env CloudTasksTaskEnvelope
		Expect(json.Unmarshal(decodedBody, &env)).To(Succeed())
		Expect(env.Type).To(Equal(TypeActivityReview))
		Expect([]byte(env.Payload)).To(MatchJSON(payloadBytes))
		Expect(env.MaxRetry).To(Equal(4))
		Expect(env.TimeoutSeconds).To(Equal(int64(2700)))
	})

	It("clamps small dispatch deadlines up to the Cloud Tasks 15s minimum and defaults timeout to 20m", func() {
		var capturedDeadline string
		svc := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			var req cloudtasks.CreateTaskRequest
			Expect(json.NewDecoder(r.Body).Decode(&req)).To(Succeed())
			capturedDeadline = req.Task.DispatchDeadline
			rw.Header().Set("Content-Type", "application/json")
			_, _ = rw.Write([]byte(`{}`))
		})

		client := NewRoutingQueueClient(&stubQueueClient{}, svc, CloudTasksConfig{
			EnabledTypes: []string{TypeActivityReview},
			QueuePaths:   map[string]string{TypeActivityReview: testQueuePath},
			TargetURL:    "https://worker-http.run.app/tasks",
		})

		_, err := client.Enqueue(asynq.NewTask(TypeActivityReview, []byte(`{}`)), asynq.Timeout(3*time.Second))
		Expect(err).NotTo(HaveOccurred())
		Expect(capturedDeadline).To(Equal("15s"))

		_, err = client.Enqueue(asynq.NewTask(TypeActivityReview, []byte(`{}`)))
		Expect(err).NotTo(HaveOccurred())
		Expect(capturedDeadline).To(Equal("1200s"))
	})

	It("maps Cloud Tasks 409 Conflict to asynq.ErrTaskIDConflict without falling back to Redis", func() {
		svc := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusConflict)
			_, _ = rw.Write([]byte(`{"error":{"code":409,"message":"Requested entity already exists","status":"ALREADY_EXISTS"}}`))
		})

		fallback := &stubQueueClient{}
		client := NewRoutingQueueClient(fallback, svc, CloudTasksConfig{
			EnabledTypes: []string{TypeActivityReview},
			QueuePaths:   map[string]string{TypeActivityReview: testQueuePath},
			TargetURL:    "https://worker-http.run.app/tasks",
		})

		_, err := client.Enqueue(asynq.NewTask(TypeActivityReview, []byte(`{}`)), asynq.TaskID("activity:1:s1"))
		Expect(err).To(MatchError(asynq.ErrTaskIDConflict))
		Expect(fallback.tasks).To(BeEmpty())
	})

	It("returns Cloud Tasks errors directly without Redis fallback on Cloud Tasks-enabled task types", func() {
		svc := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusServiceUnavailable)
			_, _ = rw.Write([]byte(`{"error":{"code":503,"message":"service unavailable"}}`))
		})

		fallback := &stubQueueClient{}
		client := NewRoutingQueueClient(fallback, svc, CloudTasksConfig{
			EnabledTypes: []string{TypeActivityReview},
			QueuePaths:   map[string]string{TypeActivityReview: testQueuePath},
			TargetURL:    "https://worker-http.run.app/tasks",
		})
		Expect(client.RoutesToCloudTasks(TypeActivityReview)).To(BeTrue())
		Expect(client.RoutesToCloudTasks("video:segment")).To(BeFalse())

		task := asynq.NewTask(TypeActivityReview, []byte(`{"session_id":"s1"}`))
		_, err := client.Enqueue(task, asynq.TaskID("activity:1:s1"))
		Expect(err).To(HaveOccurred())
		Expect(fallback.tasks).To(BeEmpty())

		// Incomplete config also returns ErrCloudTasksConfigIncomplete without Redis fallback.
		incompleteFallback := &stubQueueClient{}
		incompleteClient := NewRoutingQueueClient(incompleteFallback, nil, CloudTasksConfig{
			EnabledTypes: []string{TypeActivityReview},
			QueuePaths:   map[string]string{TypeActivityReview: testQueuePath},
		})
		_, err = incompleteClient.Enqueue(task, asynq.TaskID("activity:1:s1"))
		Expect(err).To(MatchError(ErrCloudTasksConfigIncomplete))
		Expect(incompleteFallback.tasks).To(BeEmpty())
	})
})

var _ = Describe("IsUncertainEnqueueError", func() {
	It("treats timeouts, EOF, resets, and 408/504 as uncertain while keeping conflicts and 4xx/503 definitive", func() {
		Expect(IsUncertainEnqueueError(nil)).To(BeFalse())
		Expect(IsUncertainEnqueueError(asynq.ErrTaskIDConflict)).To(BeFalse())
		Expect(IsUncertainEnqueueError(ErrCloudTasksConfigIncomplete)).To(BeFalse())
		Expect(IsUncertainEnqueueError(&googleapi.Error{Code: http.StatusForbidden})).To(BeFalse())
		Expect(IsUncertainEnqueueError(&googleapi.Error{Code: http.StatusServiceUnavailable})).To(BeFalse())
		Expect(IsUncertainEnqueueError(&googleapi.Error{Code: http.StatusBadRequest})).To(BeFalse())

		Expect(IsUncertainEnqueueError(&googleapi.Error{Code: http.StatusRequestTimeout})).To(BeTrue())
		Expect(IsUncertainEnqueueError(&googleapi.Error{Code: http.StatusGatewayTimeout})).To(BeTrue())
		Expect(IsUncertainEnqueueError(context.DeadlineExceeded)).To(BeTrue())
		Expect(IsUncertainEnqueueError(io.EOF)).To(BeTrue())
		Expect(IsUncertainEnqueueError(io.ErrUnexpectedEOF)).To(BeTrue())
		Expect(IsUncertainEnqueueError(syscall.ECONNRESET)).To(BeTrue())
		Expect(IsUncertainEnqueueError(&net.DNSError{IsTimeout: true})).To(BeTrue())
	})
})

var _ = Describe("CloudTaskExists", func() {
	const sensorQueue = "projects/p/locations/l/queues/sensor"
	const summaryQueue = "projects/p/locations/l/queues/summary"
	const prepareChunkQueue = "projects/p/locations/l/queues/prepare-chunk"
	const prepareAnalysisQueue = "projects/p/locations/l/queues/prepare-analysis"
	const pass2PollQueue = "projects/p/locations/l/queues/pass2-poll"
	const pass2SegmentQueue = "projects/p/locations/l/queues/pass2-segment"
	const finalizeQueue = "projects/p/locations/l/queues/finalize"
	const videoAnalysisQueue = "projects/p/locations/l/queues/video-analysis"
	const chunkAnalysisQueue = "projects/p/locations/l/queues/chunk-analysis"
	const coordinateQueue = "projects/p/locations/l/queues/media-coordinate"
	const injuryAnalysisQueue = "projects/p/locations/l/queues/injury-analysis"

	DescribeTable("checks the named task on its original queue after routing is disabled", func(taskType, queue string, code int, exists bool) {
		const taskID = "task:4:retry"
		transport := testhelpers.NewMockTransport()
		transport.New("https://cloudtasks.googleapis.com").Get("/v2/" + queue + "/tasks/" + sanitizeCloudTaskID(taskID)).
			Reply(code).BodyString("{}")
		svc, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: transport}))
		Expect(err).NotTo(HaveOccurred())
		client := NewRoutingQueueClient(nil, svc, CloudTasksConfig{
			QueuePaths: map[string]string{
				TypeSensorTelemetry:          sensorQueue,
				TypeAnalysisSummary:          summaryQueue,
				TypePrepareRecordingChunk:    prepareChunkQueue,
				TypePrepareAnalysisVideo:     prepareAnalysisQueue,
				TypeRecordingPass2Poll:       pass2PollQueue,
				TypeRecordingPass2Segment:    pass2SegmentQueue,
				TypeRecordingFinalize:        finalizeQueue,
				TypeVideoAnalysis:            videoAnalysisQueue,
				TypeChunkAnalysisWithSession: chunkAnalysisQueue,
				TypeInjuryAnalysis:           injuryAnalysisQueue,
			},
		})
		got, err := client.CloudTaskExists(context.Background(), taskType, taskID)
		if code == http.StatusForbidden {
			var apiErr *googleapi.Error
			Expect(errors.As(err, &apiErr)).To(BeTrue())
			Expect(apiErr.Code).To(Equal(code))
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(got).To(Equal(exists))
		Expect(transport.Verify()).To(Succeed())
	},
		Entry("active sensor", TypeSensorTelemetry, sensorQueue, http.StatusOK, true),
		Entry("deleted sensor", TypeSensorTelemetry, sensorQueue, http.StatusNotFound, false),
		Entry("unknown status due to IAM denial", TypeSensorTelemetry, sensorQueue, http.StatusForbidden, false),
		Entry("active summary", TypeAnalysisSummary, summaryQueue, http.StatusOK, true),
		Entry("deleted summary", TypeAnalysisSummary, summaryQueue, http.StatusNotFound, false),
		Entry("active chunk preparation", TypePrepareRecordingChunk, prepareChunkQueue, http.StatusOK, true),
		Entry("deleted chunk preparation", TypePrepareRecordingChunk, prepareChunkQueue, http.StatusNotFound, false),
		Entry("active Pass 2 poll", TypeRecordingPass2Poll, pass2PollQueue, http.StatusOK, true),
		Entry("deleted Pass 2 poll", TypeRecordingPass2Poll, pass2PollQueue, http.StatusNotFound, false),
		Entry("active Pass 2 segment", TypeRecordingPass2Segment, pass2SegmentQueue, http.StatusOK, true),
		Entry("deleted Pass 2 segment", TypeRecordingPass2Segment, pass2SegmentQueue, http.StatusNotFound, false),
		Entry("active finalizer", TypeRecordingFinalize, finalizeQueue, http.StatusOK, true),
		Entry("deleted finalizer", TypeRecordingFinalize, finalizeQueue, http.StatusNotFound, false),
		Entry("active recording analysis", TypeVideoAnalysis, videoAnalysisQueue, http.StatusOK, true),
		Entry("deleted recording analysis", TypeVideoAnalysis, videoAnalysisQueue, http.StatusNotFound, false),
		Entry("active chunk analysis", TypeChunkAnalysisWithSession, chunkAnalysisQueue, http.StatusOK, true),
		Entry("deleted chunk analysis", TypeChunkAnalysisWithSession, chunkAnalysisQueue, http.StatusNotFound, false),
		Entry("active prepare analysis", TypePrepareAnalysisVideo, prepareAnalysisQueue, http.StatusOK, true),
		Entry("deleted prepare analysis", TypePrepareAnalysisVideo, prepareAnalysisQueue, http.StatusNotFound, false),
		Entry("active injury analysis", TypeInjuryAnalysis, injuryAnalysisQueue, http.StatusOK, true),
		Entry("deleted injury analysis", TypeInjuryAnalysis, injuryAnalysisQueue, http.StatusNotFound, false),
	)

	It("bounds the lookup even when the caller has no deadline", func() {
		svc := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			deadline, ok := r.Context().Deadline()
			Expect(ok).To(BeTrue())
			Expect(time.Until(deadline)).To(BeNumerically("<=", time.Second))
			_, _ = io.WriteString(rw, "{}")
		})
		client := NewRoutingQueueClient(nil, svc, CloudTasksConfig{
			QueuePaths:     map[string]string{TypeSensorTelemetry: sensorQueue},
			EnqueueTimeout: time.Second,
		})
		exists, err := client.CloudTaskExists(context.Background(), TypeSensorTelemetry, "sensor:1")
		Expect(err).NotTo(HaveOccurred())
		Expect(exists).To(BeTrue())
	})
})

var _ = Describe("NewHTTPTaskHandler", func() {
	sendEnvelope := func(h http.Handler, env CloudTasksTaskEnvelope, headers map[string]string, host string) *httptest.ResponseRecorder {
		raw, err := json.Marshal(env)
		Expect(err).NotTo(HaveOccurred())
		req := httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(raw))
		if host != "" {
			req.Host = host
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	It("drains sensor deliveries and records dispatch metadata without the payload", func() {
		core, logs := observer.New(zap.InfoLevel)
		w := &Worker{logger: zap.New(core)}
		rec := sendEnvelope(w.NewHTTPTaskHandler(), CloudTasksTaskEnvelope{
			Type:    TypeSensorTelemetry,
			Payload: json.RawMessage(`"not-an-object"`),
		}, map[string]string{
			"X-CloudTasks-QueueName": "sensor",
			"X-CloudTasks-TaskName":  "sensor_task_1",
		}, "")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(ContainSubstring(`"status":"skipped"`))
		Expect(logs.All()).To(HaveLen(1))
		fields := logs.All()[0].ContextMap()
		Expect(fields).To(HaveKeyWithValue("task_type", TypeSensorTelemetry))
		Expect(fields).To(HaveKeyWithValue("queue", "sensor"))
		Expect(fields).To(HaveKeyWithValue("task_id", "sensor_task_1"))
		Expect(fields).To(HaveKeyWithValue("status", "skipped"))
		Expect(fields).To(HaveKey("duration"))
		Expect(fields).NotTo(HaveKey("payload"))
	})

	DescribeTable("validates malformed HTTP enrichment deliveries without processing them", func(taskType string) {
		w := &Worker{logger: zap.NewNop()}
		rec := sendEnvelope(w.NewHTTPTaskHandler(), CloudTasksTaskEnvelope{
			Type:    taskType,
			Payload: json.RawMessage(`"not-an-object"`),
		}, nil, "")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(ContainSubstring(`"status":"skipped"`))
	},
		Entry("summary", TypeAnalysisSummary),
		Entry("agentic enrichment", TypeAnalysisEnrichment),
	)

	It("serves /health on GET and enforces allowed HTTP methods", func() {
		w := &Worker{logger: zap.NewNop()}
		handler := w.NewHTTPTaskHandler()

		healthRec := httptest.NewRecorder()
		handler.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/health", nil))
		Expect(healthRec.Code).To(Equal(http.StatusOK))
		Expect(healthRec.Body.String()).To(ContainSubstring(`"status":"ok"`))

		healthPostRec := httptest.NewRecorder()
		handler.ServeHTTP(healthPostRec, httptest.NewRequest(http.MethodPost, "/health", nil))
		Expect(healthPostRec.Code).To(Equal(http.StatusMethodNotAllowed))

		tasksGetRec := httptest.NewRecorder()
		handler.ServeHTTP(tasksGetRec, httptest.NewRequest(http.MethodGet, "/tasks", nil))
		Expect(tasksGetRec.Code).To(Equal(http.StatusMethodNotAllowed))
	})

	It("rejects malformed JSON and disallowed task types with 400 Bad Request", func() {
		w := &Worker{logger: zap.NewNop()}
		handler := w.NewHTTPTaskHandler()

		badJSONRec := httptest.NewRecorder()
		handler.ServeHTTP(badJSONRec, httptest.NewRequest(http.MethodPost, "/tasks", strings.NewReader("{bad")))
		Expect(badJSONRec.Code).To(Equal(http.StatusBadRequest))

		disallowedRec := sendEnvelope(handler, CloudTasksTaskEnvelope{
			Type:    "video:segment",
			Payload: json.RawMessage(`{"session_id":"s1"}`),
		}, nil, "")
		Expect(disallowedRec.Code).To(Equal(http.StatusBadRequest))
	})

	It("executes allowed tasks, injects retry and max_retry context, and derives empty RoutingQueueClient TargetURL from request host", func() {
		routingClient := NewRoutingQueueClient(&stubQueueClient{}, nil, CloudTasksConfig{
			EnabledTypes: []string{TypeActivityReview},
			QueuePaths:   map[string]string{TypeActivityReview: "projects/p/locations/l/queues/q"},
		})
		Expect(routingClient.getTargetURL()).To(Equal(""))

		w := &Worker{
			QueueClient: routingClient,
			logger:      zap.NewNop(),
		}

		var gotRetry, gotMaxRetry int
		var gotPayload []byte
		handler := w.newHTTPTaskHandler(map[string]func(context.Context, *asynq.Task) error{
			TypeActivityReview: func(ctx context.Context, t *asynq.Task) error {
				gotRetry = getRetryCount(ctx)
				gotMaxRetry = getMaxRetry(ctx, 2)
				gotPayload = t.Payload()
				return nil
			},
		})

		rec := sendEnvelope(
			handler,
			CloudTasksTaskEnvelope{
				Type:           TypeActivityReview,
				Payload:        json.RawMessage(`{"session_id":"WOD-1","profile_id":10}`),
				MaxRetry:       0,
				TimeoutSeconds: 1200,
			},
			map[string]string{
				"X-CloudTasks-TaskRetryCount": "1",
				"X-Forwarded-Proto":           "https",
			},
			"wod-worker-http-xyz.a.run.app",
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(gotRetry).To(Equal(1))
		Expect(gotMaxRetry).To(Equal(0))
		Expect(gotPayload).To(MatchJSON(`{"session_id":"WOD-1","profile_id":10}`))
		Expect(routingClient.getTargetURL()).To(Equal("https://wod-worker-http-xyz.a.run.app/tasks"))
	})

	It("returns 500 on handler failure without Redis fallback even on final retry", func() {
		fallback := &stubQueueClient{}
		routingClient := NewRoutingQueueClient(fallback, nil, CloudTasksConfig{
			EnabledTypes: []string{TypeActivityReview},
			QueuePaths:   map[string]string{TypeActivityReview: "projects/p/locations/l/queues/q"},
		})
		w := &Worker{
			QueueClient: routingClient,
			logger:      zap.NewNop(),
		}
		handler := w.newHTTPTaskHandler(map[string]func(context.Context, *asynq.Task) error{
			TypeActivityReview: func(context.Context, *asynq.Task) error {
				return errors.New("worker error")
			},
		})

		rec := sendEnvelope(
			handler,
			CloudTasksTaskEnvelope{
				Type:           TypeActivityReview,
				Payload:        json.RawMessage(`{"session_id":"WOD-2","profile_id":10}`),
				MaxRetry:       0,
				TimeoutSeconds: 900,
			},
			map[string]string{"X-CloudTasks-TaskRetryCount": "0"},
			"",
		)
		Expect(rec.Code).To(Equal(http.StatusInternalServerError))
		Expect(fallback.tasks).To(BeEmpty())
	})

	It("returns 200 OK without fallback when handler returns asynq.SkipRetry", func() {
		w := &Worker{logger: zap.NewNop()}

		stubHandler := w.newHTTPTaskHandler(map[string]func(context.Context, *asynq.Task) error{
			TypeActivityReview: func(context.Context, *asynq.Task) error {
				return asynq.SkipRetry
			},
		})
		rec := sendEnvelope(
			stubHandler,
			CloudTasksTaskEnvelope{
				Type:           TypeActivityReview,
				Payload:        json.RawMessage(`{"session_id":"WOD-4"}`),
				MaxRetry:       0,
				TimeoutSeconds: 600,
			},
			map[string]string{"X-CloudTasks-TaskRetryCount": "0"},
			"",
		)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(ContainSubstring(`"status":"skipped"`))

		// Also verify public NewHTTPTaskHandler directly: HandleActivityReviewTask returns
		// asynq.SkipRetry when payload unmarshaling into activityReviewPayload fails.
		publicHandler := w.NewHTTPTaskHandler()
		recPublic := sendEnvelope(
			publicHandler,
			CloudTasksTaskEnvelope{
				Type:           TypeActivityReview,
				Payload:        json.RawMessage(`"not-an-object"`),
				MaxRetry:       0,
				TimeoutSeconds: 600,
			},
			map[string]string{"X-CloudTasks-TaskRetryCount": "0"},
			"",
		)
		Expect(recPublic.Code).To(Equal(http.StatusOK))
		Expect(recPublic.Body.String()).To(ContainSubstring(`"status":"skipped"`))
	})
})
