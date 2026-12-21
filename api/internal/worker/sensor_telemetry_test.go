package worker_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/sensor"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/worker"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var _ = Describe("SensorTelemetry", Ordered, ContinueOnFailure, func() {
	var (
		dbConn           *gorm.DB
		w                *worker.Worker
		storageTransport *testhelpers.MockTransport
		profile          db.Profile
		analysis         db.AnalysisResult
	)

	BeforeAll(func() {
		dbConn = worker.EnsureWorkerTestDB()
		storageTransport = testhelpers.NewMockTransport()
		storageClient, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(err).NotTo(HaveOccurred())
		w = worker.NewWorker(dbConn, storageClient, "test-bucket", nil, nil, zap.NewNop())
	})
	BeforeEach(func() {
		testhelpers.CleanupDB(dbConn)
		storageTransport.Reset()
		birthYear := 1990
		profile = testhelpers.CreateProfile(dbConn, &db.Profile{BirthYear: &birthYear})
	})

	deliver := func(task *asynq.Task, cloudID, retry string) {
		GinkgoHelper()
		if cloudID == "" {
			Expect(w.HandleSensorTelemetryTask(context.Background(), task)).To(Succeed())
			return
		}
		body, err := json.Marshal(worker.CloudTasksTaskEnvelope{Type: task.Type(), Payload: task.Payload()})
		Expect(err).NotTo(HaveOccurred())
		req := httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body))
		req.Header.Set("X-CloudTasks-TaskName", cloudID)
		req.Header.Set("X-CloudTasks-TaskRetryCount", retry)
		rec := httptest.NewRecorder()
		w.NewHTTPTaskHandler().ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
	}

	DescribeTable("processes valid sensor telemetry, computes HR bonus, and transitions state to COMPLETED", func(cloudTaskID string) {
		sessionID := "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		reqUUID := "c0000000-0000-0000-0000-000000000001"

		ndjsonContent := fmt.Sprintf(`{"k":"meta","schema_version":"2.0.0","workout_session_id":"%s","profile_id":%d,"clock_source":"capture_clock","base_epoch_ms":1700000000000}
{"k":"hr","t":1000,"bpm":160}
{"k":"hr","t":3000,"bpm":160}
{"k":"hr","t":5000,"bpm":160}
{"k":"end","t":6000,"pause_intervals":[],"device":{"battery_percent_end":90},"summary":{"hr_samples":3,"acc_samples":0,"dropped_packets":null,"gaps":0,"write_failures":0,"dropped_lines":0}}
`, sessionID, profile.ID)

		objectName := fmt.Sprintf("videos/%d/%s/sensor_telemetry_v1_%s.ndjson", profile.ID, sessionID, reqUUID)
		storageTransport.New(testhelpers.GCSBaseURL).
			Get(fmt.Sprintf("/test-bucket/%s?generation=100", objectName)).
			Reply(http.StatusOK).
			BodyString(ndjsonContent)
		h := sha256.Sum256([]byte(ndjsonContent))
		shaStr := hex.EncodeToString(h[:])

		age := 36
		maxHR := 184
		procData := map[string]any{
			"schema_version":    1,
			"request_id":        reqUUID,
			"object_name":       objectName,
			"target_generation": "100",
			"size_bytes":        int64(len(ndjsonContent)),
			"sha256":            shaStr,
			"attempts":          0,
			"calculation_inputs": map[string]any{
				"calculation_version": 1,
				"age":                 age,
				"max_hr":              maxHR,
				"has_hr_zones":        true,
			},
		}
		if cloudTaskID != "" {
			procData["cloud_task_id"] = cloudTaskID
			procData["base_version"] = "0"
			procData["requested_at"] = "2026-01-01T00:00:00Z"
			procData["expected_size_bytes"] = procData["size_bytes"]
			procData["expected_sha256"] = procData["sha256"]
			delete(procData, "size_bytes")
			delete(procData, "sha256")
		}
		procJSON, _ := json.Marshal(procData)

		now := time.Now().UTC()
		analysis = testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:           sessionID,
			ProfileID:           profile.ID,
			Status:              "COMPLETED",
			SensorState:         db.SensorStatePending,
			SensorVersion:       1,
			SensorProcessing:    db.JSONDocument(procJSON),
			SensorNextAttemptAt: &now,
		})

		task, err := (worker.SensorTelemetryPayload{
			AnalysisResultID: analysis.ID,
			ProfileID:        profile.ID,
			RequestID:        reqUUID,
			Version:          1,
			CloudTaskID:      cloudTaskID,
		}).Task()
		Expect(err).NotTo(HaveOccurred())

		deliver(task, cloudTaskID, "1")
		Expect(storageTransport.Verify()).To(Succeed())

		// Verify row in DB is COMPLETED
		var updated db.AnalysisResult
		Expect(dbConn.First(&updated, analysis.ID).Error).NotTo(HaveOccurred())
		Expect(updated.SensorState).To(Equal(db.SensorStateCompleted))
		Expect(updated.SensorNextAttemptAt).To(BeNil())
		if cloudTaskID != "" {
			var stored map[string]any
			Expect(json.Unmarshal(updated.SensorProcessing, &stored)).To(Succeed())
			for _, key := range []string{"base_version", "requested_at", "expected_sha256", "cloud_task_id"} {
				Expect(stored).To(HaveKeyWithValue(key, procData[key]))
			}
			Expect(stored["expected_size_bytes"]).To(BeNumerically("==", len(ndjsonContent)))
			deliver(task, cloudTaskID, "2")
			Expect(storageTransport.Requests()).To(HaveLen(1))
		}

		// Verify summary contains HR bonus
		var summary map[string]any
		Expect(json.Unmarshal([]byte(updated.SensorSummary), &summary)).To(Succeed())
		Expect(summary["version"]).To(BeNumerically("==", 1))
		Expect(summary["request_id"]).To(Equal(reqUUID))
		Expect(summary["hr_bonus"]).To(BeNumerically(">", 0))
	}, Entry("legacy Redis dispatch", ""), Entry("named Cloud Tasks dispatch and duplicate", "dispatch-2"))

	DescribeTable("fences sensor deliveries from earlier dispatches", func(savedID, deliveredID, state string) {
		past := time.Now().Add(-time.Minute)
		const requestID = "c0000000-0000-0000-0000-000000000009"
		processing := map[string]any{"request_id": requestID, "cloud_task_id": savedID, "attempts": 1}
		data, err := json.Marshal(processing)
		Expect(err).NotTo(HaveOccurred())
		row := testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			ProfileID: profile.ID, SensorVersion: 1, SensorState: state,
			SensorProcessing: db.JSONDocument(data), SensorNextAttemptAt: &past,
		})
		task, err := (worker.SensorTelemetryPayload{
			AnalysisResultID: row.ID, ProfileID: profile.ID, RequestID: requestID, Version: 1, CloudTaskID: deliveredID,
		}).Task()
		Expect(err).NotTo(HaveOccurred())
		deliver(task, deliveredID, "1")
		var after db.AnalysisResult
		Expect(dbConn.First(&after, row.ID).Error).To(Succeed())
		Expect(after.SensorState).To(Equal(state))
		Expect(string(after.SensorProcessing)).To(MatchJSON(data))
		Expect(storageTransport.Requests()).To(BeEmpty())
	},
		Entry("Redis delivery after manual Cloud Tasks dispatch", "new", "", db.SensorStatePending),
		Entry("old Cloud Tasks delivery after manual reprocess", "new", "old", db.SensorStatePending),
		Entry("old Cloud Tasks delivery after rollback to Redis", "", "old", db.SensorStatePending),
		Entry("duplicate Cloud Tasks delivery after lease expiry", "same", "same", db.SensorStateRunning),
	)

	DescribeTable("records transient storage failures according to the admitted sensor dispatch", func(cloudID, expectedState string) {
		const requestID = "c0000000-0000-0000-0000-000000000010"
		data, err := json.Marshal(map[string]any{
			"request_id": requestID, "cloud_task_id": cloudID, "target_generation": "100", "object_name": "sensor.ndjson",
			"base_version": "0", "expected_sha256": "digest",
		})
		Expect(err).NotTo(HaveOccurred())
		row := testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			ProfileID: profile.ID, SensorVersion: 1, SensorState: db.SensorStatePending, SensorProcessing: db.JSONDocument(data),
		})
		task, err := (worker.SensorTelemetryPayload{
			AnalysisResultID: row.ID, ProfileID: profile.ID, RequestID: requestID, Version: 1, CloudTaskID: cloudID,
		}).Task()
		Expect(err).NotTo(HaveOccurred())
		storageTransport.New(testhelpers.GCSBaseURL).Get("/test-bucket/sensor.ndjson?generation=100").Reply(http.StatusForbidden)
		deliver(task, cloudID, "0")
		if cloudID != "" {
			deliver(task, cloudID, "1")
			Expect(storageTransport.Requests()).To(HaveLen(1))
		}
		Expect(storageTransport.Verify()).To(Succeed())
		var after db.AnalysisResult
		Expect(dbConn.First(&after, row.ID).Error).To(Succeed())
		Expect(after.SensorState).To(Equal(expectedState))
		var proc map[string]any
		Expect(json.Unmarshal(after.SensorProcessing, &proc)).To(Succeed())
		Expect(proc).To(HaveKeyWithValue("expected_sha256", "digest"))
		Expect(proc).To(HaveKeyWithValue("last_error_code", "STORAGE_READ_ERROR"))
		Expect(proc["lease_token"]).To(BeNil())
		if cloudID != "" {
			Expect(after.SensorNextAttemptAt).To(BeNil())
			Expect(proc["retry_not_before"]).To(BeNil())
		} else {
			Expect(after.SensorNextAttemptAt).NotTo(BeNil())
		}
	},
		Entry("Cloud Tasks waits for manual recovery", "dispatch-2", db.SensorStateFailed),
		Entry("legacy Redis recovery keeps its backoff", "", db.SensorStatePending),
	)

	It("rejects stale worker updates if lease expired and another worker superseded", func() {
		sessionID := "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		reqUUID := "c0000000-0000-0000-0000-000000000002"

		procData := map[string]any{
			"schema_version":    1,
			"request_id":        reqUUID,
			"object_name":       "some/path.ndjson",
			"target_generation": "100",
			"attempts":          1,
		}
		procJSON, _ := json.Marshal(procData)

		// Set state already COMPLETED with higher version
		analysis = testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:        sessionID,
			ProfileID:        profile.ID,
			Status:           "COMPLETED",
			SensorState:      db.SensorStateCompleted,
			SensorVersion:    2,
			SensorProcessing: db.JSONDocument(procJSON),
		})

		// Worker receives old task for version 1
		task, err := worker.NewSensorTelemetryTask(analysis.ID, profile.ID, reqUUID, 1)
		Expect(err).NotTo(HaveOccurred())

		err = w.HandleSensorTelemetryTask(context.Background(), task)
		Expect(err).NotTo(HaveOccurred())

		// Verify row was NOT modified
		var current db.AnalysisResult
		Expect(dbConn.First(&current, analysis.ID).Error).NotTo(HaveOccurred())
		Expect(current.SensorVersion).To(Equal(int64(2)))
		Expect(current.SensorState).To(Equal(db.SensorStateCompleted))
	})

	It("transitions to FAILED when max attempts (5) are reached", func() {
		sessionID := "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		reqUUID := "c0000000-0000-0000-0000-000000000003"

		procData := map[string]any{
			"schema_version":    1,
			"request_id":        reqUUID,
			"object_name":       "some/path.ndjson",
			"target_generation": "100",
			"attempts":          5, // Already reached 5 attempts
		}
		procJSON, _ := json.Marshal(procData)

		now := time.Now().UTC()
		analysis = testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:           sessionID,
			ProfileID:           profile.ID,
			Status:              "COMPLETED",
			SensorState:         db.SensorStatePending,
			SensorVersion:       1,
			SensorProcessing:    db.JSONDocument(procJSON),
			SensorNextAttemptAt: &now,
		})

		task, err := worker.NewSensorTelemetryTask(analysis.ID, profile.ID, reqUUID, 1)
		Expect(err).NotTo(HaveOccurred())

		err = w.HandleSensorTelemetryTask(context.Background(), task)
		Expect(err).NotTo(HaveOccurred())

		var current db.AnalysisResult
		Expect(dbConn.First(&current, analysis.ID).Error).NotTo(HaveOccurred())
		Expect(current.SensorState).To(Equal(db.SensorStateFailed))
	})

	It("computes v3 HRR+ENMO hybrid intensity and promotes profile to personal_chest_v1 after 3 valid completed sessions without mutating past summaries", func() {
		buildV3NDJSON := func(sessionID string) string {
			const totalSec = 125
			var sb strings.Builder
			sb.WriteString(fmt.Sprintf(`{"k":"meta","t":0,"schema_version":"2.0.0","workout_session_id":"%s","profile_id":%d,"clock_source":"capture_clock","base_epoch_ms":1700000000000}`+"\n", sessionID, profile.ID))
			sb.WriteString(`{"k":"stream_start","t":0,"stream_id":1,"sampling":{"acc_hz":25,"acc_range_g":8,"acc_resolution_bits":16}}` + "\n")
			accSamples := strings.Repeat("[0,0,1.25],", 24) + "[0,0,1.25]"
			for sec := 0; sec <= totalSec; sec++ {
				tMs := sec * 1000
				sb.WriteString(fmt.Sprintf(`{"k":"hr","t":%d,"bpm":150,"contact":true}`+"\n", tMs))
				if sec < totalSec {
					// 1.25g -> ENMO = 0.25g across 25Hz samples
					sb.WriteString(fmt.Sprintf(`{"k":"acc","t":%d,"stream_id":1,"dt":40,"v":[%s]}`+"\n", tMs, accSamples))
				}
			}
			sb.WriteString(fmt.Sprintf(`{"k":"end","t":%d,"pause_intervals":[],"device":{"battery_percent_end":88},"summary":{"hr_samples":%d,"acc_samples":%d,"dropped_packets":null,"gaps":0,"write_failures":0,"dropped_lines":0}}`+"\n", totalSec*1000, totalSec+1, totalSec*25))
			return sb.String()
		}

		var firstRowID, thirdRowID uint
		for idx := 1; idx <= 3; idx++ {
			sid := fmt.Sprintf("WOD-20261025-01HYBRIDV3000%d", idx)
			reqID := fmt.Sprintf("d0000000-0000-0000-0000-00000000000%d", idx)
			ndjson := buildV3NDJSON(sid)
			objectName := fmt.Sprintf("videos/%d/%s/sensor_telemetry_v1_%s.ndjson", profile.ID, sid, reqID)
			storageTransport.New(testhelpers.GCSBaseURL).
				Get(fmt.Sprintf("/test-bucket/%s?generation=100", objectName)).
				Reply(http.StatusOK).
				BodyString(ndjson)
			sumHash := sha256.Sum256([]byte(ndjson))

			restSrc := "profile"
			if idx == 1 {
				restSrc = "default_60bpm"
			}
			procData := map[string]any{
				"schema_version":    1,
				"request_id":        reqID,
				"object_name":       objectName,
				"target_generation": "100",
				"size_bytes":        int64(len(ndjson)),
				"sha256":            hex.EncodeToString(sumHash[:]),
				"attempts":          0,
				"calculation_inputs": map[string]any{
					"calculation_version": 3,
					"age":                 36,
					"max_hr":              180,
					"max_hr_source":       "estimated_220_minus_age",
					"has_hr_zones":        true,
					"resting_hr":          60,
					"resting_hr_source":   restSrc,
					"enmo_rest_g":         0.01,
					"enmo_ref_g":          0.31,
					"calibration_version": "bootstrap_chest_v1",
				},
			}
			procJSON, _ := json.Marshal(procData)
			now := time.Now().UTC()
			row := testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
				SessionID:           sid,
				ProfileID:           profile.ID,
				Status:              "COMPLETED",
				SensorState:         db.SensorStatePending,
				SensorVersion:       1,
				SensorProcessing:    db.JSONDocument(procJSON),
				SensorNextAttemptAt: &now,
			})
			if idx == 1 {
				firstRowID = row.ID
			}
			if idx == 3 {
				thirdRowID = row.ID
			}

			task, err := worker.NewSensorTelemetryTask(row.ID, profile.ID, reqID, 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(w.HandleSensorTelemetryTask(context.Background(), task)).To(Succeed())
			Expect(storageTransport.Verify()).To(Succeed())

			var updatedRow db.AnalysisResult
			Expect(dbConn.First(&updatedRow, row.ID).Error).NotTo(HaveOccurred())
			Expect(updatedRow.SensorState).To(Equal(db.SensorStateCompleted), string(updatedRow.SensorProcessing))

			var refreshedProfile db.Profile
			Expect(dbConn.First(&refreshedProfile, profile.ID).Error).NotTo(HaveOccurred())
			if idx < 3 {
				Expect(refreshedProfile.SensorCalibrationVersion).To(BeNil())
			} else {
				Expect(refreshedProfile.SensorCalibrationVersion).To(HaveValue(Equal(sensor.PersonalCalibrationVersion)))
				Expect(refreshedProfile.SensorENMORestG).NotTo(BeNil())
				Expect(refreshedProfile.SensorENMORefG).NotTo(BeNil())
				Expect(refreshedProfile.SensorCalibrationSessions).To(Equal(3))
			}
		}

		// Past session 1 must retain its frozen bootstrap_chest_v1 + default_60bpm summary
		var firstRow db.AnalysisResult
		Expect(dbConn.First(&firstRow, firstRowID).Error).NotTo(HaveOccurred())
		var firstSum sensor.SensorSummaryResult
		Expect(json.Unmarshal(firstRow.SensorSummary, &firstSum)).To(Succeed())
		Expect(firstSum.CalculationVersion).To(Equal(3))
		Expect(firstSum.CalculationInputs.RestingHRSource).To(Equal("default_60bpm"))
		Expect(firstSum.Metrics.Hybrid).NotTo(BeNil())
		Expect(firstSum.Metrics.Hybrid.CalibrationVersion).To(Equal("bootstrap_chest_v1"))
		Expect(firstSum.Metrics.Hybrid.QualityFlags).To(ContainElement("estimated_resting_hr"))
		Expect(firstSum.Metrics.Hybrid.HybridIntensity).To(HaveValue(BeNumerically("~", 76.25, 0.05)))

		// Session 3 with explicit profile resting_hr must omit estimated_resting_hr
		var thirdRow db.AnalysisResult
		Expect(dbConn.First(&thirdRow, thirdRowID).Error).NotTo(HaveOccurred())
		var thirdSum sensor.SensorSummaryResult
		Expect(json.Unmarshal(thirdRow.SensorSummary, &thirdSum)).To(Succeed())
		Expect(thirdSum.CalculationInputs.RestingHRSource).To(Equal("profile"))
		Expect(thirdSum.Metrics.Hybrid.QualityFlags).NotTo(ContainElement("estimated_resting_hr"))
	})
})
