package worker_test

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/worker"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
	"gorm.io/gorm"
)

type mockQueueClient struct {
	enqueuedTasks []*asynq.Task
}

func (m *mockQueueClient) Enqueue(task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	m.enqueuedTasks = append(m.enqueuedTasks, task)
	return &asynq.TaskInfo{ID: "mock-task-id"}, nil
}
func (m *mockQueueClient) EnqueueContext(ctx context.Context, task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	m.enqueuedTasks = append(m.enqueuedTasks, task)
	return &asynq.TaskInfo{ID: "mock-task-id"}, nil
}
func (m *mockQueueClient) Close() error {
	return nil
}

var _ = Describe("SensorRecovery", func() {
	var (
		dbConn      *gorm.DB
		mockQueue   *mockQueueClient
		recoveryMgr *worker.SensorRecoveryManager
		profile     db.Profile
	)

	BeforeEach(func() {
		dbConn = worker.EnsureWorkerTestDB()
		testhelpers.CleanupDB(dbConn)

		birthYear := 1990
		profile = testhelpers.CreateProfile(dbConn, &db.Profile{
			BirthYear: &birthYear,
		})

		mockQueue = &mockQueueClient{}
		recoveryMgr = worker.NewSensorRecoveryManager(dbConn, mockQueue, zap.NewNop())
	})

	DescribeTable("reconciles Cloud sensor dispatches without resubmitting their payload", func(state string, lookupStatus int, wantState, wantCode string) {
		const queue = "projects/test/locations/as/queues/sensors"
		const dispatchID = "sensor-dispatch"
		transport := testhelpers.NewMockTransport()
		service, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: transport}))
		Expect(err).NotTo(HaveOccurred())
		// Inspect persisted tasks even after the producer flag has been rolled back.
		router := worker.NewRoutingQueueClient(mockQueue, service, worker.CloudTasksConfig{
			QueuePaths: map[string]string{worker.TypeSensorTelemetry: queue},
		})
		mgr := worker.NewSensorRecoveryManager(dbConn, router, zap.NewNop())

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

		mgr.RunRecovery(context.Background())

		Expect(mockQueue.enqueuedTasks).To(BeEmpty())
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

		recoveryMgr.RunRecovery(context.Background())

		var updated db.AnalysisResult
		Expect(dbConn.First(&updated, analysis.ID).Error).NotTo(HaveOccurred())
		Expect(updated.SensorState).To(Equal(db.SensorStateExpired))
		Expect(updated.SensorNextAttemptAt).To(BeNil())
	})

	It("re-queues existing Redis PENDING tasks on Redis after Cloud routing is enabled", func() {
		router := worker.NewRoutingQueueClient(mockQueue, nil, worker.CloudTasksConfig{
			EnabledTypes: []string{worker.TypeSensorTelemetry},
		})
		recoveryMgr = worker.NewSensorRecoveryManager(dbConn, router, zap.NewNop())
		past := time.Now().UTC().Add(-10 * time.Minute)
		sessionID := "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		reqUUID := "d0000000-0000-0000-0000-000000000002"
		procData := map[string]any{
			"schema_version":    1,
			"request_id":        reqUUID,
			"object_name":       "some/path.ndjson",
			"target_generation": "100",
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

		recoveryMgr.RunRecovery(context.Background())

		// Verify task was enqueued
		Expect(mockQueue.enqueuedTasks).To(HaveLen(1))
		Expect(mockQueue.enqueuedTasks[0].Type()).To(Equal(worker.TypeSensorTelemetry))

		// Verify sensor_next_attempt_at extended
		var updated db.AnalysisResult
		Expect(dbConn.First(&updated, analysis.ID).Error).NotTo(HaveOccurred())
		Expect(updated.SensorNextAttemptAt).NotTo(BeNil())
		Expect(updated.SensorNextAttemptAt.After(time.Now().UTC())).To(BeTrue())
	})

	It("re-queues expired RUNNING tasks and invalidates stale lease token", func() {
		past := time.Now().UTC().Add(-5 * time.Minute)
		sessionID := "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		reqUUID := "d0000000-0000-0000-0000-000000000003"
		procData := map[string]any{
			"schema_version":    1,
			"request_id":        reqUUID,
			"object_name":       "some/path.ndjson",
			"target_generation": "100",
			"lease_token":       "old-lease-token",
		}
		procJSON, _ := json.Marshal(procData)

		analysis := testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:           sessionID,
			ProfileID:           profile.ID,
			Status:              "COMPLETED",
			SensorState:         db.SensorStateRunning,
			SensorVersion:       1,
			SensorProcessing:    db.JSONDocument(procJSON),
			SensorNextAttemptAt: &past,
		})

		recoveryMgr.RunRecovery(context.Background())

		// Verify task was enqueued
		Expect(mockQueue.enqueuedTasks).To(HaveLen(1))

		var updated db.AnalysisResult
		Expect(dbConn.First(&updated, analysis.ID).Error).NotTo(HaveOccurred())
		Expect(updated.SensorState).To(Equal(db.SensorStatePending))

		var procAfter map[string]any
		Expect(json.Unmarshal([]byte(updated.SensorProcessing), &procAfter)).To(Succeed())
		Expect(procAfter["lease_token"]).To(BeNil())
	})

	It("does not recover task if retry_not_before is in the future", func() {
		past := time.Now().UTC().Add(-5 * time.Minute)
		future := time.Now().UTC().Add(10 * time.Minute)
		sessionID := "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		reqUUID := "d0000000-0000-0000-0000-000000000004"
		procData := map[string]any{
			"schema_version":    1,
			"request_id":        reqUUID,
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

		recoveryMgr.RunRecovery(context.Background())

		// Should not be enqueued
		Expect(mockQueue.enqueuedTasks).To(BeEmpty())

		var updated db.AnalysisResult
		Expect(dbConn.First(&updated, analysis.ID).Error).NotTo(HaveOccurred())
		Expect(updated.SensorState).To(Equal(db.SensorStatePending))
	})
})
