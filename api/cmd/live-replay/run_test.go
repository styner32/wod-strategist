package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
)

const (
	runTestAPI       = "https://live.test"
	runTestStorage   = "https://storage.test"
	runTestSessionID = "WOD-20261026-01M3QZH8TPXYMBGP9ER5W6SMBB"
	runTestRequestID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
)

type runTestClock struct {
	now time.Time
}

func (c *runTestClock) current() time.Time { return c.now }
func (c *runTestClock) wait(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.now = c.now.Add(delay)
	return nil
}

func runTestFixture(realMedia bool) (string, FixtureManifest, []byte) {
	dir := GinkgoT().TempDir()
	raw := validationTelemetry()
	m := validationManifest(raw)
	m.FPS, m.WODDescription, m.AppearanceHints = 25, "Replay reference workout", "black shirt"
	m.ChunkSeconds = 1
	m.Movements = []string{"Power Clean"}
	m.Chunks = []ReplayChunk{
		{File: "chunks/chunk_0000.mp4", MediaStartSecs: 0, MediaEndSecs: 1, CaptureStartSecs: 0, CaptureEndSecs: 1, HeartRateBPM: 120},
		{File: "chunks/chunk_0001.mp4", MediaStartSecs: 1, MediaEndSecs: 2, CaptureStartSecs: 1, CaptureEndSecs: 2, HeartRateBPM: 125},
	}
	Expect(os.MkdirAll(filepath.Join(dir, "chunks"), 0700)).To(Succeed())
	var merged []byte
	if realMedia {
		for _, binary := range []string{"ffmpeg", "ffprobe"} {
			if _, err := exec.LookPath(binary); err != nil {
				Skip(binary + " is unavailable")
			}
		}
		source := filepath.Join(dir, "merged-reference.mp4")
		output, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25", "-t", "2", "-an", "-c:v", "libx264", "-force_key_frames", "expr:gte(t,n_forced*1)", source).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(output))
		merged, err = os.ReadFile(source)
		Expect(err).NotTo(HaveOccurred())
		output, err = exec.Command("ffmpeg", "-v", "error", "-i", source, "-c", "copy", "-f", "segment", "-segment_time", "1", "-reset_timestamps", "1", filepath.Join(dir, "chunks", "chunk_%04d.mp4")).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(output))
	}
	for i := range m.Chunks {
		filename := filepath.Join(dir, m.Chunks[i].File)
		data := []byte(fmt.Sprintf("chunk-%d", i))
		if realMedia {
			var err error
			data, err = os.ReadFile(filename)
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(os.WriteFile(filename, data, 0600)).To(Succeed())
		}
		m.Chunks[i].SHA256, m.Chunks[i].SizeBytes = digest(data), int64(len(data))
	}
	Expect(os.WriteFile(filepath.Join(dir, m.SensorFile), raw, 0600)).To(Succeed())
	Expect(writeJSON(filepath.Join(dir, "manifest.json"), m)).To(Succeed())
	return dir, m, merged
}

func runTestOptions(dir string, clock *runTestClock) RunOptions {
	return RunOptions{
		APIBase: runTestAPI + "/api/v1", Token: "private-test-token", FixtureDir: dir, OutputDir: GinkgoT().TempDir(),
		PollInterval: time.Second, SensorTimeout: 5 * time.Second, AnalysisTimeout: 5 * time.Second,
		Now: clock.current, Wait: clock.wait,
		NewSessionID: func(time.Time) string { return runTestSessionID },
		NewRequestID: func() string { return runTestRequestID },
	}
}

func runTestRows(m FixtureManifest) []db.ChunkAnalysisResult {
	rows := make([]db.ChunkAnalysisResult, 0, len(m.Chunks))
	for i, chunk := range m.Chunks {
		row := validationRow()
		row.ID, row.SessionID = uint(i+1), runTestSessionID
		// A rolling deployment can issue both paths during one recording.
		prefix := "tmp"
		if i == 0 {
			prefix = "videos"
		}
		row.FilePath = fmt.Sprintf("gs://%s/%s/10/%s/%s", m.Bucket, prefix, runTestSessionID, filepath.Base(chunk.File))
		row.HeartRateBPM = chunk.HeartRateBPM
		row.StartSecs, row.EndSecs = validationNumber(chunk.CaptureStartSecs), validationNumber(chunk.CaptureEndSecs)
		row.MediaStartSecs, row.MediaEndSecs = validationNumber(chunk.MediaStartSecs), validationNumber(chunk.MediaEndSecs)
		row.MovementObservations = db.NullableJSONDocument(`{"version":1,"duration_secs":1,"target_state":"identified","activity_state":"rest","events":[],"unassessed":[]}`)
		rows = append(rows, row)
	}
	return rows
}

func runTestPreflight(transport *testhelpers.MockTransport) {
	transport.New(runTestAPI).Get("/api/v1/profiles/10").Reply(200).JSON(map[string]any{"id": 10, "name": "Live test"})
	transport.New(runTestAPI).Get("/health").Reply(200).JSON(map[string]string{"commit": "release-under-test"})
}

func runTestCreateSession(transport *testhelpers.MockTransport) {
	transport.New(runTestAPI).Post("/api/v1/sessions").
		MatchBodyContains(`"session_id":"` + runTestSessionID + `"`).
		MatchBodyContains(`"idempotency_key":"` + runTestSessionID + `"`).
		Reply(200).JSON(map[string]any{"session_id": runTestSessionID, "status": "ACTIVE", "workout_type": "wod"})
}

func runTestPUT(transport *testhelpers.MockTransport, path string) {
	expectation := transport.New(runTestStorage).Post(path).Reply(200)
	expectation.Method = http.MethodPut
}

func runTestChunkUpload(transport *testhelpers.MockTransport, m FixtureManifest) {
	rows := runTestRows(m)
	for i, chunk := range m.Chunks {
		transport.New(runTestAPI).Post("/api/v1/upload-url").MatchBodyContains(`"filename":"` + filepath.Base(chunk.File) + `"`).Reply(200).JSON(map[string]string{
			"upload_url": fmt.Sprintf("%s/chunk-%d?signature=private-signature", runTestStorage, i),
			"gcs_uri":    rows[i].FilePath,
		})
		runTestPUT(transport, fmt.Sprintf("/chunk-%d", i))
		transport.New(runTestAPI).Post("/api/v1/chunk-complete").MatchBodyContains(`"gcs_uri":"` + rows[i].FilePath + `"`).Reply(202).JSON(map[string]any{
			"session_id":        runTestSessionID,
			"task_id":           fmt.Sprintf("chunk-%d", i),
			"chunk_id":          fmt.Sprintf("%d", i+1),
			"source_generation": fmt.Sprintf("%d", 100+i),
		})
	}
	// One observation occurs between the two fixed capture deadlines.
	transport.New(runTestAPI).Get("/api/v1/chunk-analysis/" + runTestSessionID).Reply(200).JSON(rows[:1])
}

func runTestSensorUpload(transport *testhelpers.MockTransport) {
	prefix := "/api/v1/sessions/" + runTestSessionID
	transport.New(runTestAPI).Post(prefix + "/sensor-upload").MatchBodyContains(`"request_id":"` + runTestRequestID + `"`).Reply(200).JSON(map[string]any{"request_id": runTestRequestID, "version": "1", "state": "UPLOADING", "object_name": "videos/10/" + runTestSessionID + "/sensor_telemetry_v1_" + runTestRequestID + ".ndjson", "upload_url": runTestStorage + "/sensor?signature=private-signature", "required_headers": map[string]string{"Content-Type": "application/x-ndjson", "X-Goog-Meta-Test": "required"}})
	runTestPUT(transport, "/sensor")
	transport.New(runTestAPI).Post(prefix + "/sensor-complete").Reply(202).JSON(map[string]any{"accepted": true, "request_id": runTestRequestID, "version": "1", "state": "PENDING"})
}

func runTestReport(opts RunOptions) (RunReport, []byte) {
	data, err := os.ReadFile(filepath.Join(opts.OutputDir, runTestSessionID, "report.json"))
	Expect(err).NotTo(HaveOccurred())
	var report RunReport
	Expect(json.Unmarshal(data, &report)).To(Succeed())
	return report, data
}

func runTestRequestIndex(requests []testhelpers.CapturedRequest, method, path string) int {
	for i, request := range requests {
		u, err := url.Parse(request.URL)
		Expect(err).NotTo(HaveOccurred())
		if request.Method == method && u.Path == path {
			return i
		}
	}
	return -1
}

var _ = Describe("checkChunkPreparation", Ordered, ContinueOnFailure, func() {
	const path = "/api/v1/sessions/" + runTestSessionID + "/analysis"
	var transport *testhelpers.MockTransport
	var run *replayRun

	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
	})
	BeforeEach(func() {
		transport.Reset()
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedPrepareChunkBackend = "cloud_tasks"
		client, err := newReplayClient(opts.APIBase, opts.Token, &http.Client{Transport: transport})
		Expect(err).NotTo(HaveOccurred())
		run = &replayRun{
			opts: opts, client: client, out: io.Discard,
			report:   &RunReport{SessionID: runTestSessionID},
			receipts: []chunkReceipt{{ChunkID: "1"}, {ChunkID: "2"}},
		}
	})

	DescribeTable("rejects incomplete or inconsistent preparation counts",
		func(progress *ChunkPreparationProgress, message string) {
			transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
				"session_id": runTestSessionID, "chunk_preparation": progress,
			})
			Expect(run.checkChunkPreparation(context.Background())).To(MatchError(ContainSubstring(message)))
			Expect(run.report.ChunkPreparation).To(Equal(progress))
		},
		Entry("missing aggregate", nil, "missing chunk_preparation"),
		Entry("missing native output", &ChunkPreparationProgress{Total: 2, NativeReady: 1, CloudTasksReady: 2}, "native ready"),
		Entry("fewer preparations than native outputs", &ChunkPreparationProgress{Total: 1, NativeReady: 2, CloudTasksReady: 1}, "native ready"),
		Entry("pending normalized copy", &ChunkPreparationProgress{Total: 3, NativeReady: 2, CloudTasksReady: 2}, "expected all 3"),
		Entry("mixed backends", &ChunkPreparationProgress{Total: 3, NativeReady: 2, CloudTasksReady: 2, RedisReady: 1}, "expected all 3"),
		Entry("extra Redis count", &ChunkPreparationProgress{Total: 2, NativeReady: 2, CloudTasksReady: 2, RedisReady: 1}, "expected all 2"),
	)

	It("accepts Redis preparations when explicitly selected", func() {
		run.opts.ExpectedPrepareChunkBackend = "redis"
		transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
			"session_id":        runTestSessionID,
			"chunk_preparation": map[string]int{"total": 2, "native_ready": 2, "redis_ready": 2},
		})
		Expect(run.checkChunkPreparation(context.Background())).To(Succeed())
	})

	DescribeTable("requires one AI claim per recording receipt on the selected backend",
		func(expected string, cloud, redis int) {
			run.opts.ExpectedChunkAnalysisBackend = expected
			progress := &ChunkPreparationProgress{
				Total: 3, NativeReady: 2, CloudTasksReady: 3,
				AICloudTasks: cloud, AIRedis: redis,
			}
			transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
				"session_id": runTestSessionID, "chunk_preparation": progress,
			})
			Expect(run.checkChunkPreparation(context.Background())).To(MatchError(ContainSubstring("expected all 2 chunk analyses")))
			Expect(run.report.ChunkPreparation).To(Equal(progress))
		},
		Entry("no execution evidence", "cloud_tasks", 0, 0),
		Entry("incomplete claims", "cloud_tasks", 1, 0),
		Entry("extra normalized copy counted", "cloud_tasks", 3, 0),
		Entry("mixed backends", "cloud_tasks", 1, 1),
		Entry("extra Redis claim", "cloud_tasks", 2, 1),
		Entry("unexpected Cloud Tasks claim", "redis", 1, 2),
	)

	It("accepts Redis AI claims independently of Cloud Tasks media preparations", func() {
		run.opts.ExpectedChunkAnalysisBackend = "redis"
		transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
			"session_id":        runTestSessionID,
			"chunk_preparation": map[string]int{"total": 3, "native_ready": 2, "cloud_tasks_ready": 3, "ai_redis": 2},
		})
		Expect(run.checkChunkPreparation(context.Background())).To(Succeed())
	})

	DescribeTable("rejects missing or mismatched coordinate execution evidence even with valid chunk counts",
		func(expected, actual string) {
			run.opts.ExpectedCoordinateBackend = expected
			progress := &ChunkPreparationProgress{
				Total: 2, NativeReady: 2, CloudTasksReady: 2, CoordinateExecutionBackend: actual,
			}
			transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
				"session_id": runTestSessionID, "chunk_preparation": progress,
			})
			Expect(run.checkChunkPreparation(context.Background())).To(MatchError(ContainSubstring("expected coordinate execution backend")))
			Expect(run.report.ChunkPreparation).To(Equal(progress))
		},
		Entry("missing coordinate claim", "cloud_tasks", ""),
		Entry("wrong coordinate backend", "cloud_tasks", "redis"),
		Entry("unexpected cloud coordinate", "redis", "cloud_tasks"),
	)

	DescribeTable("rejects missing or mismatched merge execution evidence even with valid chunk counts",
		func(expected, actual string) {
			run.opts.ExpectedMergeBackend = expected
			progress := &ChunkPreparationProgress{
				Total: 2, NativeReady: 2, CloudTasksReady: 2, MergeExecutionBackend: actual,
			}
			transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
				"session_id": runTestSessionID, "chunk_preparation": progress,
			})
			Expect(run.checkChunkPreparation(context.Background())).To(MatchError(ContainSubstring("merge execution backend")))
			Expect(run.report.ChunkPreparation).To(Equal(progress))
		},
		Entry("older API without the backend", "cloud_run_jobs", ""),
		Entry("unexpected Redis merge", "cloud_run_jobs", "redis"),
		Entry("unexpected Cloud Run Job", "redis", "cloud_run_jobs"),
	)

	DescribeTable("rejects missing or mismatched prepare analysis execution evidence even with valid chunk counts",
		func(expected, actual string) {
			run.opts.ExpectedPrepareAnalysisBackend = expected
			progress := &ChunkPreparationProgress{
				Total: 2, NativeReady: 2, CloudTasksReady: 2, AnalysisPreparationExecutionBackend: actual,
			}
			transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
				"session_id": runTestSessionID, "chunk_preparation": progress,
			})
			Expect(run.checkChunkPreparation(context.Background())).To(MatchError(ContainSubstring("prepare analysis execution backend")))
			Expect(run.report.ChunkPreparation).To(Equal(progress))
		},
		Entry("missing prepare analysis claim", "cloud_tasks", ""),
		Entry("unexpected Redis prepare analysis", "cloud_tasks", "redis"),
		Entry("unexpected Cloud Tasks prepare analysis", "cloud_run_jobs", "cloud_tasks"),
		Entry("unexpected Cloud Run Job prepare analysis", "redis", "cloud_run_jobs"),
	)

	DescribeTable("checks initial video analysis independently of subsequent polling and finalization",
		func(expected, actual string) {
			run.opts.ExpectedVideoAnalysisBackend = expected
			run.opts.ExpectedPass2PollBackend = expected
			run.opts.ExpectedFinalizeBackend = expected
			progress := &ChunkPreparationProgress{
				Total: 2, NativeReady: 2, CloudTasksReady: 2,
				VideoAnalysisExecutionBackend: actual,
				Pass2PollExecutionBackend:     expected,
				FinalizeExecutionBackend:      expected,
			}
			transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
				"session_id": runTestSessionID, "chunk_preparation": progress,
			})
			Expect(run.checkChunkPreparation(context.Background())).To(MatchError(ContainSubstring("video analysis execution backend")))
			Expect(run.report.ChunkPreparation).To(Equal(progress))
		},
		Entry("older API without execution evidence", "cloud_tasks", ""),
		Entry("unexpected Redis initial analysis", "cloud_tasks", "redis"),
		Entry("unexpected Cloud Tasks initial analysis", "redis", "cloud_tasks"),
	)

	DescribeTable("requires actual Pass 2 polling evidence when requested",
		func(expected, actual string) {
			run.opts.ExpectedPass2PollBackend = expected
			progress := &ChunkPreparationProgress{
				Total: 2, NativeReady: 2, CloudTasksReady: 2, Pass2PollExecutionBackend: actual,
			}
			transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
				"session_id": runTestSessionID, "chunk_preparation": progress,
			})
			Expect(run.checkChunkPreparation(context.Background())).To(MatchError(ContainSubstring("Pass 2 poll execution backend")))
			Expect(run.report.ChunkPreparation).To(Equal(progress))
		},
		Entry("no poll was executed", "cloud_tasks", ""),
		Entry("unexpected Redis poll", "cloud_tasks", "redis"),
		Entry("unexpected Cloud Tasks poll", "redis", "cloud_tasks"),
	)

	DescribeTable("requires actual segment execution even when polling used the expected backend",
		func(expected, actual string) {
			run.opts.ExpectedPass2PollBackend = expected
			run.opts.ExpectedPass2SegmentBackend = expected
			progress := &ChunkPreparationProgress{
				Total: 2, NativeReady: 2, CloudTasksReady: 2,
				Pass2PollExecutionBackend:    expected,
				Pass2SegmentExecutionBackend: actual,
			}
			transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
				"session_id": runTestSessionID, "chunk_preparation": progress,
			})
			Expect(run.checkChunkPreparation(context.Background())).To(MatchError(ContainSubstring("Pass 2 segment execution backend")))
			Expect(run.report.ChunkPreparation).To(Equal(progress))
		},
		Entry("all windows completed in the batch", "cloud_tasks", ""),
		Entry("unexpected Redis segment", "cloud_tasks", "redis"),
		Entry("unexpected Cloud Tasks segment", "redis", "cloud_tasks"),
	)

	DescribeTable("requires actual finalize execution even when polling used the expected backend",
		func(expected, actual string) {
			run.opts.ExpectedPass2PollBackend = expected
			run.opts.ExpectedFinalizeBackend = expected
			progress := &ChunkPreparationProgress{
				Total: 2, NativeReady: 2, CloudTasksReady: 2,
				Pass2PollExecutionBackend: expected,
				FinalizeExecutionBackend:  actual,
			}
			transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
				"session_id": runTestSessionID, "chunk_preparation": progress,
			})
			Expect(run.checkChunkPreparation(context.Background())).To(MatchError(ContainSubstring("finalize execution backend")))
			Expect(run.report.ChunkPreparation).To(Equal(progress))
		},
		Entry("missing execution evidence", "cloud_tasks", ""),
		Entry("unexpected Redis finalizer", "cloud_tasks", "redis"),
		Entry("unexpected Cloud Tasks finalizer", "redis", "cloud_tasks"),
	)
})

var _ = Describe("waitAnalysisSummary", Ordered, ContinueOnFailure, func() {
	const path = "/api/v1/sessions/" + runTestSessionID + "/agentic-highlights?profile_id=10"
	var transport *testhelpers.MockTransport
	var run *replayRun

	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
	})
	BeforeEach(func() {
		transport.Reset()
		clock := &runTestClock{now: time.Now()}
		opts := runTestOptions("", clock)
		client, err := newReplayClient(opts.APIBase, opts.Token, &http.Client{Transport: transport})
		Expect(err).NotTo(HaveOccurred())
		run = &replayRun{
			opts: opts, client: client, out: io.Discard, dir: opts.OutputDir,
			report: &RunReport{SessionID: runTestSessionID, Analysis: &db.AnalysisResult{}},
		}
	})

	DescribeTable("fails when the latest summary cannot be verified",
		func(summary string, want string, message string) {
			run.opts.ExpectedSummaryBackend = want
			transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
				"enabled":  true,
				"analysis": map[string]string{"status": "running"},
				"summary":  json.RawMessage(summary),
			})
			err := run.waitAnalysisSummary(context.Background(), time.Second)
			Expect(err).To(MatchError(ContainSubstring(message)))
			Expect(string(run.report.Analysis.AnalysisSummary)).To(MatchJSON(summary))
		},
		Entry("failed with old content", `{"status":"failed","run_id":"a","result":{"overview":"old"}}`, "", "failed"),
		Entry("interrupted", `{"status":"interrupted","run_id":"a"}`, "", "interrupted"),
		Entry("missing identity", `{"status":"completed","result":{"overview":"done"}}`, "", "run_id"),
		Entry("empty overview", `{"status":"completed","run_id":"a","result":{"overview":" "}}`, "", "result.overview"),
		Entry("unexpected transport", `{"status":"completed","run_id":"a","execution_backend":"redis","result":{"overview":"done"}}`, "cloud_tasks", "expected \"cloud_tasks\""),
		Entry("missing transport", `{"status":"completed","run_id":"a","result":{"overview":"done"}}`, "redis", "expected \"redis\""),
		Entry("pending at deadline", `{"status":"pending","run_id":"a"}`, "", "analysis summary timed out"),
	)

	It("accepts base summaries without a backend requirement when highlights are disabled", func() {
		transport.New(runTestAPI).Get(path).Reply(200).BodyString(`{
			"enabled": false,
			"summary": {"status":"completed","run_id":"base","stage":"base","result":{"overview":"done"}}
		}`)
		Expect(run.waitAnalysisSummary(context.Background(), time.Second)).To(Succeed())
	})

	It("accepts the base summary for a completed batch with no highlights", func() {
		run.opts.ExpectedSummaryBackend = "redis"
		transport.New(runTestAPI).Get(path).Reply(200).BodyString(`{
			"enabled":true, "analysis":{"run_id":"empty","status":"completed","items":[]},
			"summary":{
				"status":"completed","run_id":"base","stage":"base","agentic_run_id":"empty",
				"execution_backend":"redis","result":{"overview":"done"}
			}
		}`)
		Expect(run.waitAnalysisSummary(context.Background(), time.Second)).To(Succeed())
	})

	It("accepts a linked partial summary without strict enrichment verification", func() {
		transport.New(runTestAPI).Get(path).Reply(200).BodyString(`{
			"enabled":true, "analysis":{"run_id":"a","status":"partial","items":[{"status":"failed"},{"status":"completed"}]},
			"summary":{"status":"completed","run_id":"summary","stage":"agentic","agentic_run_id":"a","result":{"overview":"done"}}
		}`)
		Expect(run.waitAnalysisSummary(context.Background(), time.Second)).To(Succeed())
	})

	Context("with enrichment verification", func() {
		reply := func(enabled bool, analysis, stage, runID string) {
			transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]any{
				"enabled":  enabled,
				"analysis": json.RawMessage(analysis),
				"summary": map[string]any{
					"status": "completed", "run_id": "summary", "stage": stage,
					"agentic_run_id": runID, "execution_backend": "redis",
					"result": map[string]string{"overview": "done"},
				},
			})
		}
		BeforeEach(func() {
			run.opts.ExpectedEnrichmentBackend = "cloud_tasks"
		})

		DescribeTable("requires evidence of the full run",
			func(enabled bool, analysis, message string) {
				reply(enabled, analysis, "agentic", "a")
				Expect(run.waitAnalysisSummary(context.Background(), time.Second)).To(MatchError(ContainSubstring(message)))
			},
			Entry("disabled", false, `{}`, "disabled"),
			Entry("missing", true, `{}`, "unexpected status"),
			Entry("partial", true, `{"status":"partial"}`, "partial"),
			Entry("failed", true, `{"status":"failed"}`, "failed"),
			Entry("failed legacy items", true, `{
				"status":"failed","run_id":"a","items":[{"status":"failed"},{"status":"failed"}]
			}`, `unexpected status "failed"; highlight 0 failed; highlight 1 failed`),
			Entry("no highlights", true, `{"status":"completed","run_id":"a","items":[]}`, "at least one highlight"),
			Entry("no backend", true, `{"status":"completed","run_id":"a","items":[{"status":"completed"}]}`, "expected \"cloud_tasks\""),
			Entry("unexpected backend", true, `{
				"status":"completed","run_id":"a","execution_backend":"redis","items":[{"status":"completed"}]
			}`, "expected \"cloud_tasks\""),
			Entry("failed item", true, `{
				"status":"completed","run_id":"a","execution_backend":"cloud_tasks",
				"items":[{"status":"completed"},{"status":"failed"}]
			}`, "highlight 1"),
			Entry("cleanup abandoned", true, `{
				"status":"completed","run_id":"a","execution_backend":"cloud_tasks",
				"items":[{"status":"completed"}],"cleanup_failed":true
			}`, "cleanup failed"),
		)

		It("reports only structured diagnostics for failed highlights in a partial batch", func() {
			reply(true, `{
				"run_id":"a","status":"partial","execution_backend":"cloud_tasks",
				"items":[
					{"status":"completed"},
					{
						"status":"failed","validation_code":"invalid_evidence_range",
						"highlight":{"start":"0:19.7","end":"0:24.7","reason":"private"},
						"error":"private","raw":"private"
					}
				]
			}`, "agentic", "a")
			err := run.waitAnalysisSummary(context.Background(), time.Second)
			Expect(err).To(MatchError(`enrichment a: unexpected status "partial"; highlight 1 start="0:19.7" end="0:24.7" validation_code="invalid_evidence_range" failed`))
			data, err := json.Marshal(run.report.Enrichment.Items)
			Expect(err).NotTo(HaveOccurred())
			Expect(data).To(MatchJSON(`[
				{"status":"completed"},
				{"status":"failed","validation_code":"invalid_evidence_range","highlight":{"start":"0:19.7","end":"0:24.7"}}
			]`))
		})

		DescribeTable("checks actual Agentic use when a light model is requested", func(model, mode string, observed bool, wantErr string) {
			run.opts.ExpectedEnrichmentBackend = ""
			run.opts.ExpectedLightModel = "gemini-helium"
			reply(true, fmt.Sprintf(`{
				"run_id":"a","status":"completed","model":%q,"thinking":"MEDIUM","resolution":"LOW",
				"items":[{"status":"completed","metrics":{"mode":%q,"agentic_observed":%t}}]
			}`, model, mode, observed), "agentic", "a")
			err := run.waitAnalysisSummary(context.Background(), time.Second)
			if wantErr != "" {
				Expect(err).To(MatchError(ContainSubstring(wantErr)))
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(run.report.Enrichment.Model).To(Equal(model))
		},
			Entry("observed without requiring a particular queue", "gemini-helium", "AGENTIC", true, ""),
			Entry("wrong model", "gemini-4-hydrogen", "AGENTIC", true, "agentic settings"),
			Entry("wrong mode", "gemini-helium", "STATIC", false, "AGENTIC mode"),
			Entry("completed without tool use", "gemini-helium", "AGENTIC", false, "media tool"),
		)

		It("waits for the matching summary and cleanup without retaining upload details", func() {
			run.opts.ExpectedSummaryBackend = "redis"
			const completed = `{
				"status":"completed","run_id":"a","execution_backend":"cloud_tasks",
				"items":[{"status":"completed","result":{"evidence":"private"}}],"file_name":"private"
			}`
			reply(true, `{"status":"preparing","run_id":"a"}`, "base", "")
			reply(true, completed, "agentic", "previous")
			reply(true, `{
				"status":"completed","run_id":"a","execution_backend":"cloud_tasks",
				"items":[{"status":"completed"}],"cleanup_pending":true
			}`, "agentic", "a")
			reply(true, completed, "agentic", "a")
			Expect(run.waitAnalysisSummary(context.Background(), 5*time.Second)).To(Succeed())
			Expect(transport.Verify()).To(Succeed())
			Expect(run.report.Enrichment.ExecutionBackend).To(Equal("cloud_tasks"))
			Expect(run.report.Enrichment.CleanupPending).To(BeFalse())
			data, err := json.Marshal(run.report)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).NotTo(ContainSubstring("private"))
		})

		It("requires the agentic stage even when a base summary references this batch", func() {
			run.opts.ExpectedEnrichmentBackend = "redis"
			reply(true, `{
				"status":"completed","run_id":"a","execution_backend":"redis","items":[{"status":"completed"}]
			}`, "base", "a")
			Expect(run.waitAnalysisSummary(context.Background(), time.Second)).To(MatchError(ContainSubstring("agentic observations")))
		})
	})
})

var _ = Describe("waitHardSub", Ordered, ContinueOnFailure, func() {
	const path = "/api/v1/sessions/" + runTestSessionID + "/hardsub-status?profile_id=10"
	const triggerPath = "/api/v1/generate-hardsub"
	var transport *testhelpers.MockTransport
	var run *replayRun

	mockTrigger := func(taskID string) {
		transport.New(runTestAPI).Post(triggerPath).
			MatchBodyContains(`"session_id":"` + runTestSessionID + `"`).
			MatchBodyContains(`"profile_id":10`).
			MatchBodyContains(`"enable_tts":false`).
			Reply(http.StatusAccepted).
			JSON(map[string]string{
				"task_id":    taskID,
				"session_id": runTestSessionID,
			})
	}

	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
	})
	BeforeEach(func() {
		transport.Reset()
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedHardSubBackend = "cloud_tasks"
		client, err := newReplayClient(opts.APIBase, opts.Token, &http.Client{Transport: transport})
		Expect(err).NotTo(HaveOccurred())
		run = &replayRun{
			opts: opts, client: client, out: io.Discard, dir: opts.OutputDir,
			report: &RunReport{SessionID: runTestSessionID},
		}
	})

	DescribeTable("requires a completed, available subtitle-only video from the requested worker",
		func(response, message string) {
			mockTrigger("a")
			transport.New(runTestAPI).Get(path).Reply(200).BodyString(response)
			err := run.waitHardSub(context.Background(), time.Second)
			Expect(err).To(MatchError(ContainSubstring(message)))
			Expect(err.Error()).NotTo(ContainSubstring("private-signature"))
			data, err := json.Marshal(run.report)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).NotTo(ContainSubstring("private-signature"))
		},
		Entry("failed despite an older artifact", `{
			"status":"failed","run_id":"a","available":true,"error":"https://storage.test/?signature=private-signature"
		}`, "failed"),
		Entry("skipped", `{"status":"skipped","run_id":"a"}`, "skipped"),
		Entry("missing run", `{"status":"completed","available":true,"execution_backend":"cloud_tasks"}`, "run_id"),
		Entry("missing artifact", `{"status":"completed","run_id":"a","execution_backend":"cloud_tasks"}`, "available"),
		Entry("missing backend", `{"status":"completed","run_id":"a","available":true}`, "expected \"cloud_tasks\""),
		Entry("wrong worker", `{
			"status":"completed","run_id":"a","available":true,"execution_backend":"redis"
		}`, "expected \"cloud_tasks\""),
		Entry("unexpected narration", `{
			"status":"completed","run_id":"a","available":true,"execution_backend":"cloud_tasks","enable_tts":true
		}`, "TTS"),
		Entry("pending at the shared deadline", `{"status":"pending","run_id":"a"}`, "hardsub timed out"),
	)

	It("requests manual hardsub and waits for the Redis run", func() {
		run.opts.ExpectedHardSubBackend = "redis"
		mockTrigger("a")
		transport.New(runTestAPI).Get(path).Reply(200).BodyString(`{"status":"none"}`)
		transport.New(runTestAPI).Get(path).Reply(200).BodyString(`{"status":"pending","run_id":"a"}`)
		transport.New(runTestAPI).Get(path).Reply(200).BodyString(`{
			"status":"completed","run_id":"a","execution_backend":"redis","available":true,"enable_tts":false
		}`)
		Expect(run.waitHardSub(context.Background(), 3*time.Second)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		Expect(run.report.HardSub.ExecutionBackend).To(Equal("redis"))
	})

	It("rejects a replaced hardsub run", func() {
		mockTrigger("a")
		transport.New(runTestAPI).Get(path).Reply(200).BodyString(`{"status":"running","run_id":"a"}`)
		transport.New(runTestAPI).Get(path).Reply(200).BodyString(`{
			"status":"completed","run_id":"b","execution_backend":"cloud_tasks","available":true
		}`)
		Expect(run.waitHardSub(context.Background(), 2*time.Second)).To(MatchError(ContainSubstring("run_id changed")))
	})

	It("fails when manual hardsub returns an empty task_id", func() {
		mockTrigger("")
		Expect(run.waitHardSub(context.Background(), time.Second)).To(MatchError(ContainSubstring("empty task_id")))
	})

	It("fails when manual hardsub request fails", func() {
		transport.New(runTestAPI).Post(triggerPath).Reply(http.StatusConflict).BodyString(`{"error":"conflict"}`)
		Expect(run.waitHardSub(context.Background(), time.Second)).To(MatchError(ContainSubstring("request manual hardsub")))
	})
})

var _ = Describe("checkVideo", Ordered, ContinueOnFailure, func() {
	const path = "/api/v1/video-download/" + runTestSessionID + "?profile_id=10&kind=hardsubbed"
	var transport *testhelpers.MockTransport
	var run *replayRun

	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
	})
	BeforeEach(func() {
		transport.Reset()
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		client, err := newReplayClient(opts.APIBase, opts.Token, &http.Client{Transport: transport})
		Expect(err).NotTo(HaveOccurred())
		run = &replayRun{
			client: client, dir: opts.OutputDir,
			report: &RunReport{SessionID: runTestSessionID, Fixture: FixtureManifest{FPS: 25}, MergedDurationSecs: 3},
		}
	})

	reply := func(kind string) {
		transport.New(runTestAPI).Get(path).Reply(200).JSON(map[string]string{
			"session_id": runTestSessionID, "kind": kind,
			"download_url": runTestStorage + "/hardsubbed?signature=private-signature",
		})
	}
	It("rejects a merged video returned in place of a hardsubbed video", func() {
		reply("merged")
		Expect(run.checkVideo(context.Background(), "hardsubbed")).To(MatchError(ContainSubstring("identity mismatch")))
	})
	It("omits the signed URL when a storage request fails", func() {
		reply("hardsubbed")
		Expect(run.checkVideo(context.Background(), "hardsubbed")).To(MatchError("download hardsubbed video failed"))
	})
	It("rejects a video shorter than the verified merge", func() {
		_, _, media := runTestFixture(true)
		reply("hardsubbed")
		transport.New(runTestStorage).Get("/hardsubbed").Reply(200).Body(media)
		Expect(run.checkVideo(context.Background(), "hardsubbed")).To(MatchError(ContainSubstring("hardsubbed duration")))
		Expect(run.report.MergedDurationSecs).To(Equal(3.0))
	})
})

var _ = Describe("runReplay", Ordered, ContinueOnFailure, func() {
	var transport *testhelpers.MockTransport
	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
	})
	BeforeEach(func() {
		transport.Reset()
	})

	It("rejects invalid chunk preparation routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedPrepareChunkBackend = "cloud"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_PREPARE_CHUNK_BACKEND")))
	})
	It("rejects invalid chunk analysis routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedChunkAnalysisBackend = "cloud_run_jobs"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_CHUNK_ANALYSIS_BACKEND")))
	})
	It("rejects invalid coordinate routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedCoordinateBackend = "cloud_run_jobs"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_COORDINATE_BACKEND")))
	})
	It("rejects Cloud Tasks as a merge backend before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedMergeBackend = "cloud_tasks"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_MERGE_BACKEND")))
	})
	It("rejects invalid prepare analysis routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedPrepareAnalysisBackend = "cloud"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_PREPARE_ANALYSIS_BACKEND")))
	})
	It("rejects invalid initial video analysis routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedVideoAnalysisBackend = "cloud_run_jobs"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_VIDEO_ANALYSIS_BACKEND")))
	})
	It("rejects invalid Pass 2 poll routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedPass2PollBackend = "cloud_run_jobs"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_PASS2_POLL_BACKEND")))
	})
	It("rejects invalid Pass 2 segment routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedPass2SegmentBackend = "cloud_run_jobs"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_PASS2_SEGMENT_BACKEND")))
	})
	It("rejects invalid finalize routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedFinalizeBackend = "cloud_run_jobs"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_FINALIZE_BACKEND")))
	})
	It("rejects invalid summary routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedSummaryBackend = "cloud"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_SUMMARY_BACKEND")))
	})
	DescribeTable("rejects a different light model before any paid work", func(model string) {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedLightModel = model
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_LIGHT_MODEL")))
	},
		Entry("misspelled model", "gemini-4-helium"),
		Entry("former default", "gemini-4-hydrogen"),
	)
	It("rejects invalid enrichment routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedEnrichmentBackend = "cloud"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_ENRICHMENT_BACKEND")))
	})
	It("rejects invalid hardsub routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedHardSubBackend = "cloud"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_HARDSUB_BACKEND")))
	})
	It("rejects invalid or incomplete injury routing expectations before starting a session", func() {
		opts := runTestOptions("", &runTestClock{now: time.Now()})
		opts.ExpectedInjuryBackend = "cloud"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_INJURY_BACKEND")))
		opts.ExpectedInjuryBackend = "cloud_tasks"
		Expect(runReplay(context.Background(), opts, nil, io.Discard)).To(MatchError(ContainSubstring("LIVE_TEST_INJURIES")))
	})
	It("applies the stage deadline to requests and rejects success arriving after it", func() {
		clock := &runTestClock{now: time.Date(2026, 10, 26, 1, 0, 0, 0, time.UTC)}
		run := &replayRun{opts: RunOptions{Now: clock.current, Wait: clock.wait, PollInterval: time.Second}, report: &RunReport{}, dir: GinkgoT().TempDir()}
		err := run.poll(context.Background(), 5*time.Second, "sensor processing", func(ctx context.Context) (bool, error) {
			_, hasDeadline := ctx.Deadline()
			Expect(hasDeadline).To(BeTrue())
			clock.now = clock.now.Add(6 * time.Second)
			return true, nil
		})
		Expect(err).To(MatchError(ContainSubstring("sensor processing timed out")))
	})
	type replayChecks struct {
		hardSub, injury, lightModel, prepareChunk, chunkAnalysis, coordinate, merge, prepareAnalysis string
		videoAnalysis, pass2Poll, pass2Segment, finalize                                             string
	}
	DescribeTable("replays capture deadlines through real HTTP clients and retains verified videos", func(checks replayChecks) {
		dir, manifest, merged := runTestFixture(true)
		clock := &runTestClock{now: time.Date(2026, 10, 26, 1, 0, 0, 0, time.UTC)}
		opts := runTestOptions(dir, clock)
		opts.ExpectedSummaryBackend = "cloud_tasks"
		opts.ExpectedHardSubBackend = checks.hardSub
		opts.ExpectedInjuryBackend = checks.injury
		if checks.injury != "" {
			opts.Injuries = []string{"Knee"}
		}
		opts.ExpectedLightModel = checks.lightModel
		opts.ExpectedPrepareChunkBackend = checks.prepareChunk
		opts.ExpectedChunkAnalysisBackend = checks.chunkAnalysis
		opts.ExpectedCoordinateBackend = checks.coordinate
		opts.ExpectedMergeBackend = checks.merge
		opts.ExpectedPrepareAnalysisBackend = checks.prepareAnalysis
		opts.ExpectedVideoAnalysisBackend = checks.videoAnalysis
		opts.ExpectedPass2PollBackend = checks.pass2Poll
		opts.ExpectedPass2SegmentBackend = checks.pass2Segment
		opts.ExpectedFinalizeBackend = checks.finalize
		runTestPreflight(transport)
		runTestCreateSession(transport)
		runTestChunkUpload(transport, manifest)
		runTestSensorUpload(transport)
		rows := runTestRows(manifest)
		prefix := "/api/v1/sessions/" + runTestSessionID
		summary, timeline := validationSensor(validationTelemetry())
		summary.RequestID, timeline.Source.RequestID = runTestRequestID, runTestRequestID
		summaryJSON, err := json.Marshal(summary)
		Expect(err).NotTo(HaveOccurred())
		analysis := db.AnalysisResult{SessionID: runTestSessionID, ProfileID: 10, AnalysisType: "wod", Status: "PENDING", SensorSummary: db.JSONDocument(summaryJSON), SensorState: "COMPLETED", SensorVersion: 1}
		transport.New(runTestAPI).Get("/api/v1/chunk-analysis/" + runTestSessionID).Reply(200).JSON(rows)
		transport.New(runTestAPI).Get(prefix + "/sensor-status?profile_id=10").Reply(200).JSON(map[string]string{"request_id": runTestRequestID, "version": "1", "state": "COMPLETED"})
		beforeMerge := timelineResponse{Status: "completed", Timeline: timeline}
		transport.New(runTestAPI).Get(prefix + "/sensor-timeline?profile_id=10").Reply(200).JSON(beforeMerge)
		transport.New(runTestAPI).Get("/api/v1/analysis/" + runTestSessionID).Reply(200).JSON([]db.AnalysisResult{analysis})
		transport.New(runTestAPI).Post("/api/v1/merge-chunks").Reply(202).JSON(map[string]string{"session_id": runTestSessionID, "task_id": "merge"})
		transport.New(runTestAPI).Get("/api/v1/chunk-analysis/" + runTestSessionID).Reply(200).JSON(rows)
		analysis.Status, analysis.Output = "COMPLETED", "Observed workout summary"
		analysis.AnalysisSummary = db.JSONDocument(`{"status":"running","run_id":"base"}`)
		transport.New(runTestAPI).Get("/api/v1/analysis/" + runTestSessionID).Reply(200).JSON([]db.AnalysisResult{analysis})
		activitySummary := activity.Summary{Version: activity.Version, ReviewVersion: activity.Version, Available: true, ReviewState: "completed", CoverageScope: "recorded_chunks", MediaGeneration: "42", SourceVersion: activity.SourceVersion(rows), Reviews: []activity.ReviewedChunk{{ChunkID: 1, State: "completed"}, {ChunkID: 2, State: "completed"}}}
		transport.New(runTestAPI).Get(prefix + "/activity-summary?profile_id=10").Reply(200).JSON(activitySummary)
		afterMerge := beforeMerge
		afterMerge.VideoMapping.Segments = []MappingSegment{{MediaStartMs: 0, MediaEndMs: 1000, CaptureStartMs: 0, CaptureEndMs: 1000}, {MediaStartMs: 1000, MediaEndMs: 2000, CaptureStartMs: 1000, CaptureEndMs: 2000}}
		transport.New(runTestAPI).Get(prefix + "/sensor-timeline?profile_id=10").Reply(200).JSON(afterMerge)
		checkPreparation := checks.prepareChunk != "" || checks.chunkAnalysis != "" || checks.coordinate != "" || checks.merge != "" ||
			checks.prepareAnalysis != "" ||
			checks.videoAnalysis != "" || checks.pass2Poll != "" || checks.pass2Segment != "" || checks.finalize != ""
		if checkPreparation {
			transport.New(runTestAPI).Get(prefix+"/analysis").
				MatchHeader("Authorization", "Bearer "+opts.Token).Reply(200).JSON(map[string]any{
				"session_id": runTestSessionID,
				"chunk_preparation": map[string]any{
					"total": 3, "native_ready": 2, "cloud_tasks_ready": 3, "redis_ready": 0,
					"ai_cloud_tasks": 2, "ai_redis": 0,
					"coordinate_execution_backend":           checks.coordinate,
					"merge_execution_backend":                checks.merge,
					"analysis_preparation_execution_backend": checks.prepareAnalysis,
					"video_analysis_execution_backend":       checks.videoAnalysis,
					"pass2_poll_execution_backend":           checks.pass2Poll,
					"pass2_segment_execution_backend":        checks.pass2Segment,
					"finalize_execution_backend":             checks.finalize,
				},
			})
		}
		summaryPath := prefix + "/agentic-highlights?profile_id=10"
		transport.New(runTestAPI).Get(summaryPath).Reply(200).BodyString(`{
			"enabled":true,"analysis":{"status":"running","run_id":"highlights"},
			"summary":{"status":"completed","run_id":"base","stage":"base","execution_backend":"cloud_tasks","result":{"overview":"base"}}
		}`)
		completed := json.RawMessage(`{
			"status":"completed","run_id":"highlights","model":"gemini-helium","thinking":"MEDIUM","resolution":"LOW",
			"items":[{"status":"completed","metrics":{"mode":"AGENTIC","agentic_observed":true}}]
		}`)
		for _, state := range []string{"completed", "running"} {
			transport.New(runTestAPI).Get(summaryPath).Reply(200).JSON(map[string]any{
				"enabled": true, "analysis": completed,
				"summary": map[string]any{
					"status": state, "run_id": "base", "stage": "base", "execution_backend": "cloud_tasks",
					"result": map[string]string{"overview": "base"},
				},
			})
		}
		finalSummary := json.RawMessage(`{
			"status":"completed","run_id":"final","agentic_run_id":"highlights","stage":"agentic",
			"execution_backend":"cloud_tasks","result":{"overview":"final"}
		}`)
		transport.New(runTestAPI).Get(summaryPath).Reply(200).JSON(map[string]any{
			"enabled": true, "analysis": completed,
			"summary": finalSummary,
		})
		if checks.injury != "" {
			transport.New(runTestAPI).Get(prefix+"/injury-status?profile_id=10").
				MatchHeader("Authorization", "Bearer "+opts.Token).Reply(200).BodyString(`{
					"status":"completed","run_id":"injury-1","execution_backend":"` + checks.injury + `","available":true,"injuries":["Knee"]
				}`)
		}
		transport.New(runTestAPI).Get("/api/v1/video-download/" + runTestSessionID + "?profile_id=10&kind=merged").Reply(200).JSON(map[string]string{"session_id": runTestSessionID, "kind": "merged", "download_url": runTestStorage + "/merged?signature=private-signature"})
		transport.New(runTestStorage).Get("/merged").Reply(200).Body(merged)
		if checks.hardSub != "" {
			transport.New(runTestAPI).Post("/api/v1/generate-hardsub").
				MatchHeader("Authorization", "Bearer "+opts.Token).
				Reply(http.StatusAccepted).
				JSON(map[string]string{"task_id": "sub", "session_id": runTestSessionID})
			transport.New(runTestAPI).Get(prefix+"/hardsub-status?profile_id=10").
				MatchHeader("Authorization", "Bearer "+opts.Token).Reply(200).BodyString(`{
					"status":"completed","run_id":"sub","execution_backend":"cloud_tasks","available":true,"enable_tts":false
				}`)
			transport.New(runTestAPI).Get("/api/v1/video-download/"+runTestSessionID+"?profile_id=10&kind=hardsubbed").
				MatchHeader("Authorization", "Bearer "+opts.Token).Reply(200).JSON(map[string]string{
				"session_id": runTestSessionID, "kind": "hardsubbed",
				"download_url": runTestStorage + "/hardsubbed?signature=private-signature",
			})
			transport.New(runTestStorage).Get("/hardsubbed").Reply(200).Body(merged)
		}
		if checks.lightModel != "" {
			transport.New(runTestAPI).Get(prefix+"/cost?profile_id=10").
				MatchHeader("Authorization", "Bearer "+opts.Token).Reply(200).JSON(map[string]any{
				"session_id": runTestSessionID,
				"by_task_type": []map[string]any{
					{"key": "video:wod-start", "model_tokens": map[string]int{"gemini-helium": 42}},
					{"key": "chunk:analysis", "model_tokens": map[string]int{"gpt-6.2-sol": 20}},
					{"key": "highlight:agentic", "model_tokens": map[string]int{"gemini-helium": 90}},
				},
			})
		}
		transport.New(runTestAPI).Get("/api/v1/profiles/10").Reply(200).JSON(map[string]any{"id": 10, "name": "Live test"})
		var output bytes.Buffer
		Expect(runReplay(context.Background(), opts, &http.Client{Transport: transport}, &output)).To(Succeed())
		Expect(output.String()).To(ContainSubstring("Fixture: " + manifest.SourceSessionID + " (2.0s media / 2.0s capture, 2 chunks)"))
		Expect(transport.Verify()).To(Succeed())
		report, data := runTestReport(opts)
		Expect(report.Status).To(Equal("passed"))
		Expect(report.APICommit).To(Equal("release-under-test"))
		if checks.lightModel != "" {
			Expect(report.ModelTokens["video:wod-start"][checks.lightModel]).To(Equal(int64(42)))
			Expect(report.ModelTokens["highlight:agentic"][checks.lightModel]).To(Equal(int64(90)))
		} else {
			Expect(report.ModelTokens).To(BeNil())
		}
		Expect(string(report.Analysis.AnalysisSummary)).To(MatchJSON(string(finalSummary)))
		Expect(report.MergedDurationSecs).To(BeNumerically("~", 2, 0.001))
		if !checkPreparation {
			Expect(string(data)).NotTo(ContainSubstring("chunk_preparation"))
		} else {
			Expect(report.ChunkPreparation).To(HaveValue(Equal(ChunkPreparationProgress{
				Total: 3, NativeReady: 2, CloudTasksReady: 3, AICloudTasks: 2,
				CoordinateExecutionBackend:          checks.coordinate,
				MergeExecutionBackend:               checks.merge,
				AnalysisPreparationExecutionBackend: checks.prepareAnalysis,
				VideoAnalysisExecutionBackend:       checks.videoAnalysis,
				Pass2PollExecutionBackend:           checks.pass2Poll,
				Pass2SegmentExecutionBackend:        checks.pass2Segment,
				FinalizeExecutionBackend:             checks.finalize,
			})))
		}
		if checks.hardSub == "" {
			Expect(report.HardSub).To(BeNil())
			Expect(string(data)).NotTo(ContainSubstring("hardsub"))
		} else {
			Expect(report.HardSub).To(HaveValue(Equal(HardSubProgress{
				Status: "completed", RunID: "sub", ExecutionBackend: checks.hardSub, Available: true,
			})))
			Expect(report.HardSubDurationSecs).To(BeNumerically("~", 2, 0.001))
			Expect(filepath.Join(opts.OutputDir, runTestSessionID, "hardsubbed.mp4")).To(BeAnExistingFile())
		}
		if checks.injury == "" {
			Expect(report.Injury).To(BeNil())
		} else {
			Expect(report.Injury).To(HaveValue(Equal(InjuryProgress{
				Status: "completed", RunID: "injury-1", ExecutionBackend: checks.injury, Available: true, Injuries: []string{"Knee"},
			})))
		}
		Expect(report.Chunks).To(HaveLen(2))
		Expect(report.Chunks[0].SubmittedAt.Sub(report.StartedAt)).To(Equal(time.Second))
		Expect(report.Chunks[1].SubmittedAt.Sub(report.StartedAt)).To(Equal(2 * time.Second))
		Expect(report.SensorUpload.RequestID).To(Equal(runTestRequestID))
		Expect(report.SensorUpload.Version).To(Equal("1"))
		Expect(report.QualityReview).To(ContainSubstring("Manual review required"))
		Expect(string(data)).NotTo(ContainSubstring("private-test-token"))
		Expect(string(data)).NotTo(ContainSubstring("private-signature"))
		requests := transport.Requests()
		lastComplete := -1
		chunkIndex := 0
		for i, request := range requests {
			u, err := url.Parse(request.URL)
			Expect(err).NotTo(HaveOccurred())
			if u.Host == "storage.test" {
				Expect(request.Headers.Get("Authorization")).To(BeEmpty())
			}
			if request.Method == http.MethodPut {
				if u.Path == "/sensor" {
					Expect(request.Headers.Get("X-Goog-Meta-Test")).To(Equal("required"))
				}
			}
			if u.Path == "/api/v1/chunk-complete" {
				var body map[string]any
				Expect(json.Unmarshal(request.Body, &body)).To(Succeed())
				Expect(body["client_chunk_id"]).To(Equal(fmt.Sprintf("chunk_%03d", chunkIndex+1)))
				Expect(body["capture_order"]).To(Equal(float64(chunkIndex + 1)))
				Expect(body["profile_id"]).To(Equal(float64(10)))
				Expect(body["start_secs"]).To(Equal(float64(chunkIndex)))
				Expect(body["end_secs"]).To(Equal(float64(chunkIndex + 1)))
				Expect(body["heart_rate_bpm"]).To(Equal(float64(manifest.Chunks[chunkIndex].HeartRateBPM)))
				putIndex := runTestRequestIndex(requests, http.MethodPut, fmt.Sprintf("/chunk-%d", chunkIndex))
				Expect(putIndex).To(BeNumerically("<", i))
				lastComplete, chunkIndex = i, chunkIndex+1
			}
		}
		createSessionIndex := runTestRequestIndex(requests, http.MethodPost, "/api/v1/sessions")
		firstUploadURLIndex := runTestRequestIndex(requests, http.MethodPost, "/api/v1/upload-url")
		Expect(createSessionIndex).To(BeNumerically(">=", 0))
		Expect(createSessionIndex).To(BeNumerically("<", firstUploadURLIndex))
		sensorPrepare := runTestRequestIndex(requests, http.MethodPost, prefix+"/sensor-upload")
		sensorComplete := runTestRequestIndex(requests, http.MethodPost, prefix+"/sensor-complete")
		sensorTimeline := runTestRequestIndex(requests, http.MethodGet, prefix+"/sensor-timeline")
		mergeIndex := runTestRequestIndex(requests, http.MethodPost, "/api/v1/merge-chunks")
		Expect(lastComplete).To(BeNumerically("<", sensorPrepare))
		Expect(sensorPrepare).To(BeNumerically("<", runTestRequestIndex(requests, http.MethodPut, "/sensor")))
		Expect(runTestRequestIndex(requests, http.MethodPut, "/sensor")).To(BeNumerically("<", sensorComplete))
		Expect(sensorComplete).To(BeNumerically("<", sensorTimeline))
		Expect(sensorTimeline).To(BeNumerically("<", mergeIndex))
		var mergeBody map[string]any
		Expect(json.Unmarshal(requests[mergeIndex].Body, &mergeBody)).To(Succeed())
		Expect(mergeBody["enable_tts"]).NotTo(Equal(true))
		Expect(mergeBody["expected_chunk_count"]).To(Equal(float64(2)))
		Expect(mergeBody["chunks"]).To(Equal([]any{
			map[string]any{"chunk_id": "1", "source_generation": "100"},
			map[string]any{"chunk_id": "2", "source_generation": "101"},
		}))
	},
		Entry("default merge only", replayChecks{}),
		Entry("checking Cloud Tasks hardsub", replayChecks{hardSub: "cloud_tasks"}),
		Entry("checking Cloud Tasks injury analysis independently", replayChecks{injury: "cloud_tasks"}),
		Entry("checking ordinary and Agentic Helium usage together", replayChecks{lightModel: "gemini-helium"}),
		Entry("including Cloud Tasks native and normalized chunks", replayChecks{prepareChunk: "cloud_tasks"}),
		Entry("checking Cloud Tasks chunk analysis independently", replayChecks{chunkAnalysis: "cloud_tasks"}),
		Entry("checking Cloud Tasks coordination independently", replayChecks{coordinate: "cloud_tasks"}),
		Entry("checking the Cloud Run merge independently", replayChecks{merge: "cloud_run_jobs"}),
		Entry("checking Cloud Tasks prepare analysis independently", replayChecks{prepareAnalysis: "cloud_tasks"}),
		Entry("checking Cloud Run Job prepare analysis independently", replayChecks{prepareAnalysis: "cloud_run_jobs"}),
		Entry("checking Cloud Tasks initial video analysis independently", replayChecks{videoAnalysis: "cloud_tasks"}),
		Entry("checking Redis initial analysis with Cloud Tasks polling", replayChecks{videoAnalysis: "redis", pass2Poll: "cloud_tasks"}),
		Entry("checking Cloud Tasks polling independently", replayChecks{pass2Poll: "cloud_tasks"}),
		Entry("checking Cloud Tasks segments without polling", replayChecks{pass2Segment: "cloud_tasks"}),
		Entry("checking Redis segments after Cloud Tasks polling", replayChecks{pass2Poll: "cloud_tasks", pass2Segment: "redis"}),
		Entry("checking Cloud Tasks finalization independently", replayChecks{finalize: "cloud_tasks"}),
		Entry("checking a Redis finalizer after Cloud Tasks polling", replayChecks{pass2Poll: "cloud_tasks", finalize: "redis"}),
		Entry("checking a Redis merge and poll after Cloud Tasks preparation", replayChecks{
			prepareChunk: "cloud_tasks", merge: "redis", pass2Poll: "redis",
		}),
		Entry("checking Helium usage with all media routing options", replayChecks{
			hardSub: "cloud_tasks", injury: "cloud_tasks", lightModel: "gemini-helium", prepareChunk: "cloud_tasks", chunkAnalysis: "cloud_tasks",
			coordinate: "cloud_tasks", merge: "cloud_run_jobs", prepareAnalysis: "cloud_tasks", videoAnalysis: "cloud_tasks", pass2Poll: "cloud_tasks", pass2Segment: "cloud_tasks", finalize: "cloud_tasks",
		}),
	)

	DescribeTable("stops before uploading when profile access is rejected",
		func(status int) {
			dir, _, _ := runTestFixture(false)
			clock := &runTestClock{now: time.Date(2026, 10, 26, 1, 0, 0, 0, time.UTC)}
			opts := runTestOptions(dir, clock)
			transport.New(runTestAPI).Get("/api/v1/profiles/10").Reply(status).JSON(map[string]string{"error": "access denied"})
			err := runReplay(context.Background(), opts, &http.Client{Transport: transport}, io.Discard)
			Expect(err).To(MatchError(ContainSubstring(fmt.Sprintf("HTTP %d", status))))
			Expect(transport.Verify()).To(Succeed())
			for _, request := range transport.Requests() {
				Expect(request.Method).To(Equal(http.MethodGet))
			}
			report, _ := runTestReport(opts)
			Expect(report.Status).To(Equal("failed"))
			Expect(report.Stages[len(report.Stages)-1].Name).To(Equal("authenticate"))
		},
		Entry("expired token", http.StatusUnauthorized),
		Entry("different profile owner", http.StatusForbidden),
	)

	It("retains sensor upload identity and report when processing fails without submitting merge", func() {
		dir, manifest, _ := runTestFixture(false)
		clock := &runTestClock{now: time.Date(2026, 10, 26, 1, 0, 0, 0, time.UTC)}
		opts := runTestOptions(dir, clock)
		runTestPreflight(transport)
		runTestCreateSession(transport)
		runTestChunkUpload(transport, manifest)
		runTestSensorUpload(transport)
		transport.New(runTestAPI).Get("/api/v1/chunk-analysis/" + runTestSessionID).Reply(200).JSON(runTestRows(manifest))
		transport.New(runTestAPI).Get("/api/v1/sessions/" + runTestSessionID + "/sensor-status?profile_id=10").Reply(200).JSON(map[string]string{"request_id": runTestRequestID, "version": "1", "state": "FAILED", "last_error_code": "QUALITY_CHECK_FAILED"})
		err := runReplay(context.Background(), opts, &http.Client{Transport: transport}, io.Discard)
		Expect(err).To(MatchError(ContainSubstring("QUALITY_CHECK_FAILED")))
		Expect(transport.Verify()).To(Succeed())
		Expect(runTestRequestIndex(transport.Requests(), http.MethodPost, "/api/v1/merge-chunks")).To(Equal(-1))
		report, _ := runTestReport(opts)
		Expect(report.Status).To(Equal("failed"))
		Expect(report.SensorUpload.RequestID).To(Equal(runTestRequestID))
		Expect(report.SensorUpload.Version).To(Equal("1"))
		Expect(report.Stages[len(report.Stages)-1].Name).To(Equal("sensor"))
		raw, err := os.ReadFile(filepath.Join(opts.OutputDir, runTestSessionID, "sensor.ndjson"))
		Expect(err).NotTo(HaveOccurred())
		Expect(digest(raw)).To(Equal(report.SensorUpload.SHA256))
	})

	It("bounds pending sensor processing by its virtual deadline and preserves failed evidence", func() {
		dir, manifest, _ := runTestFixture(false)
		clock := &runTestClock{now: time.Date(2026, 10, 26, 1, 0, 0, 0, time.UTC)}
		opts := runTestOptions(dir, clock)
		opts.SensorTimeout = 2 * time.Second
		runTestPreflight(transport)
		runTestCreateSession(transport)
		runTestChunkUpload(transport, manifest)
		runTestSensorUpload(transport)
		for range 2 {
			transport.New(runTestAPI).Get("/api/v1/chunk-analysis/" + runTestSessionID).Reply(200).JSON(runTestRows(manifest))
			transport.New(runTestAPI).Get("/api/v1/sessions/" + runTestSessionID + "/sensor-status?profile_id=10").Reply(200).JSON(map[string]string{"request_id": runTestRequestID, "version": "1", "state": "RUNNING"})
		}
		err := runReplay(context.Background(), opts, &http.Client{Transport: transport}, io.Discard)
		Expect(err).To(MatchError(ContainSubstring("sensor processing timed out")))
		Expect(transport.Verify()).To(Succeed())
		report, _ := runTestReport(opts)
		Expect(report.EndedAt.Sub(report.StartedAt)).To(Equal(4 * time.Second))
		Expect(report.Status).To(Equal("failed"))
		Expect(runTestRequestIndex(transport.Requests(), http.MethodPost, "/api/v1/merge-chunks")).To(Equal(-1))
	})

	It("rejects a result that switches the prefix of an already uploaded chunk", func() {
		dir, manifest, _ := runTestFixture(false)
		opts := runTestOptions(dir, &runTestClock{now: time.Now()})
		runTestPreflight(transport)
		runTestCreateSession(transport)
		runTestChunkUpload(transport, manifest)
		runTestSensorUpload(transport)
		rows := runTestRows(manifest)
		rows[0].FilePath = strings.Replace(rows[0].FilePath, "/videos/", "/tmp/", 1)
		transport.New(runTestAPI).Get("/api/v1/chunk-analysis/" + runTestSessionID).Reply(200).JSON(rows)

		err := runReplay(context.Background(), opts, &http.Client{Transport: transport}, io.Discard)
		Expect(err).To(MatchError(ContainSubstring("does not match an uploaded object")))
		Expect(transport.Verify()).To(Succeed())
	})

	It("records a late submission while preserving the following capture deadline", func() {
		dir, manifest, _ := runTestFixture(false)
		start := time.Date(2026, 10, 26, 1, 0, 0, 0, time.UTC)
		clock := &runTestClock{now: start}
		opts := runTestOptions(dir, clock)
		late := true
		opts.Wait = func(ctx context.Context, delay time.Duration) error {
			if late {
				delay += 250 * time.Millisecond
				late = false
			}
			return clock.wait(ctx, delay)
		}
		runTestChunkUpload(transport, manifest)
		client, err := newReplayClient(opts.APIBase, opts.Token, &http.Client{Transport: transport})
		Expect(err).NotTo(HaveOccurred())
		report := &RunReport{SessionID: runTestSessionID, Fixture: manifest, Chunks: []ChunkProgress{}}
		run := &replayRun{opts: opts, client: client, report: report, dir: GinkgoT().TempDir(), out: io.Discard}
		Expect(run.uploadChunks(context.Background(), start)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		Expect(report.Chunks[0].SubmissionDelayMs).To(Equal(int64(250)))
		Expect(report.Chunks[0].ScheduledAt.Sub(start)).To(Equal(time.Second))
		Expect(report.Chunks[1].SubmissionDelayMs).To(Equal(int64(0)))
		Expect(report.Chunks[1].SubmittedAt.Sub(start)).To(Equal(2 * time.Second))
		Expect(strings.TrimSpace(report.SessionID)).To(Equal(runTestSessionID))
	})
})
