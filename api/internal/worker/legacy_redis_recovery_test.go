package worker

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
)

var _ = Describe("retireRedisOnlyRuns", Ordered, ContinueOnFailure, func() {
	const sid = "WOD-20261223-REDISONLY"
	ctx := context.Background()
	var w *Worker
	var profileID uint
	var chunkID uint

	BeforeAll(func() {
		w = &Worker{DB: ensureWorkerTestDB()}
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(w.DB)
		profileID = testhelpers.CreateProfile(w.DB, &db.Profile{}).ID
		chunkID = testhelpers.CreateChunkAnalysisResult(w.DB, &db.ChunkAnalysisResult{
			SessionID: sid, ProfileID: profileID, Status: "COMPLETED",
		}).ID
	})

	DescribeTable("closes only active Redis runs after an explicit cutover", func(status, want string) {
		testhelpers.CreateChunkReanalysisRun(w.DB, &db.ChunkReanalysisRun{
			SessionID: sid, ProfileID: profileID, ChunkAnalysisResultID: chunkID, Status: status,
		})
		testhelpers.CreateSessionReanalysisRun(w.DB, &db.SessionReanalysisRun{
			SessionID: sid, ProfileID: profileID, Status: status,
		})
		testhelpers.CreateRecognitionReviewRun(w.DB, &db.RecognitionReviewRun{
			SessionID: sid, ProfileID: profileID, Status: status,
		})

		w.QueueClient = NewRoutingQueueClient(&stubQueueClient{}, nil, CloudTasksConfig{})
		Expect(w.retireRedisOnlyRuns(ctx)).To(Succeed())
		w.QueueClient = nil
		Expect(w.retireRedisOnlyRuns(ctx)).To(Succeed())
		tables := []string{"chunk_reanalysis_runs", "session_reanalysis_runs", "recognition_review_runs"}
		for _, table := range tables {
			var count int64
			Expect(w.DB.Table(table).Where("status = ?", status).Count(&count).Error).To(Succeed())
			Expect(count).To(Equal(int64(1)), table)
		}

		w.QueueClient = NewRoutingQueueClient(nil, nil, CloudTasksConfig{})
		Expect(w.retireRedisOnlyRuns(ctx)).To(Succeed())
		for _, table := range tables {
			var run struct {
				Status      string
				SafeError   string
				CompletedAt *time.Time
			}
			Expect(w.DB.Table(table).Where("session_id = ?", sid).Take(&run).Error).To(Succeed())
			Expect(run.Status).To(Equal(want), table)
			if want == "FAILED" {
				Expect(run.SafeError).To(Equal(RedisQueueDisabledCode), table)
				Expect(run.CompletedAt).NotTo(BeNil(), table)
			} else {
				Expect(run.SafeError).To(BeEmpty(), table)
				Expect(run.CompletedAt).To(BeNil(), table)
			}
		}
	},
		Entry("queued", "QUEUED", "FAILED"),
		Entry("running", "RUNNING", "FAILED"),
		Entry("completed", "COMPLETED", "COMPLETED"),
		Entry("cancelled", "CANCELLED", "CANCELLED"),
	)
})
