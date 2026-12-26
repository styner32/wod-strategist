package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
)

var _ = Describe("injury:analysis", Ordered, ContinueOnFailure, func() {
	const (
		sid            = "WOD-20261222-01JINJURYCLOUDDISPATCH000"
		api            = "https://cloudtasks.googleapis.com"
		queuePath      = "projects/test/locations/test/queues/injury-analysis"
		endpoint       = "/v2/" + queuePath + "/tasks"
		filePath       = "gs://test-bucket/videos/sess-injury-cloud/merged.mp4"
		injuryResponse = "무릎 정렬이 무너지는 구간이 관찰됩니다."
	)
	ctx := context.Background()
	var w *Worker
	var transport *testhelpers.MockTransport
	var geminiTransport *testhelpers.MockTransport
	var profileID uint

	BeforeAll(func() {
		transport = testhelpers.NewTaskTransport()
		client, err := testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		geminiTransport = testhelpers.NewMockTransport()
		w = NewWorker(ensureWorkerTestDB(), client, "test-bucket", newTestGeminiClient(geminiTransport), newTestTaskClient(transport), zap.NewNop())
	})
	BeforeEach(func() {
		transport.Reset()
		geminiTransport.Reset()
		testhelpers.CleanupDB(w.DB)
		profileID = testhelpers.CreateProfile(w.DB, &db.Profile{}).ID
	})
	AfterEach(func() {
		Expect(transport.Verify()).To(Succeed())
		Expect(geminiTransport.Verify()).To(Succeed())
	})

	load := func() InjuryProcessing {
		GinkgoHelper()
		var analysis db.AnalysisResult
		Expect(w.DB.Select("injury_processing").Where("profile_id = ? AND session_id = ?", profileID, sid).
			Take(&analysis).Error).To(Succeed())
		var state InjuryProcessing
		if len(analysis.InjuryProcessing) > 0 {
			Expect(json.Unmarshal(analysis.InjuryProcessing, &state)).To(Succeed())
		}
		return state
	}
	delivery := func(id string) []byte {
		GinkgoHelper()
		return capturedTaskDelivery(transport, queuePath, id, "900s")
	}
	dispatch := func(body []byte) int {
		rec := httptest.NewRecorder()
		w.NewHTTPTaskHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
		return rec.Code
	}
	seedCompleted := func(expiresAt *time.Time, state InjuryProcessing) db.AnalysisResult {
		GinkgoHelper()
		rawState, err := json.Marshal(state)
		Expect(err).NotTo(HaveOccurred())
		return testhelpers.CreateAnalysisResult(w.DB, &db.AnalysisResult{
			ProfileID:           profileID,
			SessionID:           sid,
			AnalysisType:        db.AnalysisTypeWOD,
			Status:              "COMPLETED",
			Output:              "WOD analysis output\n```injury_timestamps\n[{\"start\":\"0:32\",\"end\":\"0:45\",\"reason\":\"무릎 내전\"}]\n```",
			GeminiFileURI:       "https://generativelanguage.googleapis.com/files/fresh-video",
			GeminiFileName:      "files/fresh-video",
			GeminiMIMEType:      "video/mp4",
			GeminiFileExpiresAt: expiresAt,
			InjuryProcessing:    db.JSONDocument(rawState),
		})
	}
	expire := func(id, status string) {
		GinkgoHelper()
		state := load()
		Expect(state.RunID).To(Equal(id))
		state.Status = status
		past := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
		state.NextCheckAt = &past
		Expect(saveInjuryProcessing(w.DB.Model(&db.AnalysisResult{}).Where("session_id = ?", sid), state)).To(Succeed())
	}

	It("prepares an outbox with completed WOD analysis, reuses a fresh Gemini file, ignores duplicates, and keeps parent fields intact", func() {
		transport.New(api).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
		expires := time.Now().UTC().Add(4 * time.Hour)
		result := &db.AnalysisResult{
			ProfileID:           profileID,
			SessionID:           sid,
			AnalysisType:        db.AnalysisTypeWOD,
			Status:              "COMPLETED",
			Output:              "Main WOD output\n```injury_timestamps\n[{\"start\":\"0:32\",\"end\":\"0:45\",\"reason\":\"knee valgus\"}]\n```",
			GeminiFileURI:       "https://generativelanguage.googleapis.com/files/fresh-video",
			GeminiFileName:      "files/fresh-video",
			GeminiMIMEType:      "video/mp4",
			GeminiFileExpiresAt: &expires,
			AvailableVideos:     db.CommaStringArray{"merged"},
		}
		payload := VideoAnalysisPayload{SessionID: sid, ProfileID: profileID, FilePath: filePath, Injuries: []string{"Knee"}}
		Expect(w.scopedSessionWorker(ctx).persistVideoAnalysisCompleted(ctx, payload, result)).To(Succeed())

		var before db.AnalysisResult
		Expect(w.DB.Where("profile_id = ? AND session_id = ?", profileID, sid).Take(&before).Error).To(Succeed())
		state := load()
		Expect(state.RunID).To(HavePrefix("injury-"))
		Expect(state.Status).To(Equal("pending"))
		Expect(state.QueueBackend).To(Equal("cloud_tasks"))
		Expect(state.ExecutionBackend).To(BeEmpty())
		Expect(state.Injuries).To(Equal([]string{"Knee"}))
		Expect(state.FocusTimestamps).To(ContainSubstring("0:32"))
		Expect(testhelpers.CloudTaskRequests(transport)).To(ConsistOf(
			HaveField("Type", TypeAnalysisSummary),
			HaveField("Type", TypeInjuryAnalysis),
		))

		body := delivery(state.RunID)
		var env CloudTasksTaskEnvelope
		Expect(json.Unmarshal(body, &env)).To(Succeed())
		Expect(env.MaxRetry).To(BeZero())
		Expect(env.TimeoutSeconds).To(Equal(int64(900)))

		mockGeminiGenerateContent(geminiTransport, gemini.ModelCarbon4, injuryResponse).
			MatchHeader("X-Goog-Api-Key", testGeminiAPIKey)
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		Expect(geminiTransport.Requests()).To(HaveLen(1))

		afterState := load()
		Expect(afterState.Status).To(Equal("completed"))
		Expect(afterState.ExecutionBackend).To(Equal("cloud_tasks"))
		Expect(afterState.NextCheckAt).To(BeNil())

		var after db.AnalysisResult
		Expect(w.DB.Where("profile_id = ? AND session_id = ?", profileID, sid).Take(&after).Error).To(Succeed())
		Expect(after.Status).To(Equal("COMPLETED"))
		Expect(after.Output).To(Equal(before.Output))
		Expect(after.UpdatedAt).To(Equal(before.UpdatedAt))
		Expect(after.InjuryOutput).To(ContainSubstring("0:32 ~ 0:45"))
		Expect(after.InjuryOutput).To(ContainSubstring(injuryResponse))
		var count int64
		Expect(w.DB.Model(&db.AnalysisResult{}).Where("session_id = ?", sid).Count(&count).Error).To(Succeed())
		Expect(count).To(Equal(int64(1)))
	})

	It("reuses a fresh Gemini file and merges nearby focus intervals in one request", func() {
		expires := time.Now().UTC().Add(2 * time.Hour)
		const focus = `[{"start":"0:10","end":"0:16","reason":"first"},{"start":"0:18","end":"0:25","reason":"second"}]`
		before := seedCompleted(&expires, InjuryProcessing{
			RunID: "injury-prev", Status: "failed", QueueBackend: "cloud_tasks",
			FilePath: filePath, Injuries: []string{"Knee", "Shoulder"}, FocusTimestamps: focus,
		})
		id, err := ResumeInjuryAnalysis(ctx, w.DB, w.QueueClient, profileID, sid, "injury-prev")
		Expect(err).NotTo(HaveOccurred())
		tasks := testhelpers.CloudTaskRequests(transport)
		Expect(tasks).To(HaveLen(1))
		Expect(tasks[0].Type).To(Equal(TypeInjuryAnalysis))
		var payload InjuryAnalysisPayload
		Expect(json.Unmarshal(tasks[0].Payload, &payload)).To(Succeed())
		Expect(payload.RunID).To(Equal(id))
		Expect(payload.SessionID).To(Equal(sid))
		Expect(payload.ProfileID).To(Equal(profileID))
		Expect(payload.FilePath).To(Equal(filePath))
		Expect(payload.Injuries).To(Equal([]string{"Knee", "Shoulder"}))
		Expect(payload.FocusTimestamps).To(Equal(focus))
		Expect(payload.GeminiFileURI).To(Equal(before.GeminiFileURI))
		mockGeminiGenerateContent(geminiTransport, gemini.ModelCarbon4, injuryResponse).
			MatchHeader("X-Goog-Api-Key", testGeminiAPIKey).
			MatchBodyContains(`"startOffset":"10s"`).
			MatchBodyContains(`"endOffset":"25s"`)
		Expect(dispatch(delivery(id))).To(Equal(http.StatusOK))
		Expect(transport.Requests()).To(HaveLen(1))
		Expect(geminiTransport.Requests()).To(HaveLen(1))
		var after db.AnalysisResult
		Expect(w.DB.First(&after, before.ID).Error).To(Succeed())
		Expect(after.InjuryOutput).To(ContainSubstring("0:10 ~ 0:25"))
		Expect(after.InjuryOutput).To(ContainSubstring(injuryResponse))
	})

	It("deletes the temporary Gemini file and records a failure when the response has no candidates", func() {
		before := seedCompleted(nil, InjuryProcessing{
			RunID: "injury-prev", Status: "failed", QueueBackend: "cloud_tasks",
			FilePath: filePath, Injuries: []string{"Knee"}, FocusTimestamps: "[]",
		})
		id, err := ResumeInjuryAnalysis(ctx, w.DB, w.QueueClient, profileID, sid, "injury-prev")
		Expect(err).NotTo(HaveOccurred())
		testhelpers.MockGCSDownload(transport, filePath)
		mockGeminiFileUpload(geminiTransport, "files/mock-injury", "")
		geminiTransport.New(testGeminiBaseURL).
			Post("/v1beta/models/" + gemini.ModelCarbon4 + ":generateContent").
			Reply(http.StatusOK).JSON(map[string]any{"candidates": []map[string]any{}})
		mockGeminiFileDelete(geminiTransport, "files/mock-injury")
		Expect(dispatch(delivery(id))).To(Equal(http.StatusOK))
		failed := load()
		Expect(failed.Status).To(Equal("failed"))
		Expect(failed.SafeError).To(Equal("INJURY_ANALYSIS_FAILED"))
		var after db.AnalysisResult
		Expect(w.DB.First(&after, before.ID).Error).To(Succeed())
		Expect(after.Output).To(Equal(before.Output))
		Expect(after.InjuryOutput).To(BeEmpty())
	})

	It("rejects an invalid reserved file path before calling storage or Gemini", func() {
		state := InjuryProcessing{
			RunID: "injury-bad-path", Status: "pending", QueueBackend: "cloud_tasks",
			FilePath: "/local/path/video.mp4", Injuries: []string{"Knee"},
		}
		seedCompleted(nil, state)
		Expect(dispatchInjuryAnalysis(ctx, w.DB, w.QueueClient, state, InjuryAnalysisPayload{
			RunID: state.RunID, ProfileID: profileID, SessionID: sid, FilePath: state.FilePath,
		})).To(Succeed())
		Expect(dispatch(delivery(state.RunID))).To(Equal(http.StatusOK))
		failed := load()
		Expect(failed.Status).To(Equal("failed"))
		Expect(failed.SafeError).To(Equal("INVALID_FILE_PATH"))
		Expect(transport.Requests()).To(HaveLen(1))
		Expect(geminiTransport.Requests()).To(BeEmpty())
	})

	It("does not replay pending or failed attempts when the same WOD result is published twice", func() {
		expires := time.Now().UTC().Add(2 * time.Hour)
		result := seedCompleted(&expires, InjuryProcessing{})
		payload := VideoAnalysisPayload{
			SessionID: sid, ProfileID: profileID, FilePath: filePath,
			SourceGeneration: 77, Injuries: []string{"Knee"},
		}
		transport.New(api).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
		Expect(w.persistVideoAnalysisCompleted(ctx, payload, &result)).To(Succeed())
		pending := load()
		Expect(pending.SourceGeneration).To(Equal(int64(77)))
		Expect(w.persistVideoAnalysisCompleted(ctx, payload, &result)).To(Succeed())
		Expect(load()).To(Equal(pending))
		Expect(testhelpers.CloudTaskRequests(transport)).To(HaveLen(2))

		// A segment heading alone must not make the analysis available.
		mockGeminiGenerateContent(geminiTransport, gemini.ModelCarbon4, "  ")
		Expect(dispatch(delivery(pending.RunID))).To(Equal(http.StatusOK))
		failed := load()
		Expect(failed.Status).To(Equal("failed"))
		Expect(w.persistVideoAnalysisCompleted(ctx, payload, &result)).To(Succeed())
		Expect(load()).To(Equal(failed))
		Expect(testhelpers.CloudTaskRequests(transport)).To(HaveLen(2))

		payload.SourceGeneration++
		transport.New(api).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
		Expect(w.persistVideoAnalysisCompleted(ctx, payload, &result)).To(Succeed())
		Expect(load().RunID).NotTo(Equal(failed.RunID))
		Expect(testhelpers.CloudTaskRequests(transport)).To(HaveLen(3))
	})

	DescribeTable("ignores a pending delivery for an earlier generation of the same video", func(keepInjuries bool) {
		expires := time.Now().UTC().Add(2 * time.Hour)
		result := seedCompleted(&expires, InjuryProcessing{})
		payload := VideoAnalysisPayload{
			SessionID: sid, ProfileID: profileID, FilePath: filePath,
			SourceGeneration: 77, Injuries: []string{"Knee"},
		}
		transport.New(api).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
		Expect(w.persistVideoAnalysisCompleted(ctx, payload, &result)).To(Succeed())
		old := load()
		body := delivery(old.RunID)

		payload.SourceGeneration++
		if keepInjuries {
			transport.New(api).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
		} else {
			payload.Injuries = nil
		}
		Expect(w.persistVideoAnalysisCompleted(ctx, payload, &result)).To(Succeed())
		current := load()
		Expect(current.RunID).NotTo(Equal(old.RunID))
		if keepInjuries {
			Expect(current.SourceGeneration).To(Equal(payload.SourceGeneration))
		} else {
			Expect(current.RunID).To(BeEmpty())
			_, err := ResumeInjuryAnalysis(ctx, w.DB, w.QueueClient, profileID, sid, "")
			Expect(err).To(MatchError(ErrInjuryNotApplicable))
		}
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		Expect(geminiTransport.Requests()).To(BeEmpty())
		Expect(load()).To(Equal(current))
	},
		Entry("replacement has injury inputs", true),
		Entry("replacement has no injury inputs", false),
	)

	It("records an independent failure and returns HTTP 200 without modifying completed WOD analysis", func() {
		expires := time.Now().UTC().Add(2 * time.Hour)
		seedCompleted(&expires, InjuryProcessing{
			RunID: "injury-fail-1", Status: "failed", QueueBackend: "cloud_tasks",
			FilePath: filePath, Injuries: []string{"Knee"},
		})
		transport.New(api).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
		runID, err := ResumeInjuryAnalysis(ctx, w.DB, w.QueueClient, profileID, sid, "")
		Expect(err).NotTo(HaveOccurred())
		body := delivery(runID)

		geminiTransport.New("https://generativelanguage.googleapis.com").
			Post("/v1beta/models/" + gemini.ModelCarbon4 + ":generateContent").
			Reply(http.StatusOK).JSON(map[string]any{"candidates": []any{}})
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		Expect(geminiTransport.Requests()).To(HaveLen(1))

		failed := load()
		Expect(failed.RunID).To(Equal(runID))
		Expect(failed.Status).To(Equal("failed"))
		Expect(failed.ExecutionBackend).To(Equal("cloud_tasks"))
		Expect(failed.SafeError).To(Equal("INJURY_ANALYSIS_FAILED"))
		Expect(failed.NextCheckAt).To(BeNil())

		var analysis db.AnalysisResult
		Expect(w.DB.Where("profile_id = ? AND session_id = ?", profileID, sid).Take(&analysis).Error).To(Succeed())
		Expect(analysis.Status).To(Equal("COMPLETED"))
		Expect(analysis.Output).To(ContainSubstring("WOD analysis output"))
		Expect(analysis.InjuryOutput).To(BeEmpty())
	})

	It("re-uploads from GCS on manual resume when the Gemini file is expired and validates resume eligibility", func() {
		_, err := ResumeInjuryAnalysis(ctx, w.DB, w.QueueClient, profileID, sid, "")
		Expect(err).To(MatchError(ErrInjuryAnalysisNotReady))

		expired := time.Now().UTC().Add(-time.Minute)
		seedCompleted(&expired, InjuryProcessing{})
		_, err = ResumeInjuryAnalysis(ctx, w.DB, w.QueueClient, profileID, sid, "")
		Expect(err).To(MatchError(ErrInjuryNotApplicable))

		Expect(saveInjuryProcessing(w.DB.Model(&db.AnalysisResult{}).Where("session_id = ?", sid), InjuryProcessing{
			RunID: "injury-old", Status: "failed", QueueBackend: "cloud_tasks",
			FilePath: filePath, SourceGeneration: 77, Injuries: []string{"Shoulder"},
		})).To(Succeed())
		transport.New(api).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
		runID, err := ResumeInjuryAnalysis(ctx, w.DB, w.QueueClient, profileID, sid, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(runID).NotTo(Equal("injury-old"))

		// Idempotent while pending.
		sameID, err := ResumeInjuryAnalysis(ctx, w.DB, w.QueueClient, profileID, sid, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(sameID).To(Equal(runID))
		Expect(transport.Requests()).To(HaveLen(1))

		body := delivery(runID)
		var env CloudTasksTaskEnvelope
		Expect(json.Unmarshal(body, &env)).To(Succeed())
		var p InjuryAnalysisPayload
		Expect(json.Unmarshal(env.Payload, &p)).To(Succeed())
		Expect(p.GeminiFileURI).To(BeEmpty())

		transport.New(testhelpers.GCSBaseURL).
			Get("/test-bucket/videos/sess-injury-cloud/merged.mp4?generation=77").
			Reply(http.StatusOK).Body([]byte{0x00})
		mockGeminiFileUpload(geminiTransport, "files/reuploaded", "")
		mockGeminiGenerateContent(geminiTransport, gemini.ModelCarbon4, injuryResponse).
			MatchHeader("X-Goog-Api-Key", testGeminiAPIKey)
		mockGeminiFileDelete(geminiTransport, "files/reuploaded").
			MatchHeader("X-Goog-Api-Key", testGeminiAPIKey)
		Expect(dispatch(body)).To(Equal(http.StatusOK))
		Expect(load().Status).To(Equal("completed"))
		var result db.AnalysisResult
		Expect(w.DB.Where("profile_id = ? AND session_id = ?", profileID, sid).Take(&result).Error).To(Succeed())
		Expect(result.Output).To(ContainSubstring("WOD analysis output"))
		Expect(result.InjuryOutput).To(ContainSubstring("0:32 ~ 0:45"))
		Expect(result.InjuryOutput).To(ContainSubstring(injuryResponse))
	})

	It("marks definite enqueue rejection as ENQUEUE_FAILED", func() {
		expires := time.Now().UTC().Add(2 * time.Hour)
		seedCompleted(&expires, InjuryProcessing{
			RunID: "injury-prev", Status: "failed", QueueBackend: "cloud_tasks",
			FilePath: filePath, Injuries: []string{"Knee"},
		})
		transport.New(api).Post(endpoint).Reply(http.StatusForbidden).BodyString("{}")
		_, err := ResumeInjuryAnalysis(ctx, w.DB, w.QueueClient, profileID, sid, "")
		Expect(err).To(HaveOccurred())
		failed := load()
		Expect(failed.Status).To(Equal("failed"))
		Expect(failed.SafeError).To(Equal("ENQUEUE_FAILED"))
		Expect(failed.ExecutionBackend).To(BeEmpty())
	})

	DescribeTable("reconciles uncertain enqueue responses without resubmitting", func(status int, want, safeError string) {
		expires := time.Now().UTC().Add(2 * time.Hour)
		seedCompleted(&expires, InjuryProcessing{
			RunID: "injury-prev", Status: "failed", QueueBackend: "cloud_tasks",
			FilePath: filePath, Injuries: []string{"Knee"},
		})
		transport.New(api).Post(endpoint).Reply(http.StatusGatewayTimeout).BodyString("{}")
		runID, err := ResumeInjuryAnalysis(ctx, w.DB, w.QueueClient, profileID, sid, "")
		Expect(err).NotTo(HaveOccurred())
		expire(runID, "pending")
		transport.New(api).Get(endpoint + "/" + sanitizeCloudTaskID(runID)).Reply(status).BodyString("{}")
		err = w.recoverInjuryAnalyses(ctx)
		if status == http.StatusForbidden || status == http.StatusServiceUnavailable {
			Expect(err).To(HaveOccurred())
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(w.recoverInjuryAnalyses(ctx)).To(Succeed())
		state := load()
		Expect(state.Status).To(Equal(want))
		Expect(state.SafeError).To(Equal(safeError))
		Expect(state.NextCheckAt == nil).To(Equal(want == "failed"))
		Expect(transport.Requests()).To(HaveLen(2))
	},
		Entry("found", http.StatusOK, "pending", ""),
		Entry("transient lookup failure", http.StatusServiceUnavailable, "pending", ""),
		Entry("permission denied", http.StatusForbidden, "failed", "DELIVERY_LOOKUP_FAILED"),
		Entry("missing", http.StatusNotFound, "failed", "DELIVERY_MISSING"),
	)

	DescribeTable("retires Redis work without invoking Gemini and preserves the input for manual Cloud resume", func(status string) {
		expires := time.Now().UTC().Add(2 * time.Hour)
		seedCompleted(&expires, InjuryProcessing{
			RunID: "redis-run", Status: status, QueueBackend: "redis", NextCheckAt: &expires,
			FilePath: filePath, Injuries: []string{"Knee"}, SourceGeneration: 123,
		})
		Expect(w.recoverInjuryAnalyses(ctx)).To(Succeed())
		failed := load()
		Expect(failed.Status).To(Equal("failed"))
		Expect(failed.SafeError).To(Equal(RedisQueueDisabledCode))
		Expect(failed.NextCheckAt).To(BeNil())
		Expect(transport.Requests()).To(BeEmpty())

		transport.New(api).Post(endpoint).Reply(http.StatusOK).BodyString("{}")
		id, err := ResumeInjuryAnalysis(ctx, w.DB, w.QueueClient, profileID, sid, "redis-run")
		Expect(err).NotTo(HaveOccurred())
		Expect(id).NotTo(Equal("redis-run"))
		Expect(w.recoverInjuryAnalyses(ctx)).To(Succeed())
		retry := load()
		Expect(retry.RunID).To(Equal(id))
		Expect(retry.Status).To(Equal("pending"))
		Expect(retry.QueueBackend).To(Equal("cloud_tasks"))
		Expect(retry.FilePath).To(Equal(filePath))
		Expect(retry.Injuries).To(Equal([]string{"Knee"}))
		Expect(retry.SourceGeneration).To(Equal(int64(123)))
		Expect(transport.Requests()).To(HaveLen(1))
		Expect(geminiTransport.Requests()).To(BeEmpty())
	},
		Entry("pending", "pending"),
		Entry("running", "running"),
	)

	It("times out running analyses and closes archived rows without queue lookups", func() {
		expires := time.Now().UTC().Add(2 * time.Hour)
		seedCompleted(&expires, InjuryProcessing{
			RunID: "injury-run-1", Status: "running", QueueBackend: "cloud_tasks",
			ExecutionBackend: "cloud_tasks", FilePath: filePath, Injuries: []string{"Knee"},
		})
		expire("injury-run-1", "running")
		Expect(w.recoverInjuryAnalyses(ctx)).To(Succeed())
		timedOut := load()
		Expect(timedOut.Status).To(Equal("failed"))
		Expect(timedOut.SafeError).To(Equal("INJURY_ANALYSIS_TIMEOUT"))

		archivedAt := time.Now().UTC()
		Expect(w.DB.Model(&db.AnalysisResult{}).Where("session_id = ?", sid).UpdateColumn("archived_at", archivedAt).Error).To(Succeed())
		expire("injury-run-1", "pending")
		Expect(w.recoverInjuryAnalyses(ctx)).To(Succeed())
		archived := load()
		Expect(archived.Status).To(Equal("failed"))
		Expect(archived.SafeError).To(Equal("SESSION_ARCHIVED"))
		Expect(transport.Requests()).To(BeEmpty())
	})
})
