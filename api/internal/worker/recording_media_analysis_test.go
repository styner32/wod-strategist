package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var _ = Describe("Recording media analysis admission and recovery", Ordered, func() {
	var database *gorm.DB
	var transport *testhelpers.MockTransport
	var w *Worker
	ctx := context.Background()

	BeforeAll(func() {
		database = ensureWorkerTestDB()
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(database)
		transport = testhelpers.NewTaskTransport()
		storageClient, err := testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		geminiClient, err := gemini.NewClientWithOptions(ctx, zap.NewNop(), gemini.Options{
			APIKey: "test-key", BaseURL: "https://generativelanguage.googleapis.com",
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())
		w = NewWorker(database, storageClient, "test-bucket", geminiClient, newTestTaskClient(transport), zap.NewNop())
	})
	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
		// These admission/recovery paths must stop before any download or paid request.
		for _, request := range transport.Requests() {
			Expect(request.URL).NotTo(ContainSubstring("generativelanguage.googleapis.com"))
			Expect(request.URL).NotTo(ContainSubstring("storage.googleapis.com"))
		}
	})

	preparedRun := func(state string) (db.RecordingMediaRun, db.AnalysisVideoPreparation, VideoAnalysisPayload) {
		profile := testhelpers.CreateProfile(database, &db.Profile{})
		const sid = "WOD-20261103-01JRECORDINGANALYSIS000000"
		merged := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, sid)
		run := testhelpers.CreateRecordingMediaRun(database, &db.RecordingMediaRun{
			ProfileID: profile.ID, SessionID: sid, Version: db.RecordingMediaVersion,
			State: state, MergedObject: merged, MergedGeneration: 51, MergedBytes: 1024,
			AnalysisDispatched: true, Payload: recordingJSON(VideoAnalysisPayload{SessionID: sid, ProfileID: profile.ID}),
			VideoAnalysisCheckAt: ptr(time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)),
		})
		prep := testhelpers.CreateAnalysisVideoPreparation(database, &db.AnalysisVideoPreparation{
			RunID: run.ID, SourceObject: merged, SourceGeneration: run.MergedGeneration,
			PresetVersion: RecordingAnalysisPreset, State: "READY",
			OutputObject:     fmt.Sprintf("videos/%d/%s/derived/analysis/%d/prepared.mp4", profile.ID, sid, run.ID),
			OutputGeneration: 52, OutputBytes: 512,
		})
		payload := VideoAnalysisPayload{
			SessionID: sid, ProfileID: profile.ID, WorkoutType: WorkoutTypeWOD,
			MediaRunID: run.ID, AnalysisPreparationID: prep.ID, MediaDispatchVersion: run.DispatchVersion,
			FilePath: "gs://test-bucket/" + prep.OutputObject, SourceGeneration: prep.OutputGeneration,
		}
		return run, prep, payload
	}

	It("ignores a duplicate delivery after the recording analysis run has completed", func() {
		run, _, payload := preparedRun("COMPLETED")
		Expect(w.handleCloudRecordingAnalysis(ctx, makeVideoAnalysisTask(payload))).To(Succeed())
		var current db.RecordingMediaRun
		Expect(database.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal("COMPLETED"))
		Expect(current.AnalysisAttempts).To(BeZero())
		Expect(current.LeaseToken).To(BeEmpty())
	})

	It("recovers only a poll when the first worker exits after reserving a batch", func() {
		run, prep, payload := preparedRun(recordingCloudAnalysisState)
		const token = "initial-analysis"
		Expect(database.Model(&run).Updates(map[string]any{
			"lease_token": token, "lease_expires_at": time.Now().Add(time.Minute),
		}).Error).To(Succeed())
		guarded, done, err := w.recordingMediaContext(ctx, run, "recording_media_runs", run.ID, token)
		Expect(err).NotTo(HaveOccurred())
		plan := &pass2BatchState{Jobs: []pass2Job{{Deadline: time.Now().Add(time.Minute)}}}
		err = w.scopedSessionWorker(guarded).savePass2Batch(guarded, payload, &prep, plan, nil)
		done()
		Expect(err).NotTo(HaveOccurred())

		// The worker died before it could schedule a poll or advance the dispatch version.
		Expect(database.Model(&run).Update("lease_expires_at", time.Now().Add(-time.Minute)).Error).To(Succeed())
		var current db.RecordingMediaRun
		Expect(database.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal(recordingCloudPollState))
		Expect(current.NextAttemptAt).To(BeNil())
		Expect(current.DispatchVersion).To(Equal(payload.MediaDispatchVersion))
		Expect(w.recoverRecordingVideoAnalysis(ctx, current)).To(Succeed())
		Expect(testhelpers.CloudTaskRequests(transport)).To(ConsistOf(HaveField("Type", TypeRecordingPass2Poll)))
	})

	DescribeTable("recovers an expired finalizer without another synthesis", func(published bool, expected string) {
		run, prep, _ := preparedRun(recordingCloudFinalizeState)
		if published {
			testhelpers.CreateAnalysisResult(database, &db.AnalysisResult{
				SessionID: run.SessionID, ProfileID: run.ProfileID, Status: "COMPLETED", Output: "already published",
			})
		} else {
			Expect(database.Model(&prep).Update("pass2_batch", recordingJSON(pass2BatchState{})).Error).To(Succeed())
		}
		Expect(database.Model(&run).Updates(map[string]any{
			"lease_token": "lost-finalizer", "lease_expires_at": time.Now().Add(-time.Minute),
		}).Error).To(Succeed())
		Expect(database.First(&run, run.ID).Error).To(Succeed())
		Expect(w.recoverRecordingVideoAnalysis(ctx, run)).To(Succeed())
		var current db.RecordingMediaRun
		Expect(database.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal(expected))
		Expect(current.LeaseToken).To(BeEmpty())
		var history db.AnalysisResult
		Expect(database.Where("session_id = ?", run.SessionID).First(&history).Error).To(Succeed())
		Expect(history.Status).To(Equal(expected))
		if published {
			Expect(history.Output).To(Equal("already published"))
		}
	}, Entry("repairs a committed result", true, "COMPLETED"),
		Entry("requires manual retry for an uncertain result", false, "FAILED"))

	It("preserves a pre-split batch for manual restart when retiring its legacy delivery", func() {
		run, prep, _ := preparedRun(recordingLegacyBatchState)
		Expect(database.Model(&prep).Update("pass2_batch", recordingJSON(pass2BatchState{})).Error).To(Succeed())
		Expect(w.recoverRecordingRun(ctx, run)).To(Succeed())
		Expect(database.First(&run, run.ID).Error).To(Succeed())
		Expect(run.State).To(Equal("FAILED"))
		Expect(run.FailedStage).To(Equal("redis"))
		Expect(database.First(&prep, prep.ID).Error).To(Succeed())
		Expect(prep.Pass2Batch).NotTo(BeEmpty())
		Expect(testhelpers.CloudTaskRequests(transport)).To(BeEmpty())
	})

	It("publishes a history failure when missing AI deliveries exhaust their attempt budget", func() {
		run, _, _ := preparedRun(recordingCloudAnalysisState)
		run.AnalysisAttempts = recordingMediaMaxAttempts
		Expect(database.Model(&run).Update("analysis_attempts", run.AnalysisAttempts).Error).To(Succeed())
		Expect(w.recoverRecordingVideoAnalysis(ctx, run)).To(Succeed())
		var current db.RecordingMediaRun
		Expect(database.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal("FAILED"))
		Expect(current.FailedStage).To(Equal("analysis"))
		var history db.AnalysisResult
		Expect(database.Where("profile_id = ? AND session_id = ?", run.ProfileID, run.SessionID).First(&history).Error).To(Succeed())
		Expect(history.Status).To(Equal("FAILED"))
		Expect(history.AvailableVideos).To(ContainElement("merged"))
	})

	It("repairs a lost completion checkpoint before a retry can call Gemini again", func() {
		run, _, payload := preparedRun(recordingCloudAnalysisState)
		expired := time.Now().UTC().Add(-time.Minute)
		Expect(database.Model(&run).Updates(map[string]any{
			"analysis_attempts": 1, "lease_token": "previous-attempt", "lease_expires_at": expired,
		}).Error).To(Succeed())
		testhelpers.CreateAnalysisResult(database, &db.AnalysisResult{
			SessionID: run.SessionID, ProfileID: run.ProfileID, Status: "COMPLETED", Output: "already published",
		})
		Expect(w.handleCloudRecordingAnalysis(WithRetryCount(ctx, 1), makeVideoAnalysisTask(payload))).To(Succeed())
		var current db.RecordingMediaRun
		Expect(database.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal("COMPLETED"))
		Expect(current.AnalysisAttempts).To(Equal(1))
		Expect(current.LeaseToken).To(BeEmpty())
		Expect(current.LeaseExpiresAt).To(BeNil())
	})

	It("rejects a delivery for a different prepared source generation before claiming an attempt", func() {
		run, _, payload := preparedRun(recordingCloudAnalysisState)
		payload.SourceGeneration++
		err := w.handleCloudRecordingAnalysis(ctx, makeVideoAnalysisTask(payload))
		Expect(errors.Is(err, ErrSkipRetry)).To(BeTrue())
		Expect(err).To(MatchError(ContainSubstring("does not match prepared generation")))
		var current db.RecordingMediaRun
		Expect(database.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal(recordingCloudAnalysisState))
		Expect(current.AnalysisAttempts).To(BeZero())
		Expect(current.LeaseToken).To(BeEmpty())
	})

	It("ignores an older dispatch epoch even after repeated deliveries", func() {
		run, _, payload := preparedRun(recordingCloudAnalysisState)
		Expect(database.Model(&run).Update("dispatch_version", 2).Error).To(Succeed())
		payload.MediaDispatchVersion = 1
		Expect(w.handleCloudRecordingAnalysis(WithRetryCount(ctx, 3), makeVideoAnalysisTask(payload))).To(Succeed())
		var current db.RecordingMediaRun
		Expect(database.First(&current, run.ID).Error).To(Succeed())
		Expect(current.State).To(Equal(recordingCloudAnalysisState))
		Expect(current.DispatchVersion).To(Equal(int64(2)))
		Expect(current.AnalysisAttempts).To(BeZero())
		Expect(current.LeaseToken).To(BeEmpty())
	})

	DescribeTable("fences automatic publication after its media lease becomes stale without archive", func(replaceToken bool) {
		run := testhelpers.CreateRecordingMediaRun(database, &db.RecordingMediaRun{
			Version: db.RecordingMediaVersion, State: "MERGING", MergeBackend: db.MergeBackendCloudRunJobs, MergeJobSlot: 1, NextAttemptAt: ptr(time.Now().Add(time.Minute)),
		})
		token, err := w.claimRecordingMedia(ctx, run, "recording_media_runs", run.ID, run.DispatchVersion, "MERGING")
		Expect(err).NotTo(HaveOccurred())
		workCtx, done, err := w.recordingMediaContext(ctx, run, "recording_media_runs", run.ID, token)
		Expect(err).NotTo(HaveOccurred())
		defer done()
		if replaceToken {
			Expect(database.Model(&run).Update("lease_token", "replacement-attempt").Error).To(Succeed())
		} else {
			Expect(database.Model(&run).Update("lease_expires_at", time.Now().UTC().Add(-time.Minute)).Error).To(Succeed())
		}
		published := false
		err = w.scopedSessionWorker(workCtx).withSessionPublication(workCtx, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
			published = true
			return tx.Model(&db.RecordingMediaRun{}).Where("id = ?", run.ID).Update("safe_error", "stale publication").Error
		})
		Expect(err).To(MatchError(db.ErrSessionWorkCancelled))
		Expect(published).To(BeFalse())
		var current db.RecordingMediaRun
		Expect(database.First(&current, run.ID).Error).To(Succeed())
		Expect(current.SafeError).To(BeEmpty())
		Expect(current.State).To(Equal("MERGING"))
	}, Entry("superseded token", true), Entry("expired token", false))

	It("checks a publication lease on the existing transaction without borrowing another connection", func() {
		run, _, _ := preparedRun("MERGING")
		Expect(database.Model(&run).Updates(map[string]any{"merge_backend": db.MergeBackendCloudRunJobs, "merge_job_slot": 1, "next_attempt_at": time.Now().Add(time.Minute)}).Error).To(Succeed())
		sqlDB, err := database.DB()
		Expect(err).NotTo(HaveOccurred())
		previousLimit := sqlDB.Stats().MaxOpenConnections
		sqlDB.SetMaxOpenConns(1)
		DeferCleanup(sqlDB.SetMaxOpenConns, previousLimit)
		limited, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		token, err := w.claimRecordingMedia(limited, run, "recording_media_runs", run.ID, run.DispatchVersion, "MERGING")
		Expect(err).NotTo(HaveOccurred())
		guarded, done, err := w.recordingMediaContext(limited, run, "recording_media_runs", run.ID, token)
		Expect(err).NotTo(HaveOccurred())
		defer done()
		called := false
		Expect(w.scopedSessionWorker(guarded).withSessionPublication(guarded, run.ProfileID, run.SessionID, func(tx *gorm.DB) error {
			called = true
			return tx.Model(&run).Update("safe_error", "lease checked").Error
		})).To(Succeed())
		Expect(called).To(BeTrue())
	})
})
