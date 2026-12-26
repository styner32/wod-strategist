package controllers_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/gin-gonic/gin"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/controllers"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/worker"
)

const hardSubSession = "WOD-20261219-01JHARDSUBGENERATION000000"

func newQueuedTestRouter(taskTransport *testhelpers.MockTransport) *gin.Engine {
	GinkgoHelper()
	ensureTestDB()
	queue := newControllerQueue(taskTransport)
	return newTestRouterWithAuthService(controllers.Config{QueueClient: queue})
}

func postHardSub(router *gin.Engine, profileID uint, enableTTS bool) *httptest.ResponseRecorder {
	GinkgoHelper()
	body, err := json.Marshal(controllers.GenerateHardSubRequest{
		SessionID: hardSubSession,
		ProfileID: profileID,
		EnableTTS: enableTTS,
	})
	Expect(err).NotTo(HaveOccurred())
	res := httptest.NewRecorder()
	router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodPost, "/api/v1/generate-hardsub", string(body)))
	return res
}

func useChunkOnlyHardSubSession(profileID uint) {
	GinkgoHelper()
	Expect(dbConn.Where("profile_id = ? AND session_id = ?", profileID, hardSubSession).
		Delete(&db.AnalysisResult{}).Error).To(Succeed())
	testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
		ProfileID: profileID, SessionID: hardSubSession, Status: "COMPLETED", Output: "Keep moving.",
	})
}

func loadHardSubProcessing() worker.HardSubProcessing {
	GinkgoHelper()
	var analysis db.AnalysisResult
	Expect(dbConn.Select("hardsub_processing").Where("session_id = ?", hardSubSession).
		Take(&analysis).Error).To(Succeed())
	var state worker.HardSubProcessing
	Expect(json.Unmarshal(analysis.HardSubProcessing, &state)).To(Succeed())
	return state
}

func failHardSubRun(submitted *httptest.ResponseRecorder) string {
	GinkgoHelper()
	Expect(submitted.Code).To(Equal(http.StatusAccepted), submitted.Body.String())
	runID := decodeMapBody(submitted)["task_id"].(string)
	state := loadHardSubProcessing()
	Expect(state.RunID).To(Equal(runID))
	state.Status = "failed"
	state.SafeError = "ENCODE_FAILED"
	state.ExecutionBackend = "redis"
	state.NextCheckAt = nil
	raw, err := json.Marshal(state)
	Expect(err).NotTo(HaveOccurred())
	Expect(dbConn.Model(&db.AnalysisResult{}).Where("session_id = ?", hardSubSession).
		UpdateColumn("hardsub_processing", db.JSONDocument(raw)).Error).To(Succeed())
	return runID
}

var _ = Describe("POST /api/v1/generate-hardsub", Ordered, ContinueOnFailure, func() {
	var router *gin.Engine
	var taskTransport *testhelpers.MockTransport
	var analysis db.AnalysisResult

	BeforeAll(func() {
		taskTransport = testhelpers.NewTaskTransport()
		router = newQueuedTestRouter(taskTransport)
	})

	BeforeEach(func() {
		taskTransport.Reset()
		profileID := resetControllerTestState()
		analysis = testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			ProfileID:       profileID,
			SessionID:       hardSubSession,
			Status:          "COMPLETED",
			Output:          "Original analysis",
			AvailableVideos: db.CommaStringArray{"merged", "hardsubbed"},
		})
	})

	It("fences archived and restored original processing without outbound requests or queue tasks", func() {
		expectOriginalArchiveIngressBlocked("/api/v1/generate-hardsub")
	})

	It("waits for a final analysis when only completed chunks exist", func() {
		useChunkOnlyHardSubSession(analysis.ProfileID)
		res := postHardSub(router, analysis.ProfileID, false)
		Expect(res.Code).To(Equal(http.StatusConflict), res.Body.String())
		Expect(decodeMapBody(res)["error_code"]).To(Equal("HARDSUB_ANALYSIS_NOT_READY"))
		Expect(taskTransport.Requests()).To(BeEmpty())
	})

	DescribeTable("requires a completed WOD analysis", func(status, analysisType string) {
		Expect(dbConn.Model(&analysis).Updates(map[string]any{"status": status, "analysis_type": analysisType}).Error).To(Succeed())
		res := postHardSub(router, analysis.ProfileID, false)
		Expect(res.Code).To(Equal(http.StatusConflict), res.Body.String())
		Expect(decodeMapBody(res)["error_code"]).To(Equal("HARDSUB_ANALYSIS_NOT_READY"))
		Expect(loadHardSubProcessing().RunID).To(BeEmpty())
		Expect(taskTransport.Requests()).To(BeEmpty())
	},
		Entry("pending", "PENDING", db.AnalysisTypeWOD),
		Entry("failed", "FAILED", db.AnalysisTypeWOD),
		Entry("injury supplement", "COMPLETED", db.AnalysisTypeInjurySupplement),
	)

	It("returns the same task ID and enqueues only once for duplicate requests", func() {
		first := postHardSub(router, analysis.ProfileID, true)
		Expect(first.Code).To(Equal(http.StatusAccepted), first.Body.String())
		second := postHardSub(router, analysis.ProfileID, true)
		Expect(second.Code).To(Equal(http.StatusAccepted), second.Body.String())
		tasks := testhelpers.CloudTaskRequests(taskTransport)
		Expect(tasks).To(HaveLen(1))
		Expect(tasks[0].Type).To(Equal(worker.TypeGenerateHardSub))
		taskID := decodeMapBody(first)["task_id"].(string)
		Expect(decodeMapBody(second)["task_id"]).To(Equal(taskID))
		Expect(tasks[0].Name).To(ContainSubstring("/tasks/" + taskID + "_"))
	})

	It("rejects a conflicting narration request while the first run is pending", func() {
		Expect(postHardSub(router, analysis.ProfileID, true).Code).To(Equal(http.StatusAccepted))
		res := postHardSub(router, analysis.ProfileID, false)
		Expect(res.Code).To(Equal(http.StatusConflict), res.Body.String())
		Expect(decodeMapBody(res)["error_code"]).To(Equal("HARDSUB_CONFLICT"))
	})

	It("creates a fresh run when the user retries a failed generation", func() {
		runID := failHardSubRun(postHardSub(router, analysis.ProfileID, false))
		retry := postHardSub(router, analysis.ProfileID, false)
		Expect(retry.Code).To(Equal(http.StatusAccepted), retry.Body.String())
		run := loadHardSubProcessing()
		Expect(run.RunID).NotTo(Equal(runID))
		Expect(run.RunID).To(Equal(decodeMapBody(retry)["task_id"]))
		Expect(run.Status).To(Equal("pending"))
		Expect(run.ExecutionBackend).To(BeEmpty())
		Expect(run.SafeError).To(BeEmpty())
	})

	It("closes a pending run on archive while preserving the run identity and options", func() {
		submitted := postHardSub(router, analysis.ProfileID, true)
		Expect(submitted.Code).To(Equal(http.StatusAccepted))
		res := httptest.NewRecorder()
		path := fmt.Sprintf("/api/v1/history/%d/archive", analysis.ID)
		router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodPost, path, "{}"))
		Expect(res.Code).To(Equal(http.StatusOK), res.Body.String())
		run := loadHardSubProcessing()
		Expect(run.RunID).To(Equal(decodeMapBody(submitted)["task_id"]))
		Expect(run.EnableTTS).To(BeTrue())
		Expect(run.QueueBackend).To(Equal("cloud_tasks"))
		Expect(run.Status).To(Equal("failed"))
		Expect(run.SafeError).To(Equal("SESSION_ARCHIVED"))
		Expect(run.NextCheckAt).To(BeNil())
		var archived db.AnalysisResult
		Expect(dbConn.First(&archived, analysis.ID).Error).To(Succeed())
		Expect(archived.Output).To(Equal(analysis.Output))
		Expect(archived.AvailableVideos).To(Equal(analysis.AvailableVideos))
	})
})

var _ = Describe("GET /api/v1/sessions/:session_id/hardsub-status", Ordered, ContinueOnFailure, func() {
	var router *gin.Engine
	var taskTransport *testhelpers.MockTransport
	var profileID uint
	var path string

	BeforeAll(func() {
		taskTransport = testhelpers.NewTaskTransport()
		router = newQueuedTestRouter(taskTransport)
	})

	BeforeEach(func() {
		taskTransport.Reset()
		profileID = resetControllerTestState()
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			ProfileID:       profileID,
			SessionID:       hardSubSession,
			Status:          "COMPLETED",
			AvailableVideos: db.CommaStringArray{"merged", "hardsubbed"},
		})
		path = fmt.Sprintf("/api/v1/sessions/%s/hardsub-status?profile_id=%d", hardSubSession, profileID)
	})

	It("requires authentication", func() {
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, path, nil))
		Expect(res.Code).To(Equal(http.StatusUnauthorized))
	})

	It("refuses another user's session even with the caller's own profile ID", func() {
		other := testhelpers.CreateProfile(dbConn, &db.Profile{})
		var user db.User
		Expect(dbConn.First(&user, other.UserID).Error).To(Succeed())
		res := httptest.NewRecorder()
		otherPath := fmt.Sprintf("/api/v1/sessions/%s/hardsub-status?profile_id=%d", hardSubSession, other.ID)
		router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodGet, otherPath, "", &user))
		Expect(res.Code).To(Equal(http.StatusForbidden))
	})

	It("recognizes an existing video from before execution tracking", func() {
		res := httptest.NewRecorder()
		router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodGet, path, ""))
		Expect(res.Code).To(Equal(http.StatusOK), res.Body.String())
		body := decodeMapBody(res)
		Expect(body["status"]).To(Equal("none"))
		Expect(body["available"]).To(BeTrue())
		Expect(body["execution_backend"]).To(BeEmpty())
	})

	It("returns an empty status for owned chunks awaiting the first analysis", func() {
		useChunkOnlyHardSubSession(profileID)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodGet, path, ""))
		Expect(res.Code).To(Equal(http.StatusOK), res.Body.String())
		body := decodeMapBody(res)
		Expect(body["status"]).To(Equal("none"))
		Expect(body["available"]).To(BeFalse())
		Expect(body["run_id"]).To(BeEmpty())
	})

	It("leaves the execution backend unset until a worker claims a queued request", func() {
		submitted := postHardSub(router, profileID, true)
		Expect(submitted.Code).To(Equal(http.StatusAccepted), submitted.Body.String())
		res := httptest.NewRecorder()
		router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodGet, path, ""))
		Expect(res.Code).To(Equal(http.StatusOK), res.Body.String())
		body := decodeMapBody(res)
		Expect(body["status"]).To(Equal("pending"))
		Expect(body["run_id"]).To(Equal(decodeMapBody(submitted)["task_id"]))
		Expect(body["execution_backend"]).To(BeEmpty())
	})

	It("reports a failed attempt independently of the previously published video", func() {
		runID := failHardSubRun(postHardSub(router, profileID, true))
		res := httptest.NewRecorder()
		router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodGet, path, ""))
		Expect(res.Code).To(Equal(http.StatusOK), res.Body.String())
		Expect(decodeMapBody(res)).To(Equal(map[string]any{
			"status":            "failed",
			"run_id":            runID,
			"execution_backend": "redis",
			"enable_tts":        true,
			"available":         true,
			"error":             "ENCODE_FAILED",
		}))
	})
})
