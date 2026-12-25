package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"gorm.io/gorm"
)

var _ = Describe("SensorRecoveryManager.runRecovery", Ordered, ContinueOnFailure, func() {
	var (
		conn      *gorm.DB
		manager   *SensorRecoveryManager
		profileID uint
		past      time.Time
	)

	BeforeAll(func() {
		conn = ensureWorkerTestDB()
		router := NewRoutingQueueClient(nil, nil, CloudTasksConfig{})
		manager = NewSensorRecoveryManager(conn, router, nil)
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		profileID = testhelpers.CreateProfile(conn, &db.Profile{}).ID
		past = time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	})

	It("recovers expired Cloud leases behind a full batch of Redis rows when Redis is unavailable", func() {
		for i := range 100 {
			testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
				SessionID:           fmt.Sprintf("WOD-20261223-LEGACYSENSOR%04d", i),
				ProfileID:           profileID,
				SensorState:         db.SensorStatePending,
				SensorNextAttemptAt: &past,
			})
		}
		row := testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
			SessionID:           "WOD-20261223-CLOUDSENSOR",
			ProfileID:           profileID,
			SensorState:         db.SensorStateRunning,
			SensorProcessing:    db.JSONDocument(`{"cloud_task_id":"sensor-expired"}`),
			SensorNextAttemptAt: &past,
		})

		Expect(manager.runRecovery(context.Background())).To(Succeed())
		var updated db.AnalysisResult
		Expect(conn.First(&updated, row.ID).Error).To(Succeed())
		Expect(updated.SensorState).To(Equal(db.SensorStateFailed))
		Expect(string(updated.SensorProcessing)).To(ContainSubstring("CLOUD_TASK_LEASE_EXPIRED"))
		var retired int64
		Expect(conn.Model(&db.AnalysisResult{}).
			Where("sensor_state = ? AND sensor_next_attempt_at IS NULL", db.SensorStateFailed).
			Where("sensor_processing->>'last_error_code' = ?", RedisQueueDisabledCode).
			Count(&retired).Error).To(Succeed())
		Expect(retired).To(Equal(int64(100)))
	})

	It("revokes a live Redis lease while preserving the uploaded object for manual processing", func() {
		future := time.Now().UTC().Add(time.Hour)
		row := testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
			ProfileID: profileID, SensorVersion: 3, SensorState: db.SensorStateRunning,
			SensorNextAttemptAt: &future,
			SensorProcessing: db.JSONDocument(`{
				"request_id":"upload-1", "object_name":"sensor.ndjson", "target_generation":"123",
				"lease_token":"lease", "lease_started_at":"2026-12-01T00:00:00Z", "attempts":5,
				"retry_not_before":"2030-01-01T00:00:00Z", "last_error_msg":"previous failure"
			}`),
		})
		Expect(manager.runRecovery(context.Background())).To(Succeed())
		var updated db.AnalysisResult
		Expect(conn.First(&updated, row.ID).Error).To(Succeed())
		Expect(updated.SensorState).To(Equal(db.SensorStateFailed))
		Expect(updated.SensorNextAttemptAt).To(BeNil())
		Expect(updated.SensorVersion).To(Equal(int64(3)))
		Expect(string(updated.SensorProcessing)).To(MatchJSON(`{
			"request_id":"upload-1", "object_name":"sensor.ndjson", "target_generation":"123",
			"attempts":5, "last_error_code":"REDIS_QUEUE_DISABLED"
		}`))
	})

	DescribeTable("keeps uploads changed between the scan and the row lock", func(version int64, extension time.Duration) {
		row := testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
			ProfileID:           profileID,
			SensorVersion:       1,
			SensorState:         db.SensorStateUploading,
			SensorNextAttemptAt: &past,
		})
		deadline := past.Add(extension)
		const hook = "test:renew_sensor_upload_after_scan"
		renewed := false
		Expect(conn.Callback().Query().After("gorm:query").Register(hook, func(tx *gorm.DB) {
			if _, ok := tx.Statement.Dest.(*[]db.AnalysisResult); !ok || renewed {
				return
			}
			renewed = true
			Expect(conn.Model(&row).UpdateColumns(map[string]any{
				"sensor_version":         version,
				"sensor_next_attempt_at": deadline,
			}).Error).To(Succeed())
		})).To(Succeed())
		DeferCleanup(func() { Expect(conn.Callback().Query().Remove(hook)).To(Succeed()) })

		Expect(manager.runRecovery(context.Background())).To(Succeed())
		Expect(renewed).To(BeTrue())
		var updated db.AnalysisResult
		Expect(conn.First(&updated, row.ID).Error).To(Succeed())
		Expect(updated.SensorState).To(Equal(db.SensorStateUploading))
		Expect(updated.SensorVersion).To(Equal(version))
		Expect(updated.SensorNextAttemptAt).To(HaveValue(BeTemporally("==", deadline)))
	},
		Entry("a replacement upload", int64(2), 25*time.Hour),
		Entry("a version change with the same deadline", int64(2), time.Duration(0)),
		Entry("a renewed deadline for the same version", int64(1), 25*time.Hour),
	)

	It("reports a failed expiration write while continuing the rest of the batch", func() {
		for i := range 2 {
			testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
				SessionID:           fmt.Sprintf("WOD-20261223-SENSORWRITE%d", i),
				ProfileID:           profileID,
				SensorState:         db.SensorStateUploading,
				SensorNextAttemptAt: &past,
			})
		}
		const hook = "test:fail_sensor_expiration_once"
		writeErr := errors.New("sensor expiration write failed")
		injected := false
		Expect(conn.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
			if !injected && tx.Statement.Table == "analysis_results" {
				injected = true
				_ = tx.AddError(writeErr)
			}
		})).To(Succeed())
		DeferCleanup(func() { Expect(conn.Callback().Update().Remove(hook)).To(Succeed()) })

		Expect(errors.Is(manager.runRecovery(context.Background()), writeErr)).To(BeTrue())
		var expired int64
		Expect(conn.Model(&db.AnalysisResult{}).Where("sensor_state = ?", db.SensorStateExpired).
			Count(&expired).Error).To(Succeed())
		Expect(expired).To(Equal(int64(1)))
	})
})
