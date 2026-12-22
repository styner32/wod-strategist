package worker

import (
	"context"
	"encoding/json"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var _ = Describe("cleanupStoppedPass2Batches", Ordered, ContinueOnFailure, func() {
	var conn *gorm.DB
	var transport *testhelpers.MockTransport
	var w *Worker
	var run db.RecordingMediaRun
	var prep db.AnalysisVideoPreparation

	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		transport = testhelpers.NewMockTransport()
		w = NewWorker(conn, nil, "test-bucket", newTestGeminiClient(transport), nil, zap.NewNop())
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		transport.Reset()
		run = testhelpers.CreateRecordingMediaRun(conn, &db.RecordingMediaRun{
			Version: db.RecordingMediaVersion, State: "CANCELLED",
		})
		state := pass2BatchState{
			Upload: &gemini.UploadResult{FileName: "files/recording", FileURI: testGeminiBaseURL + "/files/recording"},
			Jobs:   []pass2Job{{Name: "batches/live"}, {}},
		}
		prep = testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: run.ID, State: "READY",
			Pass2Batch:      db.NullableJSONDocument(recordingJSON(state)),
			Pass2Checkpoint: recordingJSON(map[string]string{"first": "saved"}),
		})
	})
	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(len(transport.Expectations)))
	})

	mockJob := func(name, state string) {
		transport.New(testGeminiBaseURL).Get("/v1beta/" + name).Reply(http.StatusOK).JSON(map[string]any{
			"name": name, "metadata": map[string]string{"state": state},
		})
	}

	It("keeps the upload and completed windows until a later GET confirms cancellation", func() {
		ctx := context.Background()
		mockJob("batches/live", "JOB_STATE_RUNNING")
		transport.New(testGeminiBaseURL).Post("/v1beta/batches/live:cancel").Reply(http.StatusOK).BodyString("{}")
		Expect(w.cleanupStoppedPass2Batches(ctx)).To(Succeed())
		Expect(w.cleanupStoppedPass2Batches(ctx)).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(2))
		var pending db.AnalysisVideoPreparation
		Expect(conn.First(&pending, prep.ID).Error).To(Succeed())
		Expect(string(pending.Pass2Cleanup)).To(ContainSubstring("batches/live"))
		Expect(pending.NextAttemptAt).NotTo(BeNil())
		Expect(conn.Model(&prep).Update("next_attempt_at", nil).Error).To(Succeed())
		mockJob("batches/live", "JOB_STATE_CANCELLED")
		mockGeminiFileDelete(transport, "files/recording")
		w.cleanupStoppedPass2Batches(ctx)
		var updated db.AnalysisVideoPreparation
		Expect(conn.First(&updated, prep.ID).Error).To(Succeed())
		Expect(updated.Pass2Batch).To(BeNil())
		Expect(updated.Pass2Cleanup).To(BeNil())
		Expect([]byte(updated.Pass2Checkpoint)).To(MatchJSON([]byte(prep.Pass2Checkpoint)))
	})

	It("reports a failed poll and retains the stopped job for the next sweep", func() {
		transport.New(testGeminiBaseURL).Get("/v1beta/batches/live").
			Reply(http.StatusForbidden).BodyString(`{"error":{"code":403,"message":"denied"}}`)
		Expect(w.cleanupStoppedPass2Batches(context.Background())).To(MatchError(ContainSubstring("poll stopped Pass 2 job")))
		var pending db.AnalysisVideoPreparation
		Expect(conn.First(&pending, prep.ID).Error).To(Succeed())
		Expect(string(pending.Pass2Cleanup)).To(ContainSubstring("batches/live"))
	})

	It("cancels siblings despite a failed cancel and leaves a new run's batch intact", func() {
		ctx := context.Background()
		var state pass2BatchState
		Expect(json.Unmarshal(prep.Pass2Batch, &state)).To(Succeed())
		state.Jobs = append(state.Jobs, pass2Job{Name: "batches/sibling"})
		Expect(conn.Model(&prep).Update("pass2_batch", recordingJSON(state)).Error).To(Succeed())
		mockJob("batches/live", "JOB_STATE_RUNNING")
		mockJob("batches/sibling", "JOB_STATE_PENDING")
		transport.New(testGeminiBaseURL).Post("/v1beta/batches/sibling:cancel").Reply(http.StatusOK).BodyString("{}")
		transport.New(testGeminiBaseURL).Post("/v1beta/batches/live:cancel").
			Reply(http.StatusServiceUnavailable).BodyString(`{"error":{"code":503,"message":"busy"}}`)
		Expect(w.cleanupStoppedPass2Batches(ctx)).To(MatchError(ContainSubstring("cancel stopped Pass 2 job")))
		Expect(transport.Verify()).To(Succeed())
		var stopped db.AnalysisVideoPreparation
		Expect(conn.First(&stopped, prep.ID).Error).To(Succeed())
		Expect(stopped.Pass2Batch).To(BeNil())
		Expect(string(stopped.Pass2Cleanup)).To(ContainSubstring("batches/live"))
		Expect(conn.Model(&run).Update("state", "ANALYZING").Error).To(Succeed())
		active := recordingJSON(pass2BatchState{Jobs: []pass2Job{{Name: "batches/new"}}})
		Expect(conn.Model(&prep).Updates(map[string]any{"pass2_batch": active, "next_attempt_at": nil}).Error).To(Succeed())
		mockJob("batches/live", "JOB_STATE_FAILED")
		mockJob("batches/sibling", "JOB_STATE_CANCELLED")
		mockGeminiFileDelete(transport, "files/recording")
		w.cleanupStoppedPass2Batches(ctx)
		var cleaned db.AnalysisVideoPreparation
		Expect(conn.First(&cleaned, prep.ID).Error).To(Succeed())
		Expect(cleaned.Pass2Cleanup).To(BeNil())
		Expect([]byte(cleaned.Pass2Batch)).To(MatchJSON([]byte(active)))
	})

	It("keeps an upload referenced by a published result after the run failed", func() {
		Expect(conn.Model(&run).Update("state", "FAILED").Error).To(Succeed())
		testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
			SessionID: run.SessionID, ProfileID: run.ProfileID, Status: "COMPLETED",
			GeminiFileURI: testGeminiBaseURL + "/files/recording",
		})
		mockJob("batches/live", "JOB_STATE_CANCELLED")
		w.cleanupStoppedPass2Batches(context.Background())
		Expect(transport.Requests()).To(HaveLen(1))
	})

	It("keeps polling an already accepted cancellation without sending another request", func() {
		state := pass2BatchState{Jobs: []pass2Job{{Name: "batches/live", CancelAccepted: true}}}
		Expect(conn.Model(&prep).Update("pass2_batch", recordingJSON(state)).Error).To(Succeed())
		mockJob("batches/live", "JOB_STATE_RUNNING")
		w.cleanupStoppedPass2Batches(context.Background())
		var pending db.AnalysisVideoPreparation
		Expect(conn.First(&pending, prep.ID).Error).To(Succeed())
		Expect(string(pending.Pass2Cleanup)).To(ContainSubstring("batches/live"))
		Expect(pending.NextAttemptAt).NotTo(BeNil())
	})

	It("leaves a restarted analysis in control of the pending batch", func() {
		Expect(conn.Model(&run).Update("state", "ANALYZING").Error).To(Succeed())
		w.cleanupStoppedPass2Batches(context.Background())
		Expect(transport.Requests()).To(BeEmpty())
		var updated db.AnalysisVideoPreparation
		Expect(conn.First(&updated, prep.ID).Error).To(Succeed())
		Expect([]byte(updated.Pass2Batch)).To(MatchJSON([]byte(prep.Pass2Batch)))
	})
})

var _ = Describe("retainPass2CleanupJob", Ordered, ContinueOnFailure, func() {
	var conn *gorm.DB
	var transport *testhelpers.MockTransport
	var w *Worker
	var prep db.AnalysisVideoPreparation
	var payload VideoAnalysisPayload
	job := pass2Job{Name: "batches/late", Model: gemini.ModelHelium, Indices: []int{0}}

	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		transport = testhelpers.NewMockTransport()
		w = NewWorker(conn, nil, "test-bucket", newTestGeminiClient(transport), nil, zap.NewNop())
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		transport.Reset()
		run := testhelpers.CreateRecordingMediaRun(conn, &db.RecordingMediaRun{
			Version: db.RecordingMediaVersion, State: "CANCELLED",
		})
		prep = testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: run.ID, State: "READY", OutputGeneration: 52,
		})
		payload = VideoAnalysisPayload{
			MediaRunID: run.ID, SessionID: run.SessionID, ProfileID: run.ProfileID,
			AnalysisPreparationID: prep.ID, SourceGeneration: prep.OutputGeneration,
		}
	})
	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(len(transport.Expectations)))
	})

	It("retains a late Create acknowledgement once after archive and drains a missing remote job", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		for range 2 {
			Expect(w.retainPass2CleanupJob(ctx, payload, job, nil)).To(Succeed())
		}
		var saved db.AnalysisVideoPreparation
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		Expect(saved.Pass2Batch).To(BeNil())
		var entries []pass2BatchState
		Expect(json.Unmarshal(saved.Pass2Cleanup, &entries)).To(Succeed())
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Jobs).To(Equal([]pass2Job{job}))
		transport.New(testGeminiBaseURL).Get("/v1beta/batches/late").
			Reply(http.StatusNotFound).BodyString(`{"error":{"code":404,"message":"gone"}}`)
		w.cleanupStoppedPass2Batches(context.Background())
		var cleaned db.AnalysisVideoPreparation
		Expect(conn.First(&cleaned, prep.ID).Error).To(Succeed())
		Expect(cleaned.Pass2Cleanup).To(BeNil())
	})

	It("preserves a job already owned by the committed batch", func() {
		active := recordingJSON(pass2BatchState{Jobs: []pass2Job{job}})
		Expect(conn.Model(&prep).Update("pass2_batch", active).Error).To(Succeed())
		w.protectPass2Submission(context.Background(), payload, job, nil, false)
		var saved db.AnalysisVideoPreparation
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		Expect(saved.Pass2Cleanup).To(BeNil())
		Expect([]byte(saved.Pass2Batch)).To(MatchJSON([]byte(active)))
	})

	It("requests cancellation when the DB remains unavailable after a successful Create", func() {
		disconnected := *w
		disconnected.DB = conn.Begin()
		Expect(disconnected.DB.Rollback().Error).To(Succeed())
		transport.New(testGeminiBaseURL).Post("/v1beta/batches/late:cancel").Reply(http.StatusOK).BodyString("{}")
		disconnected.protectPass2Submission(context.Background(), payload, job, nil, false)
	})

	It("ignores an unrelated task or replaced output generation", func() {
		foreign := payload
		foreign.SessionID += "-other"
		Expect(w.retainPass2CleanupJob(context.Background(), foreign, job, nil)).To(Succeed())
		payload.SourceGeneration++
		Expect(w.retainPass2CleanupJob(context.Background(), payload, job, nil)).To(Succeed())
		var saved db.AnalysisVideoPreparation
		Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
		Expect(saved.Pass2Cleanup).To(BeNil())
	})
})
