package worker

import (
	"context"
	"encoding/json"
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

var _ = Describe("continueRecordingPass2", Ordered, ContinueOnFailure, func() {
	var conn *gorm.DB
	var transport *testhelpers.MockTransport
	var w *Worker

	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		transport = testhelpers.NewMockTransport()
		client := newTestGeminiClient(transport, func(opts *gemini.Options) {
			opts.Model = gemini.ModelCarbon4
		})
		w = NewWorker(conn, nil, "test-bucket", client, nil, zap.NewNop())
		w.GeminiBatchEnabled = true
		w.GeminiBatchTimeout = 5 * time.Minute
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		transport.Reset()
	})

	It("checkpoints an out-of-order model result and polls only the remaining job after restart", func() {
		run := testhelpers.CreateRecordingMediaRun(conn, &db.RecordingMediaRun{
			Version: db.RecordingMediaVersion, State: recordingCloudAnalysisState, MergedGeneration: 51,
			LeaseToken: "mixed-models", LeaseExpiresAt: ptr(time.Now().Add(time.Minute)),
		})
		prep := testhelpers.CreateAnalysisVideoPreparation(conn, &db.AnalysisVideoPreparation{
			RunID: run.ID, State: "READY", SourceGeneration: run.MergedGeneration,
			OutputObject:     fmt.Sprintf("videos/%d/%s/derived/analysis/1/prepared.mp4", run.ProfileID, run.SessionID),
			OutputGeneration: 52, OutputBytes: 1024,
		})
		payload := VideoAnalysisPayload{
			SessionID: run.SessionID, ProfileID: run.ProfileID, WorkoutType: WorkoutTypeWOD,
			MediaRunID: run.ID, AnalysisPreparationID: prep.ID, MediaDispatchVersion: run.DispatchVersion,
			FilePath: "gs://test-bucket/" + prep.OutputObject, SourceGeneration: prep.OutputGeneration,
		}
		ctx, done, err := w.recordingMediaContext(context.Background(), run, "recording_media_runs", run.ID, run.LeaseToken)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(done)
		plan := pass2BatchState{
			Started: time.Now(), NewWOD: true, WorkoutType: WorkoutTypeWOD,
			Upload: &gemini.UploadResult{FileURI: testGeminiBaseURL + "/files/mixed", MIMEType: "video/mp4"},
			Windows: []pass2Window{
				{Seg: Segment{Start: "0:00", End: "0:10", Type: "Unknown"}, ClipEnd: 10 * time.Second, CoreEnd: 10},
				{
					Seg:       Segment{Start: "0:10", End: "0:20", Type: "Row", hasUnknownMovement: true},
					ClipStart: 10 * time.Second, ClipEnd: 20 * time.Second, CoreStart: 10, CoreEnd: 20,
				},
			},
		}
		deliver := func() {
			GinkgoHelper()
			var current db.AnalysisVideoPreparation
			Expect(conn.First(&current, prep.ID).Error).To(Succeed())
			if len(current.Pass2Batch) > 0 {
				saved, err := loadRecordingPass2(current)
				Expect(err).NotTo(HaveOccurred())
				plan = *saved
			}
			err := w.continueRecordingPass2(ctx, payload, &current, &plan, len(current.Pass2Batch) != 0)
			Expect(err).To(BeAssignableToTypeOf(&pass2Handoff{}))
			Expect(transport.Verify()).To(Succeed())
			Expect(plan.Windows[1].Seg.hasUnknownMovement).To(BeTrue())
		}

		running := func(model string) json.RawMessage {
			return json.RawMessage(fmt.Sprintf(`{"name":"batches/%s","metadata":{"state":"JOB_STATE_RUNNING"}}`, model))
		}
		for _, model := range []string{gemini.ModelHelium, gemini.ModelCarbon4} {
			transport.New(testGeminiBaseURL).Post("/v1beta/models/" + model + ":batchGenerateContent").
				Reply(http.StatusOK).JSON(running(model))
		}
		deliver()
		Expect(plan.Jobs).To(HaveLen(2))
		second := plan.Keys[1]

		transport.New(testGeminiBaseURL).Get("/v1beta/batches/" + gemini.ModelCarbon4).
			Reply(http.StatusOK).JSON(json.RawMessage(fmt.Sprintf(`{
				"name":"batches/%s",
				"metadata":{"state":"JOB_STATE_SUCCEEDED","output":{"inlinedResponses":{"inlinedResponses":[
					{"response":{
						"candidates":[{"content":{"parts":[{"text":"second window"}]}}],
						"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"totalTokenCount":120}
					}}
				]}}}
			}`, gemini.ModelCarbon4)))
		for range 2 {
			transport.New(testGeminiBaseURL).Get("/v1beta/batches/" + gemini.ModelHelium).
				Reply(http.StatusOK).JSON(running(gemini.ModelHelium))
			deliver()
			Expect(plan.Jobs).To(HaveLen(1))
			Expect(plan.Jobs[0].Indices).To(Equal([]int{0}))
			var saved db.AnalysisVideoPreparation
			Expect(conn.First(&saved, prep.ID).Error).To(Succeed())
			var checkpoint map[string]string
			Expect(json.Unmarshal(saved.Pass2Checkpoint, &checkpoint)).To(Succeed())
			Expect(checkpoint).To(Equal(map[string]string{second: "second window"}))
		}
		Expect(transport.Requests()).To(HaveLen(5))
		var usages []db.TokenUsage
		Expect(conn.Where("session_id = ? AND task_type = ?", run.SessionID, "video:segment:batch").Find(&usages).Error).To(Succeed())
		Expect(usages).To(HaveLen(1))
		Expect(usages[0].Model).To(Equal(gemini.ModelCarbon4))
	})
})
