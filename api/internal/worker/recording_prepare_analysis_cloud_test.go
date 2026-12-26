package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
	"gorm.io/gorm"
)

const (
	testPrepareAnalysisQueueName = "projects/test/locations/asia-northeast3/queues/media-prepare-analysis"
	testPrepareAnalysisQueuePath = "/v2/" + testPrepareAnalysisQueueName + "/tasks"
	testPrepareAnalysisJobName   = "projects/test/locations/asia-northeast3/jobs/media-prepare-analysis"
	testPrepareAnalysisJobPath   = "/v2/" + testPrepareAnalysisJobName + ":run"
	testPrepareCoordQueueName    = "projects/test/locations/asia-northeast3/queues/media-coordinate"
	testPrepareAIQueueName       = "projects/test/locations/asia-northeast3/queues/chunk-analysis"
)

var _ = Describe("Phase 3C media:prepare_analysis routing", Ordered, ContinueOnFailure, func() {
	var conn *gorm.DB
	var w *Worker
	var redisQueue *asynq.Client
	var inspector *asynq.Inspector
	var ctTransport *testhelpers.MockTransport
	var jobTransport *testhelpers.MockTransport
	var gcsTransport *testhelpers.MockTransport
	var onJobLaunch func(*http.Request)
	ctx := context.Background()

	newRouter := func(enabled ...string) *RoutingQueueClient {
		svc, err := cloudtasks.NewService(ctx, option.WithHTTPClient(&http.Client{Transport: ctTransport}))
		Expect(err).NotTo(HaveOccurred())
		return NewRoutingQueueClient(redisQueue, svc, CloudTasksConfig{
			EnabledTypes: enabled,
			QueuePaths: map[string]string{
				TypePrepareAnalysisVideo:     testPrepareAnalysisQueueName,
				TypeCoordinateRecordingMedia: testPrepareCoordQueueName,
				TypeChunkAnalysisWithSession: testPrepareAIQueueName,
			},
			TargetURL:      "https://worker.run.app/tasks",
			ServiceAccount: "run-sa@test.iam.gserviceaccount.com",
		})
	}

	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		redisQueue = testhelpers.NewQueueClient()
		inspector = testhelpers.NewQueueInspector()
		DeferCleanup(redisQueue.Close)
		DeferCleanup(inspector.Close)
		ctTransport = testhelpers.NewMockTransport()
		jobTransport = testhelpers.NewMockTransport()
		gcsTransport = testhelpers.NewMockTransport()
		storage, err := testhelpers.NewStorageClient("test-bucket", gcsTransport)
		Expect(err).NotTo(HaveOccurred())
		w = NewWorker(conn, storage, "test-bucket", nil, nil, zap.NewNop())
		w.QueueInspector = inspector
		w.MergeJobName = testMergeJobName
		w.PrepareAnalysisJobName = testPrepareAnalysisJobName
		w.MergeJobClient = newMergeJobService(roundTripInspector{
			base: jobTransport,
			onRequest: func(req *http.Request) {
				if onJobLaunch != nil {
					onJobLaunch(req)
				}
			},
		})
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		testhelpers.FlushRedis()
		ctTransport.Reset()
		jobTransport.Reset()
		gcsTransport.Reset()
		onJobLaunch = nil
		w.MergeJobEnabled = false
		w.PrepareAnalysisJobEnabled = false
		w.QueueClient = newRouter(TypePrepareAnalysisVideo)
	})

	seedMergedRun := func(bytes int64, coordinateCloud bool) db.RecordingMediaRun {
		run := testhelpers.CreateRecordingMediaRun(conn, &db.RecordingMediaRun{
			Version:                 db.RecordingMediaVersion,
			State:                   "MERGED",
			ManifestHash:            "sealed",
			Manifest:                recordingJSON([]db.RecordingMediaManifestEntry{{ChunkID: 1, SourceGeneration: 101}}),
			Intervals:               recordingJSON([]concatMediaInterval{{FilePath: "gs://test-bucket/chunk.mp4", Start: 0, End: 10}}),
			Payload:                 recordingJSON(VideoAnalysisPayload{WorkoutType: WorkoutTypeWOD}),
			MergedGeneration:        55,
			MergedBytes:             bytes,
			ActivityDispatched:      true,
			CoordinateUseCloudTasks: coordinateCloud,
		})
		mergedObj := fmt.Sprintf("videos/%d/%s/merged.mp4", run.ProfileID, run.SessionID)
		Expect(conn.Model(&run).Update("merged_object", mergedObj).Error).To(Succeed())
		run.MergedObject = mergedObj
		testhelpers.CreateRecordingChunk(conn, &db.RecordingChunk{
			RunID: run.ID, ProfileID: run.ProfileID, SessionID: run.SessionID,
			CaptureOrder: 1, SourceURI: fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk.mp4", run.ProfileID, run.SessionID),
			SourceGeneration: 101, AIDispatched: true, AIUseCloudTasks: true,
			AIPayload: recordingJSON(VideoAnalysisPayload{SessionID: run.SessionID, ProfileID: run.ProfileID}),
		})
		testhelpers.CreateChunkAnalysisResult(conn, &db.ChunkAnalysisResult{
			ProfileID: run.ProfileID, SessionID: run.SessionID,
			FilePath: fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk.mp4", run.ProfileID, run.SessionID),
			Status:   "COMPLETED",
		})
		return run
	}

	seedPreparingJobRun := func(coordinateCloud bool) (db.RecordingMediaRun, db.AnalysisVideoPreparation) {
		run := seedMergedRun(maxAnalysisVideoSizeBytes+1, coordinateCloud)
		Expect(conn.Model(&run).Update("state", "PREPARING_ANALYSIS").Error).To(Succeed())
		run.State = "PREPARING_ANALYSIS"
		now := time.Now().UTC().Add(-time.Second)
		prep := testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: run.ID, Backend: db.MergeBackendCloudRunJobs,
			SourceObject: run.MergedObject, SourceGeneration: run.MergedGeneration,
			PresetVersion: RecordingAnalysisPreset, State: "PENDING",
			DispatchVersion: 0, NextAttemptAt: &now,
		})
		return run, prep
	}

	It("routes small files to Cloud Tasks, executes reuse, and rejects oversized HTTP deliveries", func() {
		run := seedMergedRun(maxAnalysisVideoSizeBytes, true)
		Expect(w.coordinateRecordingAnalysis(ctx, run)).To(Succeed())

		var prep db.AnalysisVideoPreparation
		Expect(conn.Where("run_id = ?", run.ID).First(&prep).Error).To(Succeed())
		Expect(prep.Backend).To(Equal("cloud_tasks"))
		Expect(prep.DispatchVersion).To(Equal(int64(0)))

		p := recordingMediaTask{RunID: run.ID, PreparationID: prep.ID, DispatchVersion: 0}
		taskID := sanitizeCloudTaskID(recordingMediaTaskID(TypePrepareAnalysisVideo, p))
		ctTransport.New("https://cloudtasks.googleapis.com").Post(testPrepareAnalysisQueuePath).
			MatchBodyContains(taskID).Reply(http.StatusOK).JSON(cloudtasks.Task{Name: testPrepareAnalysisQueueName + "/tasks/" + taskID})
		Expect(DispatchRecordingMedia(ctx, conn, w.QueueClient, run.ID)).To(Succeed())
		Expect(ctTransport.Verify()).To(Succeed())

		// Confirm enqueue did not use Redis.
		pending, err := inspector.ListPendingTasks(RecordingSessionQueueName)
		if !errors.Is(err, asynq.ErrQueueNotFound) {
			Expect(err).NotTo(HaveOccurred())
			Expect(pending).To(BeEmpty())
		}

		// Simulate producer rollback: receiver still drains pinned cloud_tasks work
		// and wakes the Cloud coordinator immediately via DispatchRecordingMedia.
		w.QueueClient = newRouter()
		Expect(conn.Model(&run).Update("coordinate_dirty", false).Error).To(Succeed())
		coordTaskID := sanitizeCloudTaskID(recordingCoordinateTaskID(run.ID, run.DispatchVersion, 1))
		ctTransport.New("https://cloudtasks.googleapis.com").Post("/v2/" + testPrepareCoordQueueName + "/tasks").
			MatchBodyContains(coordTaskID).Reply(http.StatusOK).JSON(cloudtasks.Task{Name: testPrepareCoordQueueName + "/tasks/" + coordTaskID})
		Expect(w.handleCloudPrepareAnalysisVideo(ctx, asynq.NewTask(TypePrepareAnalysisVideo, recordingJSON(p)))).To(Succeed())
		Expect(ctTransport.Verify()).To(Succeed())

		Expect(conn.First(&prep, prep.ID).Error).To(Succeed())
		Expect(prep.State).To(Equal("READY"))
		Expect(prep.ExecutionBackend).To(Equal("cloud_tasks"))
		Expect(prep.CloudTaskCheckAt).To(BeNil())
		Expect(prep.OutputObject).To(Equal(run.MergedObject))
		Expect(conn.First(&run, run.ID).Error).To(Succeed())
		Expect(run.State).To(Equal("READY_FOR_ANALYSIS"))
		Expect(run.MergeJobSlot).To(BeZero())
		Expect(run.CoordinateDirty).To(BeTrue())
		Expect(run.CoordinateSeq).To(Equal(int64(1)))
		Expect(run.CoordinateCheckAt).NotTo(BeNil())

		// HTTP > 1000 MiB guard fails without retry.
		oversized := seedMergedRun(maxAnalysisVideoSizeBytes+10, false)
		Expect(conn.Model(&oversized).Update("state", "PREPARING_ANALYSIS").Error).To(Succeed())
		overPrep := testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: oversized.ID, Backend: "cloud_tasks",
			SourceObject: oversized.MergedObject, SourceGeneration: oversized.MergedGeneration,
			PresetVersion: RecordingAnalysisPreset, State: "PENDING",
			CloudTaskCheckAt: ptr(time.Now().UTC().Add(time.Minute)),
		})
		op := recordingMediaTask{RunID: oversized.ID, PreparationID: overPrep.ID, DispatchVersion: 0}
		Expect(w.handleCloudPrepareAnalysisVideo(ctx, asynq.NewTask(TypePrepareAnalysisVideo, recordingJSON(op)))).To(Succeed())
		Expect(conn.First(&overPrep, overPrep.ID).Error).To(Succeed())
		Expect(overPrep.State).To(Equal("FAILED"))
		Expect(conn.First(&oversized, oversized.ID).Error).To(Succeed())
		Expect(oversized.State).To(Equal("FAILED"))
		Expect(oversized.FailedStage).To(Equal("analysis_preparation"))
		Expect(oversized.MergeJobSlot).To(BeZero())
	})

	DescribeTable("reconciles uncertain 504 deliveries by named task lookup", func(lookupCode int, wantState string) {
		run := seedMergedRun(1024, false)
		Expect(conn.Model(&run).Update("state", "PREPARING_ANALYSIS").Error).To(Succeed())
		prep := testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: run.ID, Backend: "cloud_tasks",
			SourceObject: run.MergedObject, SourceGeneration: run.MergedGeneration,
			PresetVersion: RecordingAnalysisPreset, State: "PENDING",
		})
		p := recordingMediaTask{RunID: run.ID, PreparationID: prep.ID, DispatchVersion: 0}
		taskID := sanitizeCloudTaskID(recordingMediaTaskID(TypePrepareAnalysisVideo, p))
		ctTransport.New("https://cloudtasks.googleapis.com").Post(testPrepareAnalysisQueuePath).
			Reply(http.StatusGatewayTimeout).BodyString(`{"error":{"code":504}}`)
		Expect(dispatchCloudPrepareAnalysis(ctx, conn, w.QueueClient, p)).To(Succeed())
		Expect(conn.First(&prep, prep.ID).Error).To(Succeed())
		Expect(prep.State).To(Equal("PENDING"))
		Expect(prep.CloudTaskCheckAt).NotTo(BeNil())

		past := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
		Expect(conn.Model(&prep).Update("cloud_task_check_at", past).Error).To(Succeed())
		ctTransport.New("https://cloudtasks.googleapis.com").Get(testPrepareAnalysisQueuePath + "/" + taskID).
			Reply(lookupCode).BodyString("{}")
		err := w.recoverCloudPrepareAnalysis(ctx)
		if lookupCode == http.StatusForbidden {
			Expect(err).To(MatchError(ContainSubstring("403")))
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(ctTransport.Verify()).To(Succeed())

		Expect(conn.First(&prep, prep.ID).Error).To(Succeed())
		Expect(prep.State).To(Equal(wantState))
		if wantState == "FAILED" {
			Expect(conn.First(&run, run.ID).Error).To(Succeed())
			Expect(run.State).To(Equal("FAILED"))
			Expect(run.FailedStage).To(Equal("analysis_preparation"))
			var analysis db.AnalysisResult
			Expect(conn.Where("session_id = ?", run.SessionID).First(&analysis).Error).To(Succeed())
			Expect(analysis.Status).To(Equal("FAILED"))
		} else {
			Expect(prep.CloudTaskCheckAt).To(HaveValue(BeTemporally(">", time.Now())))
		}
	},
		Entry("existing task postpones check", http.StatusOK, "PENDING"),
		Entry("transient lookup error postpones check", http.StatusServiceUnavailable, "PENDING"),
		Entry("rate limited lookup postpones check", http.StatusTooManyRequests, "PENDING"),
		Entry("denied lookup fails preparation and parent", http.StatusForbidden, "FAILED"),
		Entry("confirmed 404 fails preparation and parent", http.StatusNotFound, "FAILED"),
	)

	It("postpones the analysis preparation check when the task lookup times out", func() {
		run := seedMergedRun(1024, false)
		Expect(conn.Model(&run).Update("state", "PREPARING_ANALYSIS").Error).To(Succeed())
		prep := testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: run.ID, Backend: "cloud_tasks",
			SourceObject: run.MergedObject, SourceGeneration: run.MergedGeneration,
			PresetVersion: RecordingAnalysisPreset, State: "PENDING",
			CloudTaskCheckAt: ptr(time.Now().UTC().Add(-time.Second)),
		})
		p := recordingMediaTask{RunID: run.ID, PreparationID: prep.ID, DispatchVersion: prep.DispatchVersion}
		taskID := sanitizeCloudTaskID(recordingMediaTaskID(TypePrepareAnalysisVideo, p))
		svc := stalledCloudTaskLookup(testPrepareAnalysisQueuePath + "/" + taskID)
		w.QueueClient = NewRoutingQueueClient(redisQueue, svc, CloudTasksConfig{
			QueuePaths: map[string]string{TypePrepareAnalysisVideo: testPrepareAnalysisQueueName},
		})

		Expect(w.recoverCloudPrepareAnalysis(ctx)).To(Succeed())

		Expect(conn.First(&prep, prep.ID).Error).To(Succeed())
		Expect(prep.State).To(Equal("PENDING"))
		Expect(prep.CloudTaskCheckAt).To(HaveValue(BeTemporally(">", time.Now())))
	})

	It("fails immediately on definite 403 Cloud Tasks rejection and honors the archive fence in recovery", func() {
		run := seedMergedRun(1024, false)
		Expect(conn.Model(&run).Update("state", "PREPARING_ANALYSIS").Error).To(Succeed())
		prep := testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: run.ID, Backend: "cloud_tasks",
			SourceObject: run.MergedObject, SourceGeneration: run.MergedGeneration,
			PresetVersion: RecordingAnalysisPreset, State: "PENDING",
		})
		p := recordingMediaTask{RunID: run.ID, PreparationID: prep.ID, DispatchVersion: 0}
		ctTransport.New("https://cloudtasks.googleapis.com").Post(testPrepareAnalysisQueuePath).
			Reply(http.StatusForbidden).BodyString(`{"error":{"code":403}}`)
		Expect(dispatchCloudPrepareAnalysis(ctx, conn, w.QueueClient, p)).To(HaveOccurred())
		Expect(conn.First(&prep, prep.ID).Error).To(Succeed())
		Expect(prep.State).To(Equal("FAILED"))
		Expect(prep.CloudTaskCheckAt).To(BeNil())
		Expect(conn.First(&run, run.ID).Error).To(Succeed())
		Expect(run.State).To(Equal("FAILED"))
		Expect(run.FailedStage).To(Equal("analysis_preparation"))

		// Archived run is cancelled during recovery without calling Cloud Tasks.
		archived := seedMergedRun(1024, false)
		Expect(conn.Model(&archived).Updates(map[string]any{"state": "PREPARING_ANALYSIS", "merge_job_slot": 1}).Error).To(Succeed())
		testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
			ProfileID: archived.ProfileID, SessionID: archived.SessionID, Status: "PENDING",
			ArchivedAt: ptr(time.Now().UTC()),
		})
		testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: archived.ID, Backend: "cloud_tasks",
			SourceObject: archived.MergedObject, SourceGeneration: archived.MergedGeneration,
			PresetVersion: RecordingAnalysisPreset, State: "PENDING",
			CloudTaskCheckAt: ptr(time.Now().UTC().Add(-time.Second)),
		})
		ctTransport.Reset()
		Expect(w.recoverCloudPrepareAnalysis(ctx)).To(Succeed())
		Expect(ctTransport.Requests()).To(BeEmpty())
		Expect(conn.First(&archived, archived.ID).Error).To(Succeed())
		Expect(archived.State).To(Equal("CANCELLED"))
		Expect(archived.MergeJobSlot).To(BeZero())
	})

	It("ignores a stale sweep before and after a manual retry reuses the same Job slot", func() {
		run, prep := seedPreparingJobRun(true)
		stale := run
		Expect(conn.Model(&run).Update("dispatch_version", run.DispatchVersion+1).Error).To(Succeed())
		Expect(conn.Model(&prep).Update("dispatch_version", prep.DispatchVersion+2).Error).To(Succeed())
		Expect(conn.First(&run, run.ID).Error).To(Succeed())
		Expect(conn.First(&prep, prep.ID).Error).To(Succeed())

		// Recovery can read an old parent, then the newly rearmed child.
		Expect(w.dispatchPrepareAnalysisJob(ctx, stale, prep)).To(Succeed())
		Expect(jobTransport.Requests()).To(BeEmpty())
		jobTransport.New("https://run.googleapis.com").Post(testPrepareAnalysisJobPath).
			Reply(http.StatusOK).BodyString("{}")
		Expect(w.dispatchPrepareAnalysisJob(ctx, run, prep)).To(Succeed())
		Expect(jobTransport.Verify()).To(Succeed())
		Expect(conn.First(&run, run.ID).Error).To(Succeed())
		Expect(run.MergeJobSlot).To(Equal(1))

		// Neither an old parent nor a stale deadline can release the new slot.
		stale.MergeJobSlot = run.MergeJobSlot
		Expect(w.dispatchPrepareAnalysisJob(ctx, stale, prep)).To(Succeed())
		Expect(w.dispatchPrepareAnalysisJob(ctx, run, prep)).To(Succeed())
		Expect(conn.First(&run, run.ID).Error).To(Succeed())
		Expect(run.State).To(Equal("PREPARING_ANALYSIS"))
		Expect(run.MergeJobSlot).To(Equal(1))
		Expect(conn.First(&prep, prep.ID).Error).To(Succeed())
		Expect(prep.State).To(Equal("PENDING"))
		Expect(prep.NextAttemptAt).To(HaveValue(BeTemporally(">", time.Now())))
	})

	DescribeTable("publishes an unsent chunk retry while a Job waits for a shared slot", func(stage string, redisOffline bool) {
		for slot := 1; slot <= maxMergeJobSlots; slot++ {
			merging := createPendingMerge(conn)
			Expect(conn.Model(&merging).Updates(map[string]any{
				"merge_job_slot": slot, "next_attempt_at": time.Now().Add(3 * time.Minute),
			}).Error).To(Succeed())
		}
		var run db.RecordingMediaRun
		if stage == "MERGING" {
			run = createPendingMerge(conn)
			testhelpers.CreateRecordingChunk(conn, &db.RecordingChunk{
				RunID: run.ID, ProfileID: run.ProfileID, SessionID: run.SessionID,
				SourceURI: "gs://test-bucket/chunk.mp4", SourceGeneration: 101,
				AIUseCloudTasks: true, AIPayload: recordingJSON(VideoAnalysisPayload{}),
			})
		} else {
			run, _ = seedPreparingJobRun(false)
			Expect(conn.Model(&run).Update("activity_dispatched", false).Error).To(Succeed())
			Expect(conn.Where("session_id = ?", run.SessionID).Delete(&db.ChunkAnalysisResult{}).Error).To(Succeed())
		}
		Expect(conn.Model(&db.RecordingChunk{}).Where("run_id = ?", run.ID).Updates(map[string]any{
			"ai_dispatched": false, "ai_type": TypeChunkAnalysisWithSession,
			"ai_dispatch_version": 2, "ai_attempts": 1, "ai_next_attempt_at": time.Now().Add(-time.Second),
		}).Error).To(Succeed())
		router := newRouter(TypePrepareAnalysisVideo, TypeChunkAnalysisWithSession)
		if redisOffline {
			router.fallback = nil
		}
		w.QueueClient = router
		ctTransport.New("https://cloudtasks.googleapis.com").Post("/v2/" + testPrepareAIQueueName + "/tasks").
			Reply(http.StatusOK).BodyString("{}")
		w.recoverRecordingMedia(ctx)
		w.recoverRecordingMedia(ctx)
		var chunk db.RecordingChunk
		Expect(conn.Where("run_id = ?", run.ID).First(&chunk).Error).To(Succeed())
		Expect(chunk.AIDispatched).To(BeTrue())
		Expect(chunk.AICheckAt).NotTo(BeNil())
		Expect(ctTransport.Verify()).To(Succeed())
		Expect(ctTransport.Requests()).To(HaveLen(1))
		Expect(jobTransport.Requests()).To(BeEmpty())
	},
		Entry("merge", "MERGING", false),
		Entry("analysis preparation", "PREPARING_ANALYSIS", false),
		Entry("Redis coordinator unavailable", "PREPARING_ANALYSIS", true),
	)

	It("routes oversized files to Cloud Run Jobs, shares the 4-slot pool with merges, and wakes cloud coordinator", func() {
		w.PrepareAnalysisJobEnabled = true
		merging := createPendingMerge(conn)
		Expect(conn.Model(&merging).Update("merge_job_slot", 1).Error).To(Succeed())

		run := seedMergedRun(maxAnalysisVideoSizeBytes+1, true)
		jobTransport.New("https://run.googleapis.com").Post(testPrepareAnalysisJobPath).
			Reply(http.StatusOK).JSON(map[string]string{"name": "operations/prep-1"})
		onJobLaunch = func(req *http.Request) {
			var current db.RecordingMediaRun
			Expect(conn.WithContext(req.Context()).First(&current, run.ID).Error).To(Succeed())
			Expect(current.MergeJobSlot).To(Equal(2))
		}
		Expect(w.coordinateRecordingAnalysis(ctx, run)).To(Succeed())
		Expect(jobTransport.Verify()).To(Succeed())
		Expect(jobTransport.Requests()[0].Body).To(MatchJSON(fmt.Sprintf(`{
			"overrides": {"containerOverrides": [{"name": "prepare-analysis", "env": [
				{"name": "PREPARE_ANALYSIS_RUN_ID", "value": "%d"},
				{"name": "PREPARE_ANALYSIS_PREP_ID", "value": "%d"},
				{"name": "PREPARE_ANALYSIS_DISPATCH_VERSION", "value": "0"}
			]}]}
		}`, run.ID, func() uint {
			var p db.AnalysisVideoPreparation
			Expect(conn.Where("run_id = ?", run.ID).First(&p).Error).To(Succeed())
			return p.ID
		}())))

		for _, slot := range []int{3, 4} {
			extra := createPendingMerge(conn)
			Expect(conn.Model(&extra).Update("merge_job_slot", slot).Error).To(Succeed())
		}

		// Fifth run stays unlaunched while slots 1, 3, 4 (MERGING) and 2 (PREPARING_ANALYSIS) are occupied.
		third, thirdPrep := seedPreparingJobRun(true)
		Expect(w.dispatchPrepareAnalysisJob(ctx, third, thirdPrep)).To(Succeed())
		Expect(conn.First(&third, third.ID).Error).To(Succeed())
		Expect(third.MergeJobSlot).To(BeZero())
		Expect(jobTransport.Requests()).To(HaveLen(1))

		// Cloud-coordinated wakeup marks coordinate_dirty=false while full, then true after merge slot clears.
		w.maybeMarkCloudCoordinateDirtyForRecovery(ctx, third)
		Expect(conn.First(&third, third.ID).Error).To(Succeed())
		Expect(third.CoordinateDirty).To(BeFalse())

		Expect(conn.Model(&merging).Update("state", "CANCELLED").Error).To(Succeed())
		w.maybeMarkCloudCoordinateDirtyForRecovery(ctx, third)
		Expect(conn.First(&third, third.ID).Error).To(Succeed())
		Expect(third.CoordinateDirty).To(BeTrue())
	})

	It("handles ambiguous 502 and definite 403 Job launches and reuses verified artifacts at dispatch_version=0", func() {
		// Ambiguous 502 waits for start deadline, then fences late RunPrepareAnalysisJob.
		ambig, ambigPrep := seedPreparingJobRun(false)
		jobTransport.New("https://run.googleapis.com").Post(testPrepareAnalysisJobPath).
			Reply(http.StatusBadGateway).BodyString(`{"error":{"code":502}}`)
		Expect(w.dispatchPrepareAnalysisJob(ctx, ambig, ambigPrep)).To(Succeed())
		Expect(conn.First(&ambig, ambig.ID).Error).To(Succeed())
		Expect(ambig.MergeJobSlot).To(Equal(1))
		Expect(conn.Model(&ambigPrep).Update("next_attempt_at", time.Now().Add(-time.Second)).Error).To(Succeed())
		Expect(w.RunPrepareAnalysisJob(ctx, ambig.ID, ambigPrep.ID, 0)).To(Succeed())
		w.recoverRecordingMedia(ctx)
		Expect(conn.First(&ambig, ambig.ID).Error).To(Succeed())
		Expect(ambig.State).To(Equal("FAILED"))
		Expect(ambig.FailedStage).To(Equal("analysis_preparation"))
		Expect(ambig.MergeJobSlot).To(BeZero())

		// Definite 403 fails immediately and frees slot.
		denied, deniedPrep := seedPreparingJobRun(false)
		jobTransport.New("https://run.googleapis.com").Post(testPrepareAnalysisJobPath).
			Reply(http.StatusForbidden).BodyString(`{"error":{"code":403}}`)
		Expect(w.dispatchPrepareAnalysisJob(ctx, denied, deniedPrep)).To(Succeed())
		Expect(conn.First(&denied, denied.ID).Error).To(Succeed())
		Expect(denied.State).To(Equal("FAILED"))
		Expect(denied.MergeJobSlot).To(BeZero())

		// Reusable verified encode completes RunPrepareAnalysisJob with dispatch_version=0.
		reuse, reusePrep := seedPreparingJobRun(true)
		derived := recordingAnalysisPrefix(reuse, reusePrep.ID) + "encoded.mp4"
		Expect(conn.Model(&reuse).Update("merge_job_slot", 1).Error).To(Succeed())
		Expect(conn.Model(&reusePrep).Updates(map[string]any{
			"output_object": derived, "output_generation": 77, "output_bytes": 4096,
			"next_attempt_at": time.Now().UTC().Add(5 * time.Minute),
		}).Error).To(Succeed())
		gcsTransport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/test-bucket/o/" + url.PathEscape(derived)).
			Reply(http.StatusOK).JSON(map[string]any{"name": derived, "generation": "77", "size": "4096"})
		Expect(w.RunPrepareAnalysisJob(ctx, reuse.ID, reusePrep.ID, 0)).To(Succeed())
		Expect(gcsTransport.Verify()).To(Succeed())
		Expect(conn.First(&reusePrep, reusePrep.ID).Error).To(Succeed())
		Expect(reusePrep.State).To(Equal("READY"))
		Expect(reusePrep.ExecutionBackend).To(Equal(db.MergeBackendCloudRunJobs))
		Expect(conn.First(&reuse, reuse.ID).Error).To(Succeed())
		Expect(reuse.State).To(Equal("READY_FOR_ANALYSIS"))
		Expect(reuse.MergeJobSlot).To(BeZero())
		Expect(reuse.CoordinateDirty).To(BeTrue())
	})

	It("keeps Redis rows isolated from Cloud Tasks and Job receivers", func() {
		run := seedMergedRun(1024, false)
		Expect(conn.Model(&run).Update("state", "PREPARING_ANALYSIS").Error).To(Succeed())
		prep := testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: run.ID, Backend: "",
			SourceObject: run.MergedObject, SourceGeneration: run.MergedGeneration,
			PresetVersion: RecordingAnalysisPreset, State: "PENDING",
		})
		p := recordingMediaTask{RunID: run.ID, PreparationID: prep.ID, DispatchVersion: 0}
		// HTTP handler ignores legacy Redis row.
		Expect(w.handleCloudPrepareAnalysisVideo(ctx, asynq.NewTask(TypePrepareAnalysisVideo, recordingJSON(p)))).To(Succeed())
		Expect(conn.First(&prep, prep.ID).Error).To(Succeed())
		Expect(prep.State).To(Equal("PENDING"))
		// Asynq handler executes legacy Redis row even while Cloud Tasks flag is enabled.
		Expect(w.HandlePrepareAnalysisVideoTask(ctx, asynq.NewTask(TypePrepareAnalysisVideo, recordingJSON(p)))).To(Succeed())
		Expect(conn.First(&prep, prep.ID).Error).To(Succeed())
		Expect(prep.State).To(Equal("READY"))
		Expect(prep.ExecutionBackend).To(Equal(db.MergeBackendRedis))
		// Job rows are ignored by Redis handler.
		jobRun, jobPrep := seedPreparingJobRun(false)
		Expect(w.HandlePrepareAnalysisVideoTask(ctx, asynq.NewTask(TypePrepareAnalysisVideo, recordingJSON(recordingMediaTask{RunID: jobRun.ID, PreparationID: jobPrep.ID, DispatchVersion: 0})))).To(Succeed())
		Expect(conn.First(&jobPrep, jobPrep.ID).Error).To(Succeed())
		Expect(jobPrep.State).To(Equal("PENDING"))
		// DispatchRecordingMedia enqueues only Redis rows to Asynq even when media:prepare_analysis is enabled.
		redisRun := seedMergedRun(1024, false)
		Expect(conn.Model(&redisRun).Update("state", "PREPARING_ANALYSIS").Error).To(Succeed())
		redisPrep := testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: redisRun.ID, Backend: db.MergeBackendRedis,
			SourceObject: redisRun.MergedObject, SourceGeneration: redisRun.MergedGeneration,
			PresetVersion: RecordingAnalysisPreset, State: "PENDING",
		})
		Expect(DispatchRecordingMedia(ctx, conn, w.QueueClient, redisRun.ID)).To(Succeed())
		pending, err := inspector.ListPendingTasks(RecordingSessionQueueName)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(1))
		var got recordingMediaTask
		Expect(json.Unmarshal(pending[0].Payload, &got)).To(Succeed())
		Expect(got.PreparationID).To(Equal(redisPrep.ID))
	})
})
