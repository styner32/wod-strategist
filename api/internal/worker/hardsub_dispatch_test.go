package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
)

var _ = Describe("ScheduleHardSub", Ordered, ContinueOnFailure, func() {
	const (
		sid       = "sess-hardsub-cloud"
		api       = "https://cloudtasks.googleapis.com"
		queuePath = "projects/test/locations/test/queues/hardsub-generate"
		endpoint  = "/v2/" + queuePath + "/tasks"
	)
	ctx := context.Background()
	var w *Worker
	var transport *testhelpers.MockTransport
	var profileID uint
	var requestPayload HardSubPayload

	BeforeAll(func() {
		transport = testhelpers.NewTaskTransport()
		client, err := testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		w = NewWorker(ensureWorkerTestDB(), client, "test-bucket", nil, newTestTaskClient(transport), zap.NewNop())
	})
	BeforeEach(func() {
		transport.Reset()
		testhelpers.CleanupDB(w.DB)
		profileID = testhelpers.CreateProfile(w.DB, &db.Profile{}).ID
		testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID: profileID, SessionID: sid, Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
			AvailableVideos: db.CommaStringArray{"merged"},
		})
		requestPayload = HardSubPayload{SessionID: sid, ProfileID: profileID}
	})
	AfterEach(func() { Expect(transport.Verify()).To(Succeed()) })

	load := func() HardSubProcessing {
		GinkgoHelper()
		var analysis db.AnalysisResult
		Expect(w.DB.Select("hardsub_processing").Where("profile_id = ? AND session_id = ?", profileID, sid).
			Take(&analysis).Error).To(Succeed())
		var run HardSubProcessing
		Expect(json.Unmarshal(analysis.HardSubProcessing, &run)).To(Succeed())
		return run
	}
	create := func(status int) {
		transport.New(api).Post(endpoint).Reply(status).BodyString("{}")
	}
	delivery := func(id string) []byte {
		GinkgoHelper()
		return capturedTaskDelivery(transport, queuePath, id, "1200s")
	}
	dispatch := func(body []byte) int {
		rec := httptest.NewRecorder()
		w.NewHTTPTaskHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
		return rec.Code
	}
	addSubtitle := func() {
		GinkgoHelper()
		testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{
			SessionID: sid, ProfileID: profileID, Status: "COMPLETED", Output: "Keep moving.",
			StartSecs: ptr(0.0), EndSecs: ptr(3.0),
		})
	}
	media := func() {
		GinkgoHelper()
		requireAdjacentMediaTools()
		addSubtitle()
		source, err := os.ReadFile(createNarrationSource(false))
		Expect(err).NotTo(HaveOccurred())
		uri := fmt.Sprintf("gs://test-bucket/videos/%d/%s/merged.mp4", profileID, sid)
		testhelpers.MockGCSDownloadWithBody(transport, uri, source)
		testhelpers.MockGCSUpload(transport, "test-bucket", "hardsubbed")
	}
	expire := func(id, status string) {
		GinkgoHelper()
		run := load()
		Expect(run.RunID).To(Equal(id))
		run.Status = status
		past := time.Now().Add(-time.Second)
		run.NextCheckAt = &past
		Expect(saveHardSubProcessing(w.DB.Model(&db.AnalysisResult{}).Where("session_id = ?", sid), run)).To(Succeed())
	}

	It("reserves one named task for concurrent requests", func() {
		create(http.StatusOK)
		var ids [2]string
		var errs [2]error
		var wg sync.WaitGroup
		for i := range ids {
			wg.Go(func() {
				ids[i], errs[i] = ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
			})
		}
		wg.Wait()
		Expect(errs[0]).NotTo(HaveOccurred())
		Expect(errs[1]).NotTo(HaveOccurred())
		Expect(ids[0]).To(Equal(ids[1]))
		Expect(ids[0]).To(Equal(load().RunID))
		Expect(transport.Requests()).To(HaveLen(1))
	})

	It("waits for manual requests after analysis and publishes once on duplicate delivery", func() {
		create(http.StatusOK)
		media()
		analysis := db.AnalysisResult{
			ProfileID: profileID, SessionID: sid, Status: "COMPLETED", AnalysisType: db.AnalysisTypeWOD,
			AvailableVideos: db.CommaStringArray{"merged"},
		}
		payload := VideoAnalysisPayload{SessionID: sid, ProfileID: profileID}
		Expect(w.scopedSessionWorker(ctx).persistVideoAnalysisCompleted(ctx, payload, &analysis)).To(Succeed())
		var before db.AnalysisResult
		Expect(w.DB.Where("session_id = ?", sid).Take(&before).Error).To(Succeed())
		Expect(load().RunID).To(BeEmpty())
		firstID, err := ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
		Expect(err).NotTo(HaveOccurred())
		run := load()
		Expect(run.RunID).To(Equal(firstID))
		Expect(run.Status).To(Equal("pending"))
		Expect(run.ExecutionBackend).To(BeEmpty())
		body := delivery(run.RunID)
		id, err := ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(id).To(Equal(run.RunID))
		var envelope CloudTasksTaskEnvelope
		Expect(json.Unmarshal(body, &envelope)).To(Succeed())
		Expect(envelope.MaxRetry).To(BeZero())
		Expect(load().Status).To(Equal("pending"))
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		Expect(testhelpers.CloudTaskRequests(transport)).To(ConsistOf(
			HaveField("Type", TypeAnalysisSummary),
			HaveField("Type", TypeGenerateHardSub),
		))
		run = load()
		Expect(run.Status).To(Equal("completed"))
		Expect(run.ExecutionBackend).To(Equal("cloud_tasks"))
		Expect(run.NextCheckAt).To(BeNil())
		Expect(w.DB.Where("session_id = ?", sid).Take(&analysis).Error).To(Succeed())
		Expect(analysis.AvailableVideos).To(ConsistOf("merged", "hardsubbed"))
		Expect(analysis.UpdatedAt).To(Equal(before.UpdatedAt))
		Expect(analysis.AnalysisSummary).To(Equal(before.AnalysisSummary))
		uploads := adjacentUploadedVideos(transport.Requests())
		Expect(uploads).To(HaveLen(1))
		Expect(verifyVideoDuration(ctx, uploads[0], 3, 0.1)).To(Succeed())
	})

	It("rejects a superseded analysis when the output changes during encoding", func() {
		p := HardSubPayload{SessionID: sid, ProfileID: profileID}
		source, err := loadHardSubSource(w.DB, p)
		Expect(err).NotTo(HaveOccurred())
		Expect(w.DB.Model(&db.AnalysisResult{}).Where("id = ?", source.ID).Update("output", "revised").Error).To(Succeed())
		_, err = currentHardSubSource(w.DB, p, source)
		Expect(err).To(MatchError(errHardSubSourceChanged))
	})

	It("acknowledges a recorded download failure and ignores a duplicate after manual retry", func() {
		create(http.StatusOK)
		addSubtitle()
		id, err := ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
		Expect(err).NotTo(HaveOccurred())
		body := delivery(id)
		transport.New(testhelpers.GCSBaseURL).Get(fmt.Sprintf("/test-bucket/videos/%d/%s/merged.mp4", profileID, sid)).
			Reply(http.StatusNotFound).BodyString("missing")
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		failed := load()
		Expect(failed.Status).To(Equal("failed"))
		Expect(failed.ExecutionBackend).To(Equal("cloud_tasks"))
		Expect(failed.SafeError).To(Equal("GENERATION_FAILED"))
		Expect(failed.NextCheckAt).To(BeNil())
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		Expect(load()).To(Equal(failed))

		create(http.StatusOK)
		retryID, err := ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(retryID).NotTo(Equal(id))
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		pending := load()
		Expect(pending.RunID).To(Equal(retryID))
		Expect(pending.Status).To(Equal("pending"))
		Expect(transport.Requests()).To(HaveLen(3))
	})

	It("acknowledges a publication failure when the analysis changes during upload", func() {
		create(http.StatusOK)
		media()
		id, err := ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
		Expect(err).NotTo(HaveOccurred())
		original := w.StorageClient
		defer func() { w.StorageClient = original }()
		w.StorageClient, err = testhelpers.NewStorageClient(w.BucketName, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost {
				err := w.DB.WithContext(req.Context()).Model(&db.AnalysisResult{}).
					Where("session_id = ?", sid).UpdateColumn("output", "revised").Error
				if err != nil {
					return nil, err
				}
			}
			return transport.RoundTrip(req)
		}))
		Expect(err).NotTo(HaveOccurred())
		body := delivery(id)
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		Expect(adjacentUploadedVideos(transport.Requests())).To(HaveLen(1))
		Expect(load().Status).To(Equal("failed"))
		var analysis db.AnalysisResult
		Expect(w.DB.Where("session_id = ?", sid).Take(&analysis).Error).To(Succeed())
		Expect(analysis.Output).To(Equal("revised"))
		Expect(analysis.AvailableVideos).To(ConsistOf("merged"))
	})

	It("exposes rejected submissions for a new manual attempt and ignores late deliveries", func() {
		create(http.StatusForbidden)
		_, err := ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
		Expect(err).To(HaveOccurred())
		failed := load()
		Expect(failed.Status).To(Equal("failed"))
		Expect(failed.SafeError).To(Equal("ENQUEUE_FAILED"))
		Expect(failed.ExecutionBackend).To(BeEmpty())
		create(http.StatusOK)
		id, err := ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(id).NotTo(Equal(failed.RunID))
		Expect(dispatch(delivery(failed.RunID))).To(Equal(http.StatusOK))
		Expect(load().Status).To(Equal("pending"))
		Expect(load().SafeError).To(BeEmpty())
	})

	DescribeTable("reconciles ambiguous deliveries without resubmitting", func(status int, want string) {
		create(http.StatusGatewayTimeout)
		id, err := ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
		Expect(err).NotTo(HaveOccurred())
		expire(id, "pending")
		transport.New(api).Get(endpoint + "/" + sanitizeCloudTaskID(id)).Reply(status).BodyString("{}")
		err = w.recoverHardSubs(ctx)
		if status == http.StatusForbidden {
			Expect(err).To(HaveOccurred())
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(w.recoverHardSubs(ctx)).To(Succeed())
		Expect(load().Status).To(Equal(want))
		Expect(transport.Requests()).To(HaveLen(2))
	},
		Entry("found", http.StatusOK, "pending"),
		Entry("permission error", http.StatusForbidden, "pending"),
		Entry("missing", http.StatusNotFound, "failed"),
	)

	DescribeTable("retires a Redis encode and accepts one explicit Cloud retry", func(status string) {
		next := time.Now().Add(time.Hour)
		run := HardSubProcessing{RunID: "redis-run", Status: status, QueueBackend: "redis", NextCheckAt: &next}
		if status == "running" {
			run.ExecutionBackend = "redis"
		}
		Expect(saveHardSubProcessing(hardSubAnalysis(w.DB, requestPayload), run)).To(Succeed())
		Expect(w.recoverHardSubs(ctx)).To(Succeed())
		failed := load()
		Expect(failed.Status).To(Equal("failed"))
		Expect(failed.SafeError).To(Equal(RedisQueueDisabledCode))
		Expect(failed.NextCheckAt).To(BeNil())
		Expect(transport.Requests()).To(BeEmpty())

		create(http.StatusOK)
		retryID, err := ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(retryID).NotTo(Equal(run.RunID))
		Expect(w.recoverHardSubs(ctx)).To(Succeed())
		retry := load()
		Expect(retry.RunID).To(Equal(retryID))
		Expect(retry.Status).To(Equal("pending"))
		Expect(retry.QueueBackend).To(Equal("cloud_tasks"))
		Expect(transport.Requests()).To(HaveLen(1))
	},
		Entry("pending", "pending"),
		Entry("running", "running"),
	)

	It("expires an interrupted encode without replaying it", func() {
		create(http.StatusOK)
		id, err := ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
		Expect(err).NotTo(HaveOccurred())
		expire(id, "running")
		Expect(w.recoverHardSubs(ctx)).To(Succeed())
		Expect(load().SafeError).To(Equal("GENERATION_TIMEOUT"))
		Expect(dispatch(delivery(id))).To(Equal(http.StatusOK))
		Expect(load().Status).To(Equal("failed"))
	})

	It("acknowledges an encode with empty subtitles and records it as skipped", func() {
		create(http.StatusOK)
		id, err := ScheduleHardSub(ctx, w.DB, w.QueueClient, requestPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(dispatch(delivery(id))).To(Equal(http.StatusOK))
		run := load()
		Expect(run.RunID).To(Equal(id))
		Expect(run.ExecutionBackend).To(Equal("cloud_tasks"))
		Expect(run.Status).To(Equal("skipped"))
		Expect(run.SafeError).To(Equal("NO_SUBTITLES"))
	})
})
