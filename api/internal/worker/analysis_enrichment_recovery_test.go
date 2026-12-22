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
			EnabledTypes:     []string{TypeAnalysisSummary, TypeAnalysisEnrichment},
			SummaryQueuePath: summaryQueue, EnrichmentQueuePath: agenticQueue,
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
