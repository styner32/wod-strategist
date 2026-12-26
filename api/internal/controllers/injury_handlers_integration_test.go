package controllers_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/gin-gonic/gin"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/worker"
)

const injurySession = "WOD-20261222-01JINJURYHANDLERS00000000"

func loadInjuryProcessing() worker.InjuryProcessing {
	GinkgoHelper()
	var analysis db.AnalysisResult
	Expect(dbConn.Select("injury_processing").Where("session_id = ?", injurySession).
		Take(&analysis).Error).To(Succeed())
	var state worker.InjuryProcessing
	if len(analysis.InjuryProcessing) > 0 {
		Expect(json.Unmarshal(analysis.InjuryProcessing, &state)).To(Succeed())
	}
	return state
}

func saveInjuryState(analysisID uint, state worker.InjuryProcessing) {
	GinkgoHelper()
	raw, err := json.Marshal(state)
	Expect(err).NotTo(HaveOccurred())
	Expect(dbConn.Model(&db.AnalysisResult{}).Where("id = ?", analysisID).
		UpdateColumn("injury_processing", db.JSONDocument(raw)).Error).To(Succeed())
}

var _ = Describe("Injury analysis status, resume, and archive endpoints", Ordered, ContinueOnFailure, func() {
	var router *gin.Engine
	var taskTransport *testhelpers.MockTransport
	var analysis db.AnalysisResult
	var statusPath, resumePath string

	BeforeAll(func() {
		taskTransport = testhelpers.NewTaskTransport()
		router = newQueuedTestRouter(taskTransport)
	})

	BeforeEach(func() {
		taskTransport.Reset()
		profileID := resetControllerTestState()
		analysis = testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			ProfileID:    profileID,
			SessionID:    injurySession,
			AnalysisType: db.AnalysisTypeWOD,
			Status:       "COMPLETED",
			Output:       "Original WOD output",
		})
		Expect(dbConn.Model(&analysis).UpdateColumn("injury_output", "Saved injury observation").Error).To(Succeed())
		statusPath = fmt.Sprintf("/api/v1/sessions/%s/injury-status?profile_id=%d", injurySession, profileID)
		resumePath = fmt.Sprintf("/api/v1/sessions/%s/injury-analysis/resume", injurySession)
	})

	It("enforces auth and session ownership on injury-status", func() {
		unauth := httptest.NewRecorder()
		router.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, statusPath, nil))
		Expect(unauth.Code).To(Equal(http.StatusUnauthorized))

		other := testhelpers.CreateProfile(dbConn, &db.Profile{})
		var user db.User
		Expect(dbConn.First(&user, other.UserID).Error).To(Succeed())
		forbidden := httptest.NewRecorder()
		otherPath := fmt.Sprintf("/api/v1/sessions/%s/injury-status?profile_id=%d", injurySession, other.ID)
		router.ServeHTTP(forbidden, newAuthorizedJSONRequest(http.MethodGet, otherPath, "", &user))
		Expect(forbidden.Code).To(Equal(http.StatusForbidden))
	})

	It("reports untracked legacy injury output and failed attempts independently", func() {
		res := httptest.NewRecorder()
		router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodGet, statusPath, ""))
		Expect(res.Code).To(Equal(http.StatusOK), res.Body.String())
		Expect(decodeMapBody(res)).To(Equal(map[string]any{
			"status":            "none",
			"run_id":            "",
			"execution_backend": "",
			"available":         true,
			"injuries":          []any{},
		}))

		saveInjuryState(analysis.ID, worker.InjuryProcessing{
			RunID:            "injury-failed-1",
			Status:           "failed",
			QueueBackend:     "redis",
			ExecutionBackend: "redis",
			FilePath:         "gs://bucket/videos/merged.mp4",
			Injuries:         []string{"Knee"},
			SafeError:        "INJURY_ANALYSIS_FAILED",
		})
		res = httptest.NewRecorder()
		router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodGet, statusPath, ""))
		Expect(res.Code).To(Equal(http.StatusOK), res.Body.String())
		Expect(decodeMapBody(res)).To(Equal(map[string]any{
			"status":            "failed",
			"run_id":            "injury-failed-1",
			"execution_backend": "redis",
			"available":         true,
			"injuries":          []any{"Knee"},
			"error":             "INJURY_ANALYSIS_FAILED",
		}))
	})

	It("rejects malformed or conflicting profile IDs before reserving a paid retry", func() {
		saveInjuryState(analysis.ID, worker.InjuryProcessing{
			RunID: "failed-run", Status: "failed", FilePath: "gs://bucket/videos/merged.mp4",
			Injuries: []string{"Knee"},
		})
		path := fmt.Sprintf("%s?profile_id=%d", resumePath, analysis.ProfileID)
		for _, body := range []string{`{"profile_id":"bad"}`, `{"profile_id":`, fmt.Sprintf(`{"profile_id":%d}`, analysis.ProfileID+1)} {
			res := httptest.NewRecorder()
			router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodPost, path, body))
			Expect(res.Code).To(Equal(http.StatusBadRequest), res.Body.String())
			Expect(loadInjuryProcessing().RunID).To(Equal("failed-run"))
		}
		tasks := testhelpers.CloudTaskRequests(taskTransport)
		Expect(tasks).To(BeEmpty())

		res := httptest.NewRecorder()
		router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodPost, path, ""))
		Expect(res.Code).To(Equal(http.StatusAccepted), res.Body.String())
	})

	DescribeTable("rejects a stale retry after another tab has already finished a newer attempt", func(status string) {
		saveInjuryState(analysis.ID, worker.InjuryProcessing{
			RunID: "newer-run", Status: status, FilePath: "gs://bucket/videos/merged.mp4",
			Injuries: []string{"Knee"},
		})
		body := fmt.Sprintf(`{"profile_id":%d,"expected_run_id":"old-failure"}`, analysis.ProfileID)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodPost, resumePath, body))
		Expect(res.Code).To(Equal(http.StatusConflict), res.Body.String())
		Expect(decodeMapBody(res)["error_code"]).To(Equal("INJURY_ANALYSIS_STALE"))
		Expect(loadInjuryProcessing().RunID).To(Equal("newer-run"))
		tasks := testhelpers.CloudTaskRequests(taskTransport)
		Expect(tasks).To(BeEmpty())
	},
		Entry("completed", "completed"),
		Entry("failed", "failed"),
	)

	It("validates resume eligibility, returns active run ID idempotently, and starts a new run after failure", func() {
		body := fmt.Sprintf(`{"profile_id":%d}`, analysis.ProfileID)
		noInputs := httptest.NewRecorder()
		router.ServeHTTP(noInputs, newAuthorizedJSONRequest(http.MethodPost, resumePath, body))
		Expect(noInputs.Code).To(Equal(http.StatusConflict), noInputs.Body.String())
		Expect(decodeMapBody(noInputs)["error_code"]).To(Equal("INJURY_NOT_APPLICABLE"))

		saveInjuryState(analysis.ID, worker.InjuryProcessing{
			RunID:        "injury-failed-1",
			Status:       "failed",
			QueueBackend: "redis",
			FilePath:     "gs://bucket/videos/merged.mp4",
			Injuries:     []string{"Knee"},
		})
		body = fmt.Sprintf(`{"profile_id":%d,"expected_run_id":"injury-failed-1"}`, analysis.ProfileID)
		first := httptest.NewRecorder()
		router.ServeHTTP(first, newAuthorizedJSONRequest(http.MethodPost, resumePath, body))
		Expect(first.Code).To(Equal(http.StatusAccepted), first.Body.String())
		firstID := decodeMapBody(first)["task_id"].(string)
		Expect(firstID).NotTo(Equal("injury-failed-1"))

		second := httptest.NewRecorder()
		router.ServeHTTP(second, newAuthorizedJSONRequest(http.MethodPost, resumePath, body))
		Expect(second.Code).To(Equal(http.StatusAccepted), second.Body.String())
		Expect(decodeMapBody(second)["task_id"]).To(Equal(firstID))

		tasks := testhelpers.CloudTaskRequests(taskTransport)
		Expect(tasks).To(HaveLen(1))
		Expect(tasks[0].Type).To(Equal(worker.TypeInjuryAnalysis))

		Expect(dbConn.Model(&analysis).Update("status", "PENDING").Error).To(Succeed())
		notReady := httptest.NewRecorder()
		router.ServeHTTP(notReady, newAuthorizedJSONRequest(http.MethodPost, resumePath, body))
		Expect(notReady.Code).To(Equal(http.StatusConflict), notReady.Body.String())
		Expect(decodeMapBody(notReady)["error_code"]).To(Equal("INJURY_ANALYSIS_NOT_READY"))
	})

	It("interrupts a pending injury run on archive while keeping run identity and injury output", func() {
		next := time.Now().UTC().Add(2 * time.Minute).Truncate(time.Microsecond)
		saveInjuryState(analysis.ID, worker.InjuryProcessing{
			RunID:        "injury-open-1",
			Status:       "pending",
			QueueBackend: "redis",
			FilePath:     "gs://bucket/videos/merged.mp4",
			Injuries:     []string{"Knee"},
			NextCheckAt:  &next,
		})
		res := httptest.NewRecorder()
		archivePath := fmt.Sprintf("/api/v1/history/%d/archive", analysis.ID)
		router.ServeHTTP(res, newAuthorizedJSONRequest(http.MethodPost, archivePath, "{}"))
		Expect(res.Code).To(Equal(http.StatusOK), res.Body.String())

		state := loadInjuryProcessing()
		Expect(state.RunID).To(Equal("injury-open-1"))
		Expect(state.Status).To(Equal("failed"))
		Expect(state.SafeError).To(Equal("SESSION_ARCHIVED"))
		Expect(state.NextCheckAt).To(BeNil())
		Expect(state.Injuries).To(Equal([]string{"Knee"}))

		var archived db.AnalysisResult
		Expect(dbConn.First(&archived, analysis.ID).Error).To(Succeed())
		Expect(archived.Output).To(Equal("Original WOD output"))
		Expect(archived.InjuryOutput).To(Equal("Saved injury observation"))

		resume := httptest.NewRecorder()
		body := fmt.Sprintf(`{"profile_id":%d}`, analysis.ProfileID)
		router.ServeHTTP(resume, newAuthorizedJSONRequest(http.MethodPost, resumePath, body))
		Expect(resume.Code).To(Equal(http.StatusConflict), resume.Body.String())
	})
})
