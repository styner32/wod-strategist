package worker

import (
	"context"
	"encoding/json"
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

var _ = Describe("observePass2Windows", Ordered, ContinueOnFailure, func() {
	var database *gorm.DB
	var transport *testhelpers.MockTransport
	var w *Worker
	var ctx context.Context
	var payload VideoAnalysisPayload
	var upload *gemini.UploadResult
	windows := []pass2Window{
		{Seg: Segment{Start: "0:00", End: "0:10", Type: "Squat"}, ClipEnd: 10 * time.Second, CoreEnd: 10},
		{Seg: Segment{Start: "0:10", End: "0:20", Type: "Burpee"}, ClipStart: 10 * time.Second, ClipEnd: 20 * time.Second, CoreStart: 10, CoreEnd: 20},
	}

	BeforeAll(func() {
		database = ensureWorkerTestDB()
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(database)
		transport = testhelpers.NewMockTransport()
		w = NewWorker(database, nil, "test-bucket", newTestGeminiClient(transport), nil, zap.NewNop())
		run := testhelpers.CreateRecordingMediaRun(database, &db.RecordingMediaRun{
			Version: db.RecordingMediaVersion, State: "ANALYZING", MergedGeneration: 51,
			LeaseToken: "first-attempt", LeaseExpiresAt: ptr(time.Now().Add(time.Minute)),
		})
		prep := testhelpers.CreateAnalysisVideoPreparation(database, &db.AnalysisVideoPreparation{
			RunID: run.ID, State: "READY", SourceGeneration: run.MergedGeneration,
			OutputObject: "derived/analysis/input.mp4", OutputGeneration: 52, OutputBytes: 1024,
		})
		payload = VideoAnalysisPayload{
			SessionID: run.SessionID, ProfileID: run.ProfileID, WorkoutType: WorkoutTypeWarmup,
			MediaRunID: run.ID, AnalysisPreparationID: prep.ID, MediaDispatchVersion: run.DispatchVersion,
			FilePath: "gs://test-bucket/" + prep.OutputObject, SourceGeneration: prep.OutputGeneration,
		}
		upload = &gemini.UploadResult{FileURI: testGeminiBaseURL + "/files/first", MIMEType: "video/mp4"}

		guarded, done, err := w.recordingMediaContext(context.Background(), run, "recording_media_runs", run.ID, run.LeaseToken)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(done)
		ctx = guarded
	})
	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
	})

	readCheckpoint := func() db.JSONDocument {
		var prep db.AnalysisVideoPreparation
		Expect(database.First(&prep, payload.AnalysisPreparationID).Error).To(Succeed())
		return prep.Pass2Checkpoint
	}

	It("reuses a completed window after re-upload, preserves order and clears only on publication", func() {
		mockGeminiTextSuccess(transport, "second")
		first, err := w.observePass2Windows(ctx, payload, upload, windows[1:], false, readCheckpoint())
		Expect(err).NotTo(HaveOccurred())
		Expect(first.results[0].Analysis).To(Equal("second"))

		upload.FileURI = testGeminiBaseURL + "/files/reuploaded"
		mockGeminiTextSuccess(transport, "first")
		resumed, err := w.observePass2Windows(ctx, payload, upload, windows, false, readCheckpoint())
		Expect(err).NotTo(HaveOccurred())
		Expect(resumed.calls).To(Equal(1))
		Expect(resumed.reused).To(Equal(1))
		Expect(resumed.results[0].Analysis).To(Equal("first"))
		Expect(resumed.results[1].Analysis).To(Equal("second"))
		Expect(transport.Requests()).To(HaveLen(2))

		var saved map[string]string
		beforePublish := readCheckpoint()
		Expect(json.Unmarshal(beforePublish, &saved)).To(Succeed())
		Expect(saved).To(HaveLen(2))

		// Force a conflict after the checkpoint clear inside the publication transaction.
		existing := testhelpers.CreateAnalysisResult(database, &db.AnalysisResult{ProfileID: payload.ProfileID, SessionID: "existing-session"})
		result := &db.AnalysisResult{ProfileID: payload.ProfileID, SessionID: payload.SessionID, Status: "COMPLETED", Output: "published"}
		result.ID = existing.ID
		Expect(w.persistVideoAnalysisCompleted(ctx, payload, result)).To(HaveOccurred())
		Expect(readCheckpoint()).To(Equal(beforePublish))
		result.ID = 0
		Expect(w.persistVideoAnalysisCompleted(ctx, payload, result)).To(Succeed())
		Expect([]byte(readCheckpoint())).To(MatchJSON("{}"))
	})

	It("merges concurrent model batches and skips both when the delivery resumes", func() {
		payload.WorkoutType = WorkoutTypeWOD
		w.GeminiBatchEnabled = true
		w.GeminiClient = newTestGeminiClient(transport, func(opts *gemini.Options) {
			opts.Model = gemini.ModelCarbon4
		})
		mixed := []pass2Window{windows[0], windows[1]}
		mixed[0].Seg.Type = "Unknown"
		for _, model := range []string{gemini.ModelHelium, gemini.ModelCarbon4} {
			transport.New(testGeminiBaseURL).
				Post("/v1beta/models/" + model + ":batchGenerateContent").
				Reply(http.StatusOK).
				JSON(json.RawMessage(fmt.Sprintf(`{
					"name": "batches/%s",
					"metadata": {
						"state": "JOB_STATE_SUCCEEDED",
						"output": {"inlinedResponses": {"inlinedResponses": [
							{"response": {"candidates": [{"content": {"parts": [{"text": %q}]}}]}}
						]}}
					}
				}`, model, model)))
		}
		first, err := w.observePass2Windows(ctx, payload, upload, mixed, true, readCheckpoint())
		Expect(err).NotTo(HaveOccurred())
		Expect(first.calls).To(Equal(2))
		resumed, err := w.observePass2Windows(ctx, payload, upload, mixed, true, readCheckpoint())
		Expect(err).NotTo(HaveOccurred())
		Expect(resumed.calls).To(BeZero())
		Expect(resumed.reused).To(Equal(2))
		Expect(resumed.results[0].Analysis).To(Equal(gemini.ModelHelium))
		Expect(resumed.results[1].Analysis).To(Equal(gemini.ModelCarbon4))
		Expect(transport.Requests()).To(HaveLen(2))
	})

	It("saves only successful observations after interruption and rejects a superseded lease", func() {
		items := []preparedPass2Window{{index: 0, checkpointKey: "a"}, {index: 1, checkpointKey: "b"}}
		results := []gemini.BatchSegmentResult{{Analysis: "completed"}, {Analysis: "partial", Err: context.Canceled}}
		interrupted, cancel := context.WithCancel(ctx)
		cancel()
		Expect(w.checkpointPass2Windows(interrupted, payload, items, results)).To(Succeed())
		Expect([]byte(readCheckpoint())).To(MatchJSON(`{"a":"completed"}`))

		Expect(database.Model(&db.RecordingMediaRun{}).Where("id = ?", payload.MediaRunID).
			Update("lease_token", "next-attempt").Error).To(Succeed())
		results[1] = gemini.BatchSegmentResult{Analysis: "late"}
		err := w.checkpointPass2Windows(interrupted, payload, items, results)
		Expect(errors.Is(err, db.ErrSessionWorkCancelled)).To(BeTrue())
		Expect([]byte(readCheckpoint())).To(MatchJSON(`{"a":"completed"}`))
	})
})

var _ = Describe("pass2WindowKey", func() {
	It("requires the same generation, interval, model settings, prompt and tracking images", func() {
		p := VideoAnalysisPayload{FilePath: "gs://bucket/prepared.mp4", SourceGeneration: 52}
		win := pass2Window{ClipEnd: 10 * time.Second, CoreEnd: 10}
		item := preparedPass2Window{
			model:   gemini.ModelHelium,
			request: gemini.BatchSegmentRequest{FPS: 5, Prompt: "observe", Images: [][]byte{{1}}},
		}
		key := pass2WindowKey(p, win, item, "HIGH")
		Expect(pass2WindowKey(p, win, item, "LOW")).NotTo(Equal(key))
		newSource := p
		newSource.SourceGeneration++
		Expect(pass2WindowKey(newSource, win, item, "HIGH")).NotTo(Equal(key))
		shorter := win
		shorter.CoreEnd--
		Expect(pass2WindowKey(p, shorter, item, "HIGH")).NotTo(Equal(key))
		for _, change := range []func(*preparedPass2Window){
			func(i *preparedPass2Window) { i.model = gemini.ModelCarbon4 },
			func(i *preparedPass2Window) { i.request.FPS = 2 },
			func(i *preparedPass2Window) { i.request.Prompt = "observe again" },
			func(i *preparedPass2Window) { i.request.Images = [][]byte{{2}} },
		} {
			other := item
			change(&other)
			Expect(pass2WindowKey(p, win, other, "HIGH")).NotTo(Equal(key))
		}
	})
})
