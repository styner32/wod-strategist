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
	"sync"
	"time"

	"github.com/hibiken/asynq"
	"github.com/oklog/ulid/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
	"gorm.io/gorm"
)

func stalledCloudTaskLookup(path string) *cloudtasks.Service {
	GinkgoHelper()
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		Expect(req.Method).To(Equal(http.MethodGet))
		Expect(req.URL.Path).To(Equal(path))
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	svc, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: transport}))
	Expect(err).NotTo(HaveOccurred())
	return svc
}

var _ = Describe("recording coordinate Cloud Tasks", Ordered, ContinueOnFailure, func() {
	const (
		coordQueue    = "projects/test/locations/as/queues/media-coordinate"
		analysisQueue = "projects/test/locations/as/queues/video-analysis"
		chunkAIQueue  = "projects/test/locations/as/queues/chunk-analysis"
		bucket        = "test-bucket"
		mergeJobName  = "projects/test/locations/asia-northeast3/jobs/media-merge"
		mergeJobPath  = "/v2/" + mergeJobName + ":run"
	)

	ctx := context.Background()
	var w *Worker
	var redis *asynq.Client
	var transport *testhelpers.MockTransport
	var onCoordCreate func(*http.Request)
	var onMergeLaunch func(*http.Request)

	route := func(types ...string) {
		GinkgoHelper()
		ctSvc, err := cloudtasks.NewService(ctx, option.WithHTTPClient(&http.Client{
			Transport: roundTripInspector{base: transport, onRequest: func(req *http.Request) {
				if onCoordCreate != nil && req.Method == http.MethodPost && req.URL.Path == "/v2/"+coordQueue+"/tasks" {
					onCoordCreate(req)
				}
			}},
		}))
		Expect(err).NotTo(HaveOccurred())
		w.QueueClient = NewRoutingQueueClient(redis, ctSvc, CloudTasksConfig{
			EnabledTypes: types,
			QueuePaths: map[string]string{
				TypeCoordinateRecordingMedia: coordQueue,
				TypeVideoAnalysis:            analysisQueue,
				TypeChunkAnalysisWithSession: chunkAIQueue,
			},
			TargetURL: "https://worker.run.app/tasks",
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
			MergeJobName:   mergeJobName,
			logger:         zap.NewNop(),
		}
		w.MergeJobClient = newMergeJobService(roundTripInspector{base: transport, onRequest: func(req *http.Request) {
			if onMergeLaunch != nil {
				onMergeLaunch(req)
			}
		}})
		DeferCleanup(redis.Close)
		DeferCleanup(w.QueueInspector.Close)
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(w.DB)
		testhelpers.FlushRedis()
		transport.Reset()
		onCoordCreate = nil
		onMergeLaunch = nil
		w.MergeJobEnabled = true
		route(TypeCoordinateRecordingMedia)
	})

	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
	})

	newSealedRun := func(state string, cloudCoord bool) (db.RecordingMediaRun, db.RecordingChunk, db.ChunkMediaPreparation) {
		GinkgoHelper()
		sid := "WOD-20261222-" + ulid.Make().String()
		run := testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
			Version:                 db.RecordingMediaVersion,
			SessionID:               sid,
			State:                   state,
			ManifestHash:            "sealed",
			CoordinateUseCloudTasks: cloudCoord,
			CoordinateDirty:         cloudCoord,
			Payload:                 recordingJSON(VideoAnalysisPayload{SessionID: sid, WorkoutType: WorkoutTypeWOD}),
		})
		testhelpers.CreateSession(w.DB, &db.Session{
			SessionID: sid, ProfileID: run.ProfileID, Status: db.SessionStatusStarted, WorkoutType: WorkoutTypeWOD,
		})
		profile := chunkStreamProfile{Width: 64, Height: 64, DisplayWidth: 64, DisplayHeight: 64, VideoCodec: "h264", VideoTimeBase: "1/30000", VideoTimescale: 30000}
		chunk := testhelpers.CreateRecordingChunk(w.DB, &db.RecordingChunk{
			RunID: run.ID, ProbeReady: true, SourceProfile: recordingJSON(profile), AIDispatched: true,
		})
		chunk.AIPayload = recordingJSON(VideoAnalysisWithSessionPayload{SessionID: sid, ProfileID: run.ProfileID, FilePath: chunk.SourceURI})
		Expect(w.DB.Model(&chunk).Update("ai_payload", chunk.AIPayload).Error).To(Succeed())
		prep := testhelpers.CreateChunkMediaPreparation(w.DB, &db.ChunkMediaPreparation{
			RunID: run.ID, ChunkID: chunk.ID, State: "READY",
			ResolvedProfile: recordingJSON(recordingConcatProfile{Width: 64, Height: 64, IncludeAudio: false}),
		})
		run.Manifest = recordingJSON([]db.RecordingMediaManifestEntry{{ChunkID: chunk.ID, SourceGeneration: chunk.SourceGeneration}})
		Expect(w.DB.Model(&run).Update("manifest", run.Manifest).Error).To(Succeed())
		return run, chunk, prep
	}

	expectCoordCreate := func(runID uint, epoch, seq int64, status int) {
		GinkgoHelper()
		taskID := recordingCoordinateTaskID(runID, epoch, seq)
		transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + coordQueue + "/tasks").
			MatchBodyContains(sanitizeCloudTaskID(taskID)).
			Reply(status).BodyString("{}")
	}

	decodeCoordEnvelope := func(req testhelpers.CapturedRequest) CloudTasksTaskEnvelope {
		GinkgoHelper()
		var reqBody cloudtasks.CreateTaskRequest
		Expect(json.Unmarshal(req.Body, &reqBody)).To(Succeed())
		Expect(reqBody.Task.DispatchDeadline).To(Equal("60s"))
		decoded, err := base64.StdEncoding.DecodeString(reqBody.Task.HttpRequest.Body)
		Expect(err).NotTo(HaveOccurred())
		var env CloudTasksTaskEnvelope
		Expect(json.Unmarshal(decoded, &env)).To(Succeed())
		Expect(env.Type).To(Equal(TypeCoordinateRecordingMedia))
		Expect(env.MaxRetry).To(BeZero())
		Expect(env.TimeoutSeconds).To(Equal(int64(60)))
		return env
	}

	post := func(env CloudTasksTaskEnvelope) *httptest.ResponseRecorder {
		GinkgoHelper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/tasks", bytes.NewReader(recordingJSON(env)))
		rec := httptest.NewRecorder()
		w.NewHTTPTaskHandler().ServeHTTP(rec, req)
		return rec
	}

	loadRun := func(id uint) db.RecordingMediaRun {
		GinkgoHelper()
		var run db.RecordingMediaRun
		Expect(w.DB.First(&run, id).Error).To(Succeed())
		return run
	}

	It("fails a missing Redis observation once without repeatedly waking the Cloud coordinator", func() {
		svc, err := cloudtasks.NewService(ctx, option.WithHTTPClient(&http.Client{Transport: transport}))
		Expect(err).NotTo(HaveOccurred())
		oldQueue, oldInspector := w.QueueClient, w.QueueInspector
		DeferCleanup(func() { w.QueueClient, w.QueueInspector = oldQueue, oldInspector })
		w.QueueInspector = nil
		w.QueueClient = NewRoutingQueueClient(nil, svc, CloudTasksConfig{
			EnabledTypes: []string{TypeCoordinateRecordingMedia, TypeVideoAnalysis, TypeChunkAnalysisWithSession},
			QueuePaths: map[string]string{
				TypeCoordinateRecordingMedia: coordQueue,
				TypeVideoAnalysis:            analysisQueue,
				TypeChunkAnalysisWithSession: chunkAIQueue,
			},
			TargetURL: "https://worker.run.app/tasks",
		})
		run, chunk, _ := newSealedRun("READY_FOR_ANALYSIS", true)
		Expect(w.DB.Model(&run).Updates(map[string]any{
			"coordinate_dirty": false, "merged_generation": 15, "merged_object": "merged.mp4",
			"intervals":  recordingJSON([]concatMediaInterval{{FilePath: chunk.SourceURI, Start: 0, End: 10}}),
			"updated_at": time.Now().UTC().Add(-2 * time.Minute),
		}).Error).To(Succeed())
		testhelpers.CreateAnalysisVideoPreparation(w.DB, &db.AnalysisVideoPreparation{
			RunID: run.ID, SourceGeneration: 15, SourceObject: "merged.mp4",
			State: "READY", PresetVersion: RecordingAnalysisPreset, OutputGeneration: 33, OutputObject: "prepared.mp4",
		})
		for range 2 {
			Expect(w.RunRecoverySweep(ctx).Status).To(Equal("ok"))
			latest := loadRun(run.ID)
			Expect(latest.State).To(Equal("FAILED"))
			Expect(latest.FailedStage).To(Equal("redis"))
			Expect(latest.CoordinateDirty).To(BeFalse())
			Expect(latest.DispatchVersion).To(Equal(run.DispatchVersion + 1))
		}
		var history db.AnalysisResult
		Expect(w.DB.Where("session_id = ?", run.SessionID).First(&history).Error).To(Succeed())
		Expect(history.Status).To(Equal("FAILED"))
		Expect(history.Output).To(Equal(redisRecordingFailure))
		var observation db.ChunkAnalysisResult
		Expect(w.DB.Where("session_id = ? AND file_path = ?", run.SessionID, chunk.SourceURI).First(&observation).Error).To(Succeed())
		Expect(observation.Status).To(Equal("FAILED"))
		Expect(transport.Requests()).To(BeEmpty())
	})

	It("closes a lost Redis delivery during capture without sealing the run", func() {
		w.QueueClient = NewRoutingQueueClient(nil, nil, CloudTasksConfig{})
		run := testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
			Version: db.RecordingMediaVersion, State: "RECORDING",
		})
		chunk := testhelpers.CreateRecordingChunk(w.DB, &db.RecordingChunk{
			RunID: run.ID, AIType: TypeChunkAnalysisWithSession, AIDispatched: true,
		})
		Expect(w.recoverRecordingRuns(ctx)).To(Succeed())
		Expect(loadRun(run.ID).State).To(Equal("RECORDING"))
		var observation db.ChunkAnalysisResult
		Expect(w.DB.Where("session_id = ? AND file_path = ?", run.SessionID, chunk.SourceURI).First(&observation).Error).To(Succeed())
		Expect(observation.Status).To(Equal("FAILED"))
		Expect(w.recoverRecordingRuns(ctx)).To(Succeed())
		Expect(transport.Requests()).To(BeEmpty())
	})

	It("does not poll a failed Cloud observation while analysis input is preparing", func() {
		run, chunk, _ := newSealedRun("PREPARING_ANALYSIS", true)
		Expect(w.DB.Model(&run).Updates(map[string]any{
			"coordinate_dirty": false, "merged_generation": 15,
			"merged_object": fmt.Sprintf("videos/%d/%s/merged.mp4", run.ProfileID, run.SessionID),
			"intervals":     recordingJSON([]concatMediaInterval{{FilePath: chunk.SourceURI, Start: 0, End: 10}}),
		}).Error).To(Succeed())
		Expect(w.DB.Model(&chunk).Updates(map[string]any{
			"ai_use_cloud_tasks": true, "ai_execution_backend": "cloud_tasks",
		}).Error).To(Succeed())
		testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{
			ProfileID: run.ProfileID, SessionID: run.SessionID, FilePath: chunk.SourceURI, Status: "FAILED",
		})
		w.maybeMarkCloudCoordinateDirtyForRecovery(ctx, loadRun(run.ID))
		Expect(loadRun(run.ID).CoordinateDirty).To(BeFalse())

		// Simulate a lost wakeup after preparation finished.
		Expect(w.DB.Model(&run).Update("state", "READY_FOR_ANALYSIS").Error).To(Succeed())
		expectCoordCreate(run.ID, 0, 1, http.StatusOK)
		w.recoverRecordingMedia(ctx)
		Expect(transport.Requests()).To(HaveLen(1))
		Expect(post(decodeCoordEnvelope(transport.Requests()[0])).Code).To(Equal(http.StatusOK))
		failed := loadRun(run.ID)
		Expect(failed.State).To(Equal("FAILED"))
		Expect(failed.FailedStage).To(Equal("chunk_analysis"))
		Expect(failed.AnalysisDispatched).To(BeFalse())
	})

	It("deduplicates concurrent kicks and launches the merge Job once from worker_http", func() {
		run, _, _ := newSealedRun("WAITING_PREPARATION", true)
		expectCoordCreate(run.ID, 0, 1, http.StatusOK)

		start := make(chan struct{})
		errs := make(chan error, 4)
		for range 4 {
			go func() {
				<-start
				errs <- DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run.ID)
			}()
		}
		close(start)
		for range 4 {
			Expect(<-errs).To(Succeed())
		}
		Expect(transport.Requests()).To(HaveLen(1))
		env := decodeCoordEnvelope(transport.Requests()[0])

		// Concurrent HTTP deliveries: only one claims and launches jobs.run.
		transport.New("https://run.googleapis.com").Post(mergeJobPath).
			Reply(http.StatusOK).JSON(map[string]string{"name": "operations/merge-1"})
		start = make(chan struct{})
		var mu sync.Mutex
		var codes []int
		for range 2 {
			go func() {
				<-start
				rec := post(env)
				mu.Lock()
				codes = append(codes, rec.Code)
				mu.Unlock()
			}()
		}
		close(start)
		Eventually(func() int {
			mu.Lock()
			defer mu.Unlock()
			return len(codes)
		}).Should(Equal(2))
		Expect(codes).To(ConsistOf(http.StatusOK, http.StatusOK))

		after := loadRun(run.ID)
		Expect(after.State).To(Equal("MERGING"))
		Expect(after.MergeBackend).To(Equal(db.MergeBackendCloudRunJobs))
		Expect(after.MergeJobSlot).To(Equal(1))
		Expect(after.CoordinateExecutionBackend).To(Equal("cloud_tasks"))
		Expect(after.CoordinateLeaseToken).To(BeEmpty())
		Expect(after.CoordinateCheckAt).To(BeNil())
		Expect(after.CoordinateDirty).To(BeFalse())
		Expect(after.DispatchVersion).To(Equal(int64(1)))
		Expect(transport.Requests()).To(HaveLen(2))
		// No Asynq coordinator task was enqueued.
		pending, err := w.QueueInspector.ListPendingTasks("default")
		if !errors.Is(err, asynq.ErrQueueNotFound) {
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(BeEmpty())
		}
	})

	It("separates execution epochs from coordinate sequences, ignores stale deliveries, and preserves mid-claim dirty wakeups", func() {
		run, _, prep := newSealedRun("WAITING_PREPARATION", true)
		Expect(w.DB.Model(&prep).Update("state", "PENDING").Error).To(Succeed())

		// First evaluation finds chunk still pending: exits cleanly without re-enqueueing.
		expectCoordCreate(run.ID, 0, 1, http.StatusOK)
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run.ID)).To(Succeed())
		env1 := decodeCoordEnvelope(transport.Requests()[0])

		// Stale seq/epoch deliveries are ignored before I/O.
		staleEpoch := CloudTasksTaskEnvelope{
			Type:    TypeCoordinateRecordingMedia,
			Payload: json.RawMessage(recordingJSON(recordingCoordinateTask{RunID: run.ID, DispatchVersion: 9, CoordinateSeq: 1})),
		}
		Expect(post(staleEpoch).Code).To(Equal(http.StatusOK))
		staleSeq := CloudTasksTaskEnvelope{
			Type:    TypeCoordinateRecordingMedia,
			Payload: json.RawMessage(recordingJSON(recordingCoordinateTask{RunID: run.ID, DispatchVersion: 0, CoordinateSeq: 99})),
		}
		Expect(post(staleSeq).Code).To(Equal(http.StatusOK))

		Expect(post(env1).Code).To(Equal(http.StatusOK))
		after1 := loadRun(run.ID)
		Expect(after1.State).To(Equal("WAITING_PREPARATION"))
		Expect(after1.CoordinateDirty).To(BeFalse())
		Expect(after1.CoordinateCheckAt).To(BeNil())
		// Only s1 was created plus Redis media:prepare_chunk; no s2 loop.
		Expect(transport.Requests()).To(HaveLen(1))

		// Verify a completion arriving while the coordinator holds its lease preserves
		// coordinate_dirty=true across release and immediately dispatches s2.
		run2, _, prep2 := newSealedRun("WAITING_PREPARATION", true)
		Expect(w.DB.Model(&prep2).Update("state", "PENDING").Error).To(Succeed())
		transport.Reset()
		expectCoordCreate(run2.ID, 0, 1, http.StatusOK)
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run2.ID)).To(Succeed())
		r2Env1 := decodeCoordEnvelope(transport.Requests()[0])
		onCoordCreate = nil
		Expect(w.DB.Callback().Update().Before("gorm:update").Register("test:dirty_mid_claim", func(tx *gorm.DB) {
			if tx.Statement.Table != "recording_media_runs" {
				return
			}
			if dest, ok := tx.Statement.Dest.(map[string]any); ok && dest["coordinate_lease_token"] == "" {
				// Flip prep2 READY and coordinate_dirty=true after coordinateRecordingPreparation
				// commits and before the coordinator releases coordinate_lease_token.
				_ = w.DB.Callback().Update().Remove("test:dirty_mid_claim")
				_ = w.DB.Model(&prep2).Update("state", "READY").Error
				_ = markCloudCoordinateDirtyTx(w.DB, run2.ID)
			}
		})).To(Succeed())
		DeferCleanup(func() { _ = w.DB.Callback().Update().Remove("test:dirty_mid_claim") })
		expectCoordCreate(run2.ID, 0, 2, http.StatusOK)
		Expect(post(r2Env1).Code).To(Equal(http.StatusOK))
		r2After := loadRun(run2.ID)
		Expect(r2After.CoordinateSeq).To(Equal(int64(2)))
		Expect(r2After.CoordinateCheckAt).NotTo(BeNil())
		r2Env2 := decodeCoordEnvelope(transport.Requests()[1])
		transport.New("https://run.googleapis.com").Post(mergeJobPath).
			Reply(http.StatusOK).JSON(map[string]string{"name": "operations/merge-2"})
		Expect(post(r2Env2).Code).To(Equal(http.StatusOK))
		Expect(loadRun(run2.ID).State).To(Equal("MERGING"))
	})

	It("handles ambiguous 502 launches, definite 403 rejections, and 4-slot saturation without spinning", func() {
		// Slot 1: ambiguous 502 keeps slot reserved until start deadline.
		run1, _, _ := newSealedRun("WAITING_PREPARATION", true)
		expectCoordCreate(run1.ID, 0, 1, http.StatusOK)
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run1.ID)).To(Succeed())
		env1 := decodeCoordEnvelope(transport.Requests()[0])
		transport.New("https://run.googleapis.com").Post(mergeJobPath).Reply(http.StatusBadGateway).JSON(map[string]any{"error": map[string]any{"code": 502}})
		Expect(post(env1).Code).To(Equal(http.StatusOK))
		Expect(loadRun(run1.ID).State).To(Equal("MERGING"))
		Expect(loadRun(run1.ID).MergeJobSlot).To(Equal(1))
		Expect(loadRun(run1.ID).CoordinateDirty).To(BeFalse())

		// Slots 2..4: occupied by other runs; run3 saturates and does NOT spin.
		run2 := testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
			Version: db.RecordingMediaVersion, State: "MERGING",
			MergeBackend: db.MergeBackendCloudRunJobs, MergeJobSlot: 2,
		})
		for _, slot := range []int{3, 4} {
			testhelpers.CreateRecordingMediaRun(w.DB, &db.RecordingMediaRun{
				Version: db.RecordingMediaVersion, State: "MERGING",
				MergeBackend: db.MergeBackendCloudRunJobs, MergeJobSlot: slot,
			})
		}
		run3, _, _ := newSealedRun("WAITING_PREPARATION", true)
		expectCoordCreate(run3.ID, 0, 1, http.StatusOK)
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run3.ID)).To(Succeed())
		env3 := decodeCoordEnvelope(transport.Requests()[len(transport.Requests())-1])
		Expect(post(env3).Code).To(Equal(http.StatusOK))
		after3 := loadRun(run3.ID)
		Expect(after3.State).To(Equal("MERGING"))
		Expect(after3.MergeJobSlot).To(BeZero())
		Expect(after3.CoordinateDirty).To(BeFalse())

		// While all 4 slots are full, recovery without MergeJobClient does NOT enqueue a spin task.
		noJobWorker := *w
		noJobWorker.MergeJobClient = nil
		noJobWorker.maybeMarkCloudCoordinateDirtyForRecovery(ctx, after3)
		Expect(loadRun(run3.ID).CoordinateDirty).To(BeFalse())

		// Release slot 2: recovery wakes run3 via Cloud Tasks even with MergeJobClient set,
		// and HTTP coordinator hits definite 403 -> FAILED for manual retry.
		Expect(w.DB.Model(&run2).Update("state", "CANCELLED").Error).To(Succeed())
		reqCountBefore := len(transport.Requests())
		expectCoordCreate(run3.ID, after3.DispatchVersion, 2, http.StatusOK)
		w.recoverRecordingMedia(ctx)
		Expect(transport.Requests()).To(HaveLen(reqCountBefore + 1))
		run3AfterRecovery := loadRun(run3.ID)
		Expect(run3AfterRecovery.CoordinateSeq).To(Equal(int64(2)))
		Expect(run3AfterRecovery.CoordinateCheckAt).NotTo(BeNil())
		env3Retry := decodeCoordEnvelope(transport.Requests()[len(transport.Requests())-1])
		transport.New("https://run.googleapis.com").Post(mergeJobPath).Reply(http.StatusForbidden).JSON(map[string]any{"error": map[string]any{"code": 403}})
		Expect(post(env3Retry).Code).To(Equal(http.StatusOK))
		failed3 := loadRun(run3.ID)
		Expect(failed3.State).To(Equal("FAILED"))
		Expect(failed3.FailedStage).To(Equal("merge"))
		Expect(failed3.MergeJobSlot).To(BeZero())
	})

	DescribeTable("handles ordering inversion between last Cloud chunk AI and analysis video preparation",
		func(prepFirst, chunkFail bool) {
			route(TypeCoordinateRecordingMedia, TypeVideoAnalysis)
			run, chunk, _ := newSealedRun("PREPARING_ANALYSIS", true)
			mergedObject := fmt.Sprintf("videos/%d/%s/merged.mp4", run.ProfileID, run.SessionID)
			run.MergedObject = mergedObject
			run.MergedGeneration = 17
			run.MergedBytes = 1024
			run.Intervals = recordingJSON([]concatMediaInterval{{FilePath: chunk.SourceURI, Start: 0, End: 10}})
			run.Payload = recordingJSON(VideoAnalysisPayload{SessionID: run.SessionID, ProfileID: run.ProfileID})
			expires := time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
			Expect(w.DB.Model(&run).Updates(map[string]any{
				"merged_object": run.MergedObject, "merged_generation": run.MergedGeneration,
				"merged_bytes": run.MergedBytes, "intervals": run.Intervals, "payload": run.Payload,
				"coordinate_dirty": false,
			}).Error).To(Succeed())
			Expect(w.DB.Model(&chunk).Updates(map[string]any{
				"ai_use_cloud_tasks": true, "ai_dispatched": true, "ai_execution_backend": "cloud_tasks", "ai_check_at": expires,
			}).Error).To(Succeed())
			chunk.AIUseCloudTasks, chunk.AIDispatched, chunk.AIExecutionBackend, chunk.AICheckAt = true, true, "cloud_tasks", &expires
			prep := testhelpers.CreateAnalysisVideoPreparation(w.DB, &db.AnalysisVideoPreparation{
				RunID: run.ID, SourceObject: mergedObject, SourceGeneration: 17, PresetVersion: RecordingAnalysisPreset, State: "PENDING",
			})

			finishPrep := func(expectSeq int64) {
				token, err := w.claimRecordingMedia(ctx, run, "analysis_video_preparations", prep.ID, prep.DispatchVersion, "PENDING")
				Expect(err).NotTo(HaveOccurred())
				prep.LeaseToken = token
				prep.OutputObject, prep.OutputGeneration, prep.OutputBytes = mergedObject, 17, 1024
				Expect(w.saveRecordingAnalysisVideo(ctx, run, prep, "READY")).To(Succeed())
				expectCoordCreate(run.ID, 0, expectSeq, http.StatusOK)
				Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run.ID)).To(Succeed())
				env := decodeCoordEnvelope(transport.Requests()[len(transport.Requests())-1])
				Expect(post(env).Code).To(Equal(http.StatusOK))
			}
			finishChunk := func(expectSeq int64) {
				if !chunkFail {
					testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{
						ProfileID: run.ProfileID, SessionID: run.SessionID, FilePath: chunk.SourceURI, Status: "COMPLETED",
					})
				}
				Expect(finishCloudChunkAnalysis(ctx, w.DB, chunk, chunkFail)).To(Succeed())
				expectCoordCreate(run.ID, 0, expectSeq, http.StatusOK)
				w.kickPostMergeRecordingCoordinator(ctx, run.ID)
				env := decodeCoordEnvelope(transport.Requests()[len(transport.Requests())-1])
				Expect(post(env).Code).To(Equal(http.StatusOK))
			}

			if prepFirst {
				finishPrep(1)
				Expect(loadRun(run.ID).State).To(Equal("READY_FOR_ANALYSIS"))
				Expect(loadRun(run.ID).AnalysisDispatched).To(BeFalse())
				if !chunkFail {
					transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + analysisQueue + "/tasks").Reply(http.StatusOK).BodyString("{}")
				}
				finishChunk(2)
			} else {
				finishChunk(1)
				Expect(loadRun(run.ID).State).To(Equal("PREPARING_ANALYSIS"))
				if !chunkFail {
					transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + analysisQueue + "/tasks").Reply(http.StatusOK).BodyString("{}")
				}
				finishPrep(2)
			}

			final := loadRun(run.ID)
			if chunkFail {
				Expect(final.State).To(Equal("FAILED"))
				Expect(final.FailedStage).To(Equal("chunk_analysis"))
				Expect(final.AnalysisDispatched).To(BeFalse())
			} else {
				Expect(final.State).To(Equal(recordingCloudAnalysisState))
				Expect(final.AnalysisDispatched).To(BeTrue())
				Expect(final.ActivityDispatched).To(BeTrue())
			}
		},
		Entry("prep finishes first, chunk succeeds", true, false),
		Entry("prep finishes first, chunk fails", true, true),
		Entry("chunk finishes first, prep succeeds", false, false),
		Entry("chunk fails first, prep finishes later", false, true),
	)

	It("fences archived recordings before dispatch, before claim, and after restore", func() {
		run, _, _ := newSealedRun("WAITING_PREPARATION", true)
		now := time.Now().UTC()
		testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: run.ProfileID, SessionID: run.SessionID, Status: "PENDING", ArchivedAt: &now,
		})
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run.ID)).To(MatchError(db.ErrSessionWorkCancelled))
		Expect(transport.Requests()).To(BeEmpty())
		Expect(dispatchCloudRecordingCoordinate(ctx, w.DB, w.QueueClient, run.ID)).To(Succeed())
		Expect(transport.Requests()).To(BeEmpty())

		// Unarchive does NOT clear automatic_processing_cancelled_at; even if a delivery arrives, it stops.
		run2, _, _ := newSealedRun("WAITING_PREPARATION", true)
		expectCoordCreate(run2.ID, 0, 1, http.StatusOK)
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run2.ID)).To(Succeed())
		env := decodeCoordEnvelope(transport.Requests()[0])
		testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: run2.ProfileID, SessionID: run2.SessionID, Status: "PENDING",
			AutomaticProcessingCancelledAt: &now,
		})
		Expect(post(env).Code).To(Equal(http.StatusOK))
		Expect(loadRun(run2.ID).State).To(Equal("WAITING_PREPARATION"))
		Expect(loadRun(run2.ID).CoordinateExecutionBackend).To(BeEmpty())
	})

	It("keeps Redis-owned runs on Asynq and drains Cloud-owned runs after producer rollback", func() {
		redisRun, _, _ := newSealedRun("WAITING_PREPARATION", false)
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, redisRun.ID)).To(Succeed())
		tasks, err := w.QueueInspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(tasks).To(HaveLen(1))
		Expect(tasks[0].Type).To(Equal(TypeCoordinateRecordingMedia))
		transport.New("https://run.googleapis.com").Post(mergeJobPath).Reply(http.StatusOK).JSON(map[string]string{"name": "operations/merge-redis"})
		Expect(w.HandleCoordinateRecordingMediaTask(ctx, asynq.NewTask(tasks[0].Type, tasks[0].Payload))).To(Succeed())
		Expect(loadRun(redisRun.ID).State).To(Equal("MERGING"))
		Expect(loadRun(redisRun.ID).CoordinateExecutionBackend).To(Equal("redis"))
		Expect(w.QueueInspector.DeleteTask("default", tasks[0].ID)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		transport.Reset()

		// Disable producer routing; sealed Cloud run continues draining on Cloud Tasks and ignores Redis deliveries.
		route()
		cloudRun, _, _ := newSealedRun("WAITING_PREPARATION", true)
		expectCoordCreate(cloudRun.ID, 0, 1, http.StatusOK)
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, cloudRun.ID)).To(Succeed())
		env := decodeCoordEnvelope(transport.Requests()[0])
		Expect(w.HandleCoordinateRecordingMediaTask(ctx, asynq.NewTask(TypeCoordinateRecordingMedia, recordingJSON(recordingMediaTask{RunID: cloudRun.ID})))).To(Succeed())
		Expect(loadRun(cloudRun.ID).CoordinateExecutionBackend).To(BeEmpty())
		transport.New("https://run.googleapis.com").Post(mergeJobPath).Reply(http.StatusOK).JSON(map[string]string{"name": "operations/merge-drain"})
		Expect(post(env).Code).To(Equal(http.StatusOK))
		Expect(loadRun(cloudRun.ID).State).To(Equal("MERGING"))
		Expect(loadRun(cloudRun.ID).CoordinateExecutionBackend).To(Equal("cloud_tasks"))
	})

	stallCoordinatorLookup := func() uint {
		GinkgoHelper()
		run, _, _ := newSealedRun("WAITING_PREPARATION", true)
		expectCoordCreate(run.ID, 0, 1, http.StatusGatewayTimeout)
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run.ID)).To(Succeed())
		Expect(w.DB.Model(&run).UpdateColumn("coordinate_check_at", time.Now().UTC().Add(-time.Second)).Error).To(Succeed())
		taskID := sanitizeCloudTaskID(recordingCoordinateTaskID(run.ID, 0, 1))
		svc := stalledCloudTaskLookup("/v2/" + coordQueue + "/tasks/" + taskID)
		w.QueueClient = NewRoutingQueueClient(redis, svc, CloudTasksConfig{
			QueuePaths: map[string]string{TypeCoordinateRecordingMedia: coordQueue},
		})
		return run.ID
	}

	It("postpones the coordinator check when the task lookup times out", func() {
		runID := stallCoordinatorLookup()

		Expect(w.recoverCloudRecordingCoordinate(ctx)).To(Succeed())

		after := loadRun(runID)
		Expect(after.State).To(Equal("WAITING_PREPARATION"))
		Expect(after.CoordinateCheckAt).To(HaveValue(BeTemporally(">", time.Now())))
	})

	It("recovers an expired Job lease even when a coordinator lookup stalls during a bounded sweep", func() {
		runID := stallCoordinatorLookup()
		merge := createPendingMerge(w.DB)
		Expect(w.DB.Model(&merge).Updates(map[string]any{
			"merge_job_slot":   3,
			"lease_token":      "expired",
			"lease_expires_at": time.Now().UTC().Add(-time.Minute),
		}).Error).To(Succeed())

		sweepCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		Expect(w.recoverRecordingMediaOnce(sweepCtx)).To(Succeed())

		Expect(loadRun(runID).CoordinateCheckAt).To(HaveValue(BeTemporally(">", time.Now())))
		after := loadRun(merge.ID)
		Expect(after.State).To(Equal("FAILED"))
		Expect(after.MergeJobSlot).To(BeZero())
	})

	It("reconciles uncertain CreateTask, definite rejection, and expired coordinator leases", func() {
		// Definite 403 releases check_at while preserving coordinate_dirty=true.
		run1, _, _ := newSealedRun("WAITING_PREPARATION", true)
		expectCoordCreate(run1.ID, 0, 1, http.StatusForbidden)
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run1.ID)).To(HaveOccurred())
		after1 := loadRun(run1.ID)
		Expect(after1.CoordinateCheckAt).To(BeNil())
		Expect(after1.CoordinateDirty).To(BeTrue())

		// Uncertain 504 waits for lookup: 200/503 postpone, 404 clears check_at and marks dirty for s3.
		expectCoordCreate(run1.ID, 0, 2, http.StatusGatewayTimeout)
		Expect(DispatchRecordingMedia(ctx, w.DB, w.QueueClient, run1.ID)).To(Succeed())
		taskID := sanitizeCloudTaskID(recordingCoordinateTaskID(run1.ID, 0, 2))
		for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
			Expect(w.DB.Model(&run1).UpdateColumn("coordinate_check_at", time.Now().UTC().Add(-time.Second)).Error).To(Succeed())
			transport.New("https://cloudtasks.googleapis.com").Get("/v2/" + coordQueue + "/tasks/" + taskID).Reply(status).BodyString("{}")
			Expect(w.recoverCloudRecordingCoordinate(ctx)).To(Succeed())
			Expect(*loadRun(run1.ID).CoordinateCheckAt).To(BeTemporally(">", time.Now()))
		}
		Expect(w.DB.Model(&run1).UpdateColumn("coordinate_check_at", time.Now().UTC().Add(-time.Second)).Error).To(Succeed())
		transport.New("https://cloudtasks.googleapis.com").Get("/v2/" + coordQueue + "/tasks/" + taskID).Reply(http.StatusNotFound).BodyString("{}")
		Expect(w.recoverCloudRecordingCoordinate(ctx)).To(Succeed())
		afterLookup := loadRun(run1.ID)
		Expect(afterLookup.CoordinateCheckAt).To(BeNil())
		Expect(afterLookup.CoordinateDirty).To(BeTrue())

		// Expired claimed coordinator lease recovers idempotently without failing the run.
		past := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
		Expect(w.DB.Model(&run1).UpdateColumns(map[string]any{
			"coordinate_lease_token": "dead-lease", "coordinate_check_at": past, "coordinate_dirty": false,
		}).Error).To(Succeed())
		Expect(w.recoverCloudRecordingCoordinate(ctx)).To(Succeed())
		recovered := loadRun(run1.ID)
		Expect(recovered.State).To(Equal("WAITING_PREPARATION"))
		Expect(recovered.CoordinateLeaseToken).To(BeEmpty())
		Expect(recovered.CoordinateCheckAt).To(BeNil())
		Expect(recovered.CoordinateDirty).To(BeTrue())
	})
})
