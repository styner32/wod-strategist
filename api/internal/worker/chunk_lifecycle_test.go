package worker

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/hibiken/asynq"
	"github.com/oklog/ulid/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var _ = Describe("Chunk lifecycle recovery", Ordered, func() {
	var database *gorm.DB
	var w *Worker
	var profile db.Profile
	var queue *asynq.Client
	var inspector *asynq.Inspector
	var transport *testhelpers.MockTransport
	var sid string
	var uri string

	BeforeAll(func() {
		var err error
		database, err = testhelpers.InitDB()
		Expect(err).NotTo(HaveOccurred())
		queue = testhelpers.NewQueueClient()
		inspector = testhelpers.NewQueueInspector()
		DeferCleanup(queue.Close)
		DeferCleanup(inspector.Close)
		sqlDB, err := database.DB()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(sqlDB.Close)
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(database)
		testhelpers.FlushRedis()
		profile = testhelpers.CreateProfile(database, &db.Profile{})
		transport = testhelpers.NewMockTransport()
		storageClient, err := testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		w = &Worker{DB: database, QueueClient: queue, QueueInspector: inspector,
			StorageClient: storageClient, BucketName: "test-bucket", logger: zap.NewNop()}

		sid = "WOD-20260916-" + ulid.Make().String()
		testhelpers.CreateSession(database, &db.Session{SessionID: sid, ProfileID: profile.ID})
		uri = "gs://test-bucket/videos/" + sid + "/chunk_001.mp4"
	})

	DescribeTable("serializes concurrent terminal writes and preserves success", func(seedFailure bool) {
		start, end := 0.0, 10.0
		var seed db.ChunkAnalysisResult
		if seedFailure {
			seed = testhelpers.CreateChunkAnalysisResult(database, &db.ChunkAnalysisResult{
				SessionID: sid, ProfileID: profile.ID, FilePath: uri, Status: "FAILED",
				MediaStartSecs: &start, MediaEndSecs: &end,
			})
		}
		var wg sync.WaitGroup
		errs := make(chan error, 12)
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				status, output := "FAILED", "failed"
				if i%2 == 0 {
					status, output = "COMPLETED", "good form"
				}
				errs <- w.persistChunkAnalysisResult(context.Background(), &db.ChunkAnalysisResult{
					SessionID: sid, ProfileID: profile.ID, FilePath: uri, Status: status, Output: output,
					StartSecs: &start, EndSecs: &end,
				})
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			Expect(err).NotTo(HaveOccurred())
		}
		var rows []db.ChunkAnalysisResult
		Expect(database.Where("session_id = ?", sid).Find(&rows).Error).To(Succeed())
		Expect(rows).To(HaveLen(1))

		Expect(rows[0].Status).To(Equal("COMPLETED"))
		Expect(rows[0].Output).To(Equal("good form"))
		if seedFailure {
			Expect(rows[0].ID).To(Equal(seed.ID))
			Expect(rows[0].MediaStartSecs).To(Equal(&start))
			Expect(rows[0].MediaEndSecs).To(Equal(&end))
		}
	}, Entry("when the row does not exist", false), Entry("when failure has verified offsets", true))

	DescribeTable("retries final status persistence after a real database write failure",
		func(kind string) {
			sessionID := "WOD-20260916-" + ulid.Make().String()
			p := VideoAnalysisPayload{SessionID: sessionID, ProfileID: profile.ID, FilePath: uri, StartSecs: 0, EndSecs: 10}
			body, err := json.Marshal(p)
			Expect(err).NotTo(HaveOccurred())
			task := asynq.NewTask(kind, body)
			handler := w.HandleChunkAnalysisWithSessionTask
			testhelpers.CreateSession(database, &db.Session{SessionID: sessionID, ProfileID: profile.ID})
			if kind == TypeChunkAnalysisWithSession {
				handler = w.HandleChunkAnalysisWithSessionTask
			} else if kind == TypeVideoAnalysis {
				handler = w.HandleVideoAnalysisTask
			}
			tx := database.Begin()
			Expect(tx.Error).NotTo(HaveOccurred())
			DeferCleanup(func() { tx.Rollback() })
			Expect(tx.Exec("SET TRANSACTION READ ONLY").Error).To(Succeed())
			w.DB = tx
			ctx := WithRetryCount(context.Background(), 3)
			err = handler(ctx, task)
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, asynq.SkipRetry)).To(BeFalse())
			Expect(tx.Rollback().Error).To(Succeed())
			w.DB = database
			Expect(handler(ctx, task)).To(Equal(asynq.SkipRetry))
		},
		Entry("chunk with session", TypeChunkAnalysisWithSession),
		Entry("full video", TypeVideoAnalysis),
	)

	It("waits for a scheduled chunk even after the orphan grace and many merge retries", func() {
		chunk, err := NewChunkAnalysisWithSessionTask(sid, uri, profile.ID, 0, 10, 0, 0)
		Expect(err).NotTo(HaveOccurred())
		_, err = queue.Enqueue(chunk, asynq.ProcessIn(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		err = w.resolvePendingChunks(context.Background(), VideoAnalysisPayload{
			SessionID:        sid,
			ProfileID:        profile.ID,
			MergeRequestedAt: time.Now().Add(-2 * orphanChunkGrace),
		}, []string{uri})
		Expect(err).To(MatchError(ContainSubstring("scheduled")))
		var count int64
		Expect(database.Model(&db.ChunkAnalysisResult{}).Count(&count).Error).To(Succeed())
		Expect(count).To(BeZero())
	})

	It("recovers capture times from archived tasks before merging native filenames", func() {
		malformed, err := queue.Enqueue(asynq.NewTask(TypeChunkAnalysisWithSession, []byte("{")), asynq.ProcessIn(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(inspector.ArchiveTask("default", malformed.ID)).To(Succeed())
		chunkURI := "gs://test-bucket/videos/" + sid + "/native-camera-uuid.mov"
		chunk, err := NewChunkAnalysisWithSessionTask(sid, chunkURI, profile.ID, 10, 20, 120, 0.8)
		Expect(err).NotTo(HaveOccurred())
		info, err := queue.Enqueue(chunk, asynq.ProcessIn(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(inspector.ArchiveTask("default", info.ID)).To(Succeed())
		Expect(w.resolvePendingChunks(context.Background(), VideoAnalysisPayload{
			SessionID: sid,
			ProfileID: profile.ID,
		}, []string{chunkURI})).To(Succeed())
		var result db.ChunkAnalysisResult
		Expect(database.Where("file_path = ?", chunkURI).First(&result).Error).To(Succeed())
		Expect(result.Status).To(Equal("FAILED"))
		Expect(*result.StartSecs).To(Equal(10.0))
		Expect(*result.EndSecs).To(Equal(20.0))
		Expect(result.HeartRateBPM).To(Equal(120))
	})
})
