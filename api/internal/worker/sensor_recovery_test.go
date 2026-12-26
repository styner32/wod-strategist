package worker_test

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/worker"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var _ = Describe("SensorRecovery", Ordered, ContinueOnFailure, func() {
	const queue = "projects/test/locations/as/queues/sensors"
	var (
		dbConn      *gorm.DB
		transport   *testhelpers.MockTransport
		recoveryMgr *worker.SensorRecoveryManager
		profile     db.Profile
	)

	BeforeAll(func() {
		dbConn = worker.EnsureWorkerTestDB()
		transport = testhelpers.NewMockTransport()
		client := worker.NewCloudTasksClient(testhelpers.NewCloudTasksService(transport), worker.CloudTasksConfig{
			EnabledTypes: []string{worker.TypeSensorTelemetry},
			QueuePaths:   map[string]string{worker.TypeSensorTelemetry: queue},
		})
		recoveryMgr = worker.NewSensorRecoveryManager(dbConn, client, zap.NewNop())
	})
	BeforeEach(func() {
		transport.Reset()
		testhelpers.CleanupDB(dbConn)
		profile = testhelpers.CreateProfile(dbConn, &db.Profile{})
	})

	DescribeTable("reconciles Cloud sensor dispatches without resubmitting their payload", func(state string, lookupStatus int, wantState, wantCode string) {
		const dispatchID = "sensor-dispatch"
		if state == db.SensorStatePending {
			transport.New("https://cloudtasks.googleapis.com").
				Get("/v2/" + queue + "/tasks/sensor-dispatch_031d0b306068").
				Reply(lookupStatus).JSON(map[string]any{})
		}
		past := time.Now().Add(-time.Minute)
		proc := map[string]any{"cloud_task_id": dispatchID, "request_id": "sensor-request", "base_version": "2"}
		if state == db.SensorStateRunning {
			proc["lease_token"] = "interrupted"
		}
		raw, err := json.Marshal(proc)
		Expect(err).NotTo(HaveOccurred())
		row := testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			ProfileID: profile.ID, SensorVersion: 3, SensorState: state,
			SensorProcessing: db.JSONDocument(raw), SensorNextAttemptAt: &past,
		})

		err = recoveryMgr.RunRecovery(context.Background())
		if lookupStatus == http.StatusForbidden {
			Expect(err).To(HaveOccurred())
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(testhelpers.CloudTaskRequests(transport)).To(BeEmpty())
		Expect(transport.Verify()).To(Succeed())
		var updated db.AnalysisResult
		Expect(dbConn.First(&updated, row.ID).Error).To(Succeed())
		Expect(updated.SensorState).To(Equal(wantState))
		var saved map[string]any
		Expect(json.Unmarshal(updated.SensorProcessing, &saved)).To(Succeed())
		Expect(saved).To(HaveKeyWithValue("base_version", "2"))
		if wantCode == "" {
			Expect(updated.SensorNextAttemptAt).To(HaveValue(BeTemporally(">", time.Now())))
			Expect(saved["last_error_code"]).To(BeNil())
		} else {
			Expect(updated.SensorNextAttemptAt).To(BeNil())
			Expect(saved).To(HaveKeyWithValue("last_error_code", wantCode))
			Expect(saved["lease_token"]).To(BeNil())
		}
	},
		Entry("keeps queued work pending", db.SensorStatePending, http.StatusOK, db.SensorStatePending, ""),
		Entry("leaves indeterminate dispatches recoverable", db.SensorStatePending, http.StatusForbidden, db.SensorStatePending, ""),
		Entry("exposes a missing delivery for manual recovery", db.SensorStatePending, http.StatusNotFound, db.SensorStateFailed, "CLOUD_TASK_NOT_FOUND"),
		Entry("releases an expired execution lease without a queue lookup", db.SensorStateRunning, 0, db.SensorStateFailed, "CLOUD_TASK_LEASE_EXPIRED"),
	)

	It("marks overdue UPLOADING rows (>24h) as EXPIRED", func() {
		past := time.Now().UTC().Add(-25 * time.Hour)
		sessionID := "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		procData := map[string]any{
			"schema_version":    1,
			"request_id":        "d0000000-0000-0000-0000-000000000001",
			"object_name":       "some/path.ndjson",
			"target_generation": "100",
		}
		procJSON, _ := json.Marshal(procData)

		analysis := testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:           sessionID,
			ProfileID:           profile.ID,
			Status:              "PENDING",
			SensorState:         db.SensorStateUploading,
			SensorVersion:       1,
			SensorProcessing:    db.JSONDocument(procJSON),
			SensorNextAttemptAt: &past,
		})

		Expect(recoveryMgr.RunRecovery(context.Background())).To(Succeed())

		var updated db.AnalysisResult
		Expect(dbConn.First(&updated, analysis.ID).Error).NotTo(HaveOccurred())
		Expect(updated.SensorState).To(Equal(db.SensorStateExpired))
		Expect(updated.SensorNextAttemptAt).To(BeNil())
	})

	It("does not recover task if retry_not_before is in the future", func() {
		past := time.Now().UTC().Add(-5 * time.Minute)
		future := time.Now().UTC().Add(10 * time.Minute)
		sessionID := "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		reqUUID := "d0000000-0000-0000-0000-000000000004"
		procData := map[string]any{
			"schema_version":    1,
			"request_id":        reqUUID,
			"cloud_task_id":     "sensor-dispatch",
			"object_name":       "some/path.ndjson",
			"target_generation": "100",
			"retry_not_before":  future.Format(time.RFC3339),
		}
		procJSON, _ := json.Marshal(procData)

		analysis := testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:           sessionID,
			ProfileID:           profile.ID,
			Status:              "COMPLETED",
			SensorState:         db.SensorStatePending,
			SensorVersion:       1,
			SensorProcessing:    db.JSONDocument(procJSON),
			SensorNextAttemptAt: &past,
		})

		Expect(recoveryMgr.RunRecovery(context.Background())).To(Succeed())

		Expect(transport.Requests()).To(BeEmpty())

		var updated db.AnalysisResult
		Expect(dbConn.First(&updated, analysis.ID).Error).NotTo(HaveOccurred())
		Expect(updated.SensorState).To(Equal(db.SensorStatePending))
	})
})
