package worker

import (
	"context"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var _ = Describe("findReusableDebugGeminiFile", Ordered, ContinueOnFailure, func() {
	var (
		conn      *gorm.DB
		transport *testhelpers.MockTransport
		w         *Worker
		profile   db.Profile
		session   db.Session
	)

	const sourceURI = "gs://test-bucket/videos/1/WOD-REUSE/merged.mp4"

	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		transport = testhelpers.NewMockTransport()
		w = &Worker{
			DB:           conn,
			GeminiClient: newTestGeminiClient(transport),
			logger:       zap.NewNop(),
		}
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		transport.Reset()
		profile = testhelpers.CreateProfile(conn, &db.Profile{})
		session = testhelpers.CreateSession(conn, &db.Session{
			SessionID: "WOD-20261215-REUSE01",
			ProfileID: profile.ID,
		})
	})

	It("prefers session runs when preferSessionFirst is true and chunk runs otherwise", func() {
		future := time.Now().UTC().Add(2 * time.Hour)
		chunk := testhelpers.CreateChunkAnalysisResult(conn, &db.ChunkAnalysisResult{
			SessionID: session.SessionID,
			ProfileID: profile.ID,
			FilePath:  "gs://test-bucket/videos/chunk_0.mp4",
			Status:    "COMPLETED",
		})
		Expect(conn.Create(&db.ChunkReanalysisRun{
			SessionID:             session.SessionID,
			ProfileID:             profile.ID,
			ChunkAnalysisResultID: chunk.ID,
			ClientRequestID:       "chunk-req-1",
			TaskID:                "chunk-task-1",
			Status:                db.ChunkReanalysisStatusCompleted,
			SourceGCSURI:          sourceURI,
			SourceContextSnapshot: db.JSONDocument(`{}`),
			StructuredCandidate:   db.JSONDocument(`{}`),
			GeminiFileURI:         testGeminiBaseURL + "/files/chunk-cached",
			GeminiFileName:        "files/chunk-cached",
			GeminiMIMEType:        "video/mp4",
			GeminiFileExpiresAt:   &future,
		}).Error).To(Succeed())
		Expect(conn.Create(&db.SessionReanalysisRun{
			SessionID:                session.SessionID,
			ProfileID:                profile.ID,
			ClientRequestID:          "session-req-1",
			TaskID:                   "session-task-1",
			Status:                   db.SessionReanalysisStatusCompleted,
			SourceGCSURI:             sourceURI,
			SourceContextSnapshot:    db.JSONDocument(`{}`),
			OriginalAnalysisSnapshot: db.JSONDocument(`{}`),
			SessionScore:             "{}",
			GeminiFileURI:            testGeminiBaseURL + "/files/session-cached",
			GeminiFileName:           "files/session-cached",
			GeminiMIMEType:           "video/mp4",
			GeminiFileExpiresAt:      &future,
		}).Error).To(Succeed())

		cutoff := time.Now().UTC().Add(time.Minute)

		transport.New(testGeminiBaseURL).Get("/v1beta/files/session-cached").Reply(http.StatusOK).JSON(map[string]any{"name": "files/session-cached"})
		gotSessionFirst := w.findReusableDebugGeminiFile(context.Background(), session.SessionID, profile.ID, sourceURI, 0, 0, true, cutoff)
		Expect(gotSessionFirst.Name).To(Equal("files/session-cached"))
		Expect(transport.Verify()).To(Succeed())

		transport.Reset()
		transport.New(testGeminiBaseURL).Get("/v1beta/files/chunk-cached").Reply(http.StatusOK).JSON(map[string]any{"name": "files/chunk-cached"})
		gotChunkFirst := w.findReusableDebugGeminiFile(context.Background(), session.SessionID, profile.ID, sourceURI, 0, 0, false, cutoff)
		Expect(gotChunkFirst.Name).To(Equal("files/chunk-cached"))
		Expect(transport.Verify()).To(Succeed())
	})

	It("skips expired or deleted candidates and excludes self run ID", func() {
		expired := time.Now().UTC().Add(-time.Minute)
		future := time.Now().UTC().Add(2 * time.Hour)
		chunk := testhelpers.CreateChunkAnalysisResult(conn, &db.ChunkAnalysisResult{
			SessionID: session.SessionID,
			ProfileID: profile.ID,
			FilePath:  "gs://test-bucket/videos/chunk_0.mp4",
			Status:    "COMPLETED",
		})
		selfChunk := db.ChunkReanalysisRun{
			SessionID:             session.SessionID,
			ProfileID:             profile.ID,
			ChunkAnalysisResultID: chunk.ID,
			ClientRequestID:       "chunk-self",
			TaskID:                "chunk-self-task",
			Status:                db.ChunkReanalysisStatusQueued,
			SourceGCSURI:          sourceURI,
			SourceContextSnapshot: db.JSONDocument(`{}`),
			StructuredCandidate:   db.JSONDocument(`{}`),
			GeminiFileURI:         testGeminiBaseURL + "/files/self-chunk",
			GeminiFileName:        "files/self-chunk",
			GeminiMIMEType:        "video/mp4",
			GeminiFileExpiresAt:   &future,
		}
		Expect(conn.Create(&selfChunk).Error).To(Succeed())
		Expect(conn.Create(&db.ChunkReanalysisRun{
			SessionID:             session.SessionID,
			ProfileID:             profile.ID,
			ChunkAnalysisResultID: chunk.ID,
			ClientRequestID:       "chunk-expired",
			TaskID:                "chunk-expired-task",
			Status:                db.ChunkReanalysisStatusCompleted,
			SourceGCSURI:          sourceURI,
			SourceContextSnapshot: db.JSONDocument(`{}`),
			StructuredCandidate:   db.JSONDocument(`{}`),
			GeminiFileURI:         testGeminiBaseURL + "/files/expired-chunk",
			GeminiFileName:        "files/expired-chunk",
			GeminiMIMEType:        "video/mp4",
			GeminiFileExpiresAt:   &expired,
		}).Error).To(Succeed())
		Expect(conn.Create(&db.ChunkReanalysisRun{
			SessionID:             session.SessionID,
			ProfileID:             profile.ID,
			ChunkAnalysisResultID: chunk.ID,
			ClientRequestID:       "chunk-deleted",
			TaskID:                "chunk-deleted-task",
			Status:                db.ChunkReanalysisStatusCompleted,
			SourceGCSURI:          sourceURI,
			SourceContextSnapshot: db.JSONDocument(`{}`),
			StructuredCandidate:   db.JSONDocument(`{}`),
			GeminiFileURI:         testGeminiBaseURL + "/files/deleted-chunk",
			GeminiFileName:        "files/deleted-chunk",
			GeminiMIMEType:        "video/mp4",
			GeminiFileExpiresAt:   &future,
		}).Error).To(Succeed())
		Expect(conn.Create(&db.SessionReanalysisRun{
			SessionID:                session.SessionID,
			ProfileID:                profile.ID,
			ClientRequestID:          "session-fallback",
			TaskID:                   "session-fallback-task",
			Status:                   db.SessionReanalysisStatusCompleted,
			SourceGCSURI:             sourceURI,
			SourceContextSnapshot:    db.JSONDocument(`{}`),
			OriginalAnalysisSnapshot: db.JSONDocument(`{}`),
			SessionScore:             "{}",
			GeminiFileURI:            testGeminiBaseURL + "/files/session-fallback",
			GeminiFileName:           "files/session-fallback",
			GeminiMIMEType:           "video/mp4",
			GeminiFileExpiresAt:      &future,
		}).Error).To(Succeed())

		cutoff := time.Now().UTC().Add(time.Minute)
		transport.New(testGeminiBaseURL).Get("/v1beta/files/deleted-chunk").Reply(http.StatusNotFound).JSON(map[string]any{})
		transport.New(testGeminiBaseURL).Get("/v1beta/files/session-fallback").Reply(http.StatusOK).JSON(map[string]any{"name": "files/session-fallback"})

		got := w.findReusableDebugGeminiFile(context.Background(), session.SessionID, profile.ID, sourceURI, selfChunk.ID, 0, false, cutoff)
		Expect(got.Name).To(Equal("files/session-fallback"))
		Expect(transport.Verify()).To(Succeed())
	})
})
