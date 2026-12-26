package worker

import (
	"context"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
)

var _ = Describe("recoverEnrichmentsOnce", Ordered, ContinueOnFailure, func() {
	const (
		api          = "https://cloudtasks.googleapis.com"
		summaryQueue = "projects/test/locations/as/queues/summary"
		agenticQueue = "projects/test/locations/as/queues/enrichment"
	)
	var (
		w            *Worker
		transport    *testhelpers.MockTransport
		profileID    uint
		deadlines    []time.Time
		cancelCreate context.CancelFunc
	)

	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			deadline, _ := req.Context().Deadline()
			deadlines = append(deadlines, deadline)
			if cancelCreate != nil {
				cancelCreate()
				return nil, context.Canceled
			}
			return transport.RoundTrip(req)
		})}
		svc, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(client))
		Expect(err).NotTo(HaveOccurred())
		router := NewRoutingQueueClient(nil, svc, CloudTasksConfig{
			EnabledTypes: []string{TypeAnalysisSummary, TypeAnalysisEnrichment},
			QueuePaths: map[string]string{
				TypeAnalysisSummary:    summaryQueue,
				TypeAnalysisEnrichment: agenticQueue,
			},
			TargetURL: "https://worker.run.app/tasks",
		})
		w = &Worker{DB: ensureWorkerTestDB(), QueueClient: router, AgenticHighlightsEnabled: true, logger: zap.NewNop()}
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(w.DB)
		profileID = testhelpers.CreateProfile(w.DB, &db.Profile{}).ID
		transport.Reset()
		DeferCleanup(transport.Verify)
		deadlines = nil
		cancelCreate = nil
	})

	It("recovers expired summaries beyond a page of ineligible stale rows and a full page of active rows", func() {
		for i := range 50 {
			testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
				SessionID: fmt.Sprintf("WOD-20261223-STALE%05d", i), ProfileID: profileID,
				Status: "FAILED", AnalysisSummary: enrichmentJSON(AnalysisSummary{Status: "stale"}),
			})
		}
		expired := AnalysisSummary{
			Status: "running", UpdatedAt: time.Now().UTC().Add(-time.Hour),
			Fingerprint: summaryFingerprint(db.AnalysisResult{}),
		}
		for i := range 51 {
			expired.RunID = fmt.Sprintf("summary-%d", i)
			expired.CloudTaskID = "summary-" + expired.RunID
			testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
				SessionID: fmt.Sprintf("WOD-20261223-EXPIRED%05d", i), ProfileID: profileID,
				Status: "COMPLETED", AnalysisSummary: enrichmentJSON(expired),
			})
		}
		Expect(w.recoverEnrichmentsOnce(context.Background())).To(Succeed())
		var count int64
		Expect(w.DB.Model(&db.AnalysisResult{}).Where("analysis_summary->>'status' = 'interrupted'").Count(&count).Error).To(Succeed())
		Expect(count).To(Equal(int64(51)))
	})

	pending := func(agentic bool) db.AnalysisResult {
		row := testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			SessionID: "WOD-20261223-ENRICHMENTRECOVERY", ProfileID: profileID, Status: "COMPLETED",
			HighlightSegments: `[{"start":"00:10","end":"00:15","type":"best_form"}]`,
		})
		_, err := w.scheduleEnrichment(context.Background(), row.SessionID, agentic, false)
		Expect(err).NotTo(HaveOccurred())
		return row
	}

	load := func(row db.AnalysisResult) (AnalysisSummary, AgenticHighlights) {
		var stored db.AnalysisResult
		Expect(w.DB.First(&stored, row.ID).Error).To(Succeed())
		return decodeEnrichment(stored)
	}

	It("reserves only the attempted summary on cancellation and creates Agentic on the next sweep", func() {
		row := pending(true)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancelCreate = cancel
		Expect(w.recoverEnrichmentsOnce(ctx)).To(MatchError(context.Canceled))
		s, b := load(row)
		Expect(s.CloudTaskCheckAt).NotTo(BeNil())
		Expect(b.CloudDispatch).NotTo(BeNil())
		Expect(b.CloudDispatch.TaskID).To(BeEmpty())

		cancelCreate = nil
		transport.New(api).Post("/v2/" + agenticQueue + "/tasks").Reply(http.StatusOK).BodyString("{}")
		Expect(w.recoverEnrichmentsOnce(context.Background())).To(Succeed())
		Expect(w.recoverEnrichmentsOnce(context.Background())).To(Succeed())
		Expect(deadlines).To(HaveLen(2))
		_, b = load(row)
		Expect(b.CloudDispatch.TaskID).To(Equal("enrichment-" + b.RunID + "-prepare-0"))
	})

	DescribeTable("fails unfinished Redis work once and only resumes each generation by explicit request",
		func(summaryStatus, agenticStatus string) {
			ctx := context.Background()
			row := pending(true)
			s, b := load(row)
			s.Status, s.CloudTaskID = summaryStatus, ""
			s.LastSuccess = &SummaryContent{Overview: "last summary"}
			b.Status, b.CloudDispatch = agenticStatus, nil
			b.Items[0].LastSuccess = &AgenticObservation{Activity: "last activity"}
			Expect(w.DB.Model(&row).UpdateColumns(map[string]any{
				"analysis_summary": enrichmentJSON(s), "agentic_highlight_analysis": enrichmentJSON(b),
			}).Error).To(Succeed())
			Expect(w.recoverEnrichmentsOnce(ctx)).To(Succeed())
			Expect(w.recoverEnrichmentsOnce(ctx)).To(Succeed())
			failedSummary, failedAgentic := load(row)
			Expect(failedSummary.Status).To(Equal("failed"))
			Expect(failedSummary.ErrorCode).To(Equal(RedisQueueDisabledCode))
			Expect(failedAgentic.Status).To(Equal("failed"))
			Expect(failedAgentic.ErrorCode).To(Equal(RedisQueueDisabledCode))
			Expect(failedAgentic.Items[0].Status).To(Equal("failed"))
			Expect(failedAgentic.CompletedAt).NotTo(BeNil())
			Expect(deadlines).To(BeEmpty())

			transport.New(api).Post("/v2/" + summaryQueue + "/tasks").Reply(http.StatusOK).BodyString("{}")
			summaryID, err := w.ScheduleAnalysisEnrichment(ctx, row.SessionID, false, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(summaryID).NotTo(Equal(s.RunID))
			transport.New(api).Post("/v2/" + agenticQueue + "/tasks").Reply(http.StatusOK).BodyString("{}")
			agenticID, err := w.ScheduleAnalysisEnrichment(ctx, row.SessionID, true, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(agenticID).NotTo(Equal(b.RunID))
			retrySummary, retryAgentic := load(row)
			Expect(retrySummary.CloudTaskID).To(Equal("summary-" + summaryID))
			Expect(retrySummary.LastSuccess).To(Equal(s.LastSuccess))
			Expect(retryAgentic.CloudDispatch.TaskID).To(Equal("enrichment-" + agenticID + "-prepare-0"))
			Expect(retryAgentic.Items[0].LastSuccess).To(Equal(b.Items[0].LastSuccess))
		},
		Entry("queued", "pending", "pending"),
		Entry("claimed", "running", "preparing"),
		Entry("stale", "stale", "stale"),
	)

	It("leaves a retired Redis summary failed when a Cloud Tasks highlight finishes", func() {
		row := pending(true)
		s, b := load(row)
		s.CloudTaskID = ""
		b.Status, b.Items[0].Status = "running", "completed"
		Expect(w.DB.Model(&row).UpdateColumns(map[string]any{
			"analysis_summary": enrichmentJSON(s), "agentic_highlight_analysis": enrichmentJSON(b),
		}).Error).To(Succeed())
		Expect(w.recoverEnrichmentsOnce(context.Background())).To(Succeed())
		s, b = load(row)
		Expect(s.Status).To(Equal("failed"))
		Expect(s.AgenticRunID).To(Equal(b.RunID))
		Expect(b.Status).To(Equal("completed"))
		Expect(deadlines).To(BeEmpty())
	})

	It("bounds both summary and Agentic creation by the recovery deadline", func() {
		pending(true)
		for _, queue := range []string{summaryQueue, agenticQueue} {
			transport.New(api).Post("/v2/" + queue + "/tasks").Reply(http.StatusOK).BodyString("{}")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		deadline, _ := ctx.Deadline()
		Expect(w.recoverEnrichmentsOnce(ctx)).To(Succeed())
		Expect(deadlines).To(HaveLen(2))
		for _, seen := range deadlines {
			Expect(seen.IsZero()).To(BeFalse())
			Expect(seen).To(BeTemporally("<=", deadline))
		}
	})

	It("keeps an interrupted CreateTask reservation for lookup instead of failing or resubmitting it", func() {
		row := pending(false)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancelCreate = cancel
		Expect(w.recoverEnrichmentsOnce(ctx)).To(MatchError(context.Canceled))
		cancelCreate = nil
		Expect(w.recoverEnrichmentsOnce(context.Background())).To(Succeed())
		Expect(deadlines).To(HaveLen(1))
		var stored db.AnalysisResult
		Expect(w.DB.First(&stored, row.ID).Error).To(Succeed())
		summary, _ := decodeEnrichment(stored)
		Expect(summary.Status).To(Equal("pending"))
		Expect(summary.CloudTaskCheckAt).NotTo(BeNil())
	})

	It("surfaces a rejected CreateTask while preserving manual retry state", func() {
		row := pending(false)
		transport.New(api).Post("/v2/" + summaryQueue + "/tasks").Reply(http.StatusForbidden).BodyString("{}")
		Expect(w.recoverEnrichmentsOnce(context.Background())).To(HaveOccurred())
		var stored db.AnalysisResult
		Expect(w.DB.First(&stored, row.ID).Error).To(Succeed())
		summary, _ := decodeEnrichment(stored)
		Expect(summary.Status).To(Equal("failed"))
		Expect(summary.CloudTaskCheckAt).To(BeNil())
	})
})
