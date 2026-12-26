package controllers_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	"github.com/gin-gonic/gin"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/controllers"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/worker"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
)

var _ = Describe("Sensor Handlers", func() {
	var (
		router    *gin.Engine
		user      db.User
		profile   db.Profile
		user2     db.User
		profile2  db.Profile
		transport *testhelpers.MockTransport
	)

	BeforeEach(func() {
		ensureTestDB()
		testhelpers.CleanupDB(dbConn)
		testhelpers.FlushRedis()
		transport = testhelpers.NewMockTransport()
		storage, err := testhelpers.NewStorageClientWithSigning("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		router = newTestRouterWithAuthService(controllers.Config{StorageClient: storage})

		birthYear1 := 1990
		profile = testhelpers.CreateProfile(dbConn, &db.Profile{
			BirthYear: &birthYear1,
		})
		Expect(dbConn.First(&user, profile.UserID).Error).NotTo(HaveOccurred())

		birthYear2 := 1995
		profile2 = testhelpers.CreateProfile(dbConn, &db.Profile{
			BirthYear: &birthYear2,
		})
		Expect(dbConn.First(&user2, profile2.UserID).Error).NotTo(HaveOccurred())
	})

	Context("CreateUploadURL protection", func() {
		It("rejects filenames starting with sensor_telemetry_v", func() {
			body, _ := json.Marshal(map[string]any{
				"session_id": "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF",
				"filename":   "sensor_telemetry_v1_someuuid.ndjson",
				"profile_id": profile.ID,
			})
			req := httptest.NewRequest("POST", "/api/v1/upload-url", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			authorizeRequest(req, &user)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			Expect(w.Code).To(Equal(http.StatusBadRequest))
			Expect(w.Body.String()).To(ContainSubstring("reserved filename prefix"))
		})
	})

	Context("POST /api/v1/sessions/:session_id/sensor-upload", func() {
		const validSessionID = "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		const reqUUID = "a0000000-0000-0000-0000-000000000001"
		const sha256Hash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

		It("successfully prepares sensor upload for a new session", func() {
			body, _ := json.Marshal(controllers.PrepareSensorUploadRequest{
				ProfileID:       profile.ID,
				RequestID:       reqUUID,
				ExpectedVersion: "0",
				SizeBytes:       1024,
				SHA256:          sha256Hash,
			})
			req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", validSessionID), bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			authorizeRequest(req, &user)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			Expect(w.Code).To(Equal(http.StatusOK))

			var resp controllers.PrepareSensorUploadResponse
			Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
			Expect(resp.RequestID).To(Equal(reqUUID))
			Expect(resp.Version).To(Equal("1"))
			Expect(resp.State).To(Equal(db.SensorStateUploading))
			Expect(resp.UploadURL).NotTo(BeEmpty())
			Expect(resp.ObjectName).To(ContainSubstring(fmt.Sprintf("videos/%d/%s/sensor_telemetry_v1_%s.ndjson", profile.ID, validSessionID, reqUUID)))
			Expect(resp.RequiredHeaders["Content-Type"]).To(Equal("application/x-ndjson"))

			// Verify analysis_results row was created with minimal PENDING video status
			var row db.AnalysisResult
			Expect(dbConn.Where("session_id = ?", validSessionID).First(&row).Error).NotTo(HaveOccurred())
			Expect(row.ProfileID).To(Equal(profile.ID))
			Expect(row.Status).To(Equal("PENDING"))
			Expect(row.SensorState).To(Equal(db.SensorStateUploading))
			Expect(row.SensorVersion).To(Equal(int64(1)))
			Expect(row.WorkoutAt).NotTo(BeNil())
			Expect(row.WorkoutAtSource).NotTo(BeNil())
			Expect(*row.WorkoutAtSource).To(Equal("session_ulid"))
		})

		It("freezes default 60 bpm resting_hr when profile resting_hr_bpm is unset while keeping DB column NULL, and uses profile resting_hr_bpm when set", func() {
			bodyMissingRest, _ := json.Marshal(controllers.PrepareSensorUploadRequest{
				ProfileID:          profile.ID,
				RequestID:          reqUUID,
				ExpectedVersion:    "0",
				SizeBytes:          1024,
				SHA256:             sha256Hash,
				CalculationVersion: 3,
			})
			req1 := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", validSessionID), bytes.NewReader(bodyMissingRest))
			req1.Header.Set("Content-Type", "application/json")
			authorizeRequest(req1, &user)
			w1 := httptest.NewRecorder()
			router.ServeHTTP(w1, req1)
			Expect(w1.Code).To(Equal(http.StatusOK))

			var row1 db.AnalysisResult
			Expect(dbConn.Where("session_id = ?", validSessionID).First(&row1).Error).NotTo(HaveOccurred())
			var proc1 controllers.SensorProcessingData
			Expect(json.Unmarshal(row1.SensorProcessing, &proc1)).To(Succeed())
			Expect(proc1.CalculationInputs.CalculationVersion).To(Equal(3))
			Expect(proc1.CalculationInputs.RestingHR).To(HaveValue(Equal(60)))
			Expect(proc1.CalculationInputs.RestingHRSource).To(Equal("default_60bpm"))
			Expect(proc1.CalculationInputs.ENMORestG).To(HaveValue(Equal(0.01)))
			Expect(proc1.CalculationInputs.ENMORefG).To(HaveValue(Equal(0.30)))
			Expect(proc1.CalculationInputs.CalibrationVersion).To(Equal("bootstrap_chest_v1"))

			var reloadedProfile db.Profile
			Expect(dbConn.First(&reloadedProfile, profile.ID).Error).NotTo(HaveOccurred())
			Expect(reloadedProfile.RestingHRBPM).To(BeNil())

			// Profile with personal calibration and resting_hr_bpm
			birthYear := 1990
			restingHR := 58
			restG := 0.015
			refG := 0.34
			calibVer := "personal_chest_v1"
			calibratedProfile := testhelpers.CreateProfile(dbConn, &db.Profile{
				UserID:                   user.ID,
				BirthYear:                &birthYear,
				RestingHRBPM:             &restingHR,
				SensorENMORestG:          &restG,
				SensorENMORefG:           &refG,
				SensorCalibrationVersion: &calibVer,
			})

			sid2 := "WOD-20260408-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
			bodyCalibrated, _ := json.Marshal(controllers.PrepareSensorUploadRequest{
				ProfileID:          calibratedProfile.ID,
				RequestID:          "a0000000-0000-0000-0000-000000000099",
				ExpectedVersion:    "0",
				SizeBytes:          1024,
				SHA256:             sha256Hash,
				CalculationVersion: 3,
			})
			req2 := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", sid2), bytes.NewReader(bodyCalibrated))
			req2.Header.Set("Content-Type", "application/json")
			authorizeRequest(req2, &user)
			w2 := httptest.NewRecorder()
			router.ServeHTTP(w2, req2)
			Expect(w2.Code).To(Equal(http.StatusOK))

			var row2 db.AnalysisResult
			Expect(dbConn.Where("session_id = ?", sid2).First(&row2).Error).NotTo(HaveOccurred())
			var proc2 controllers.SensorProcessingData
			Expect(json.Unmarshal(row2.SensorProcessing, &proc2)).To(Succeed())
			Expect(proc2.CalculationInputs.CalculationVersion).To(Equal(3))
			Expect(proc2.CalculationInputs.RestingHR).To(HaveValue(Equal(58)))
			Expect(proc2.CalculationInputs.RestingHRSource).To(Equal("profile"))
			Expect(proc2.CalculationInputs.ENMORestG).To(HaveValue(Equal(0.015)))
			Expect(proc2.CalculationInputs.ENMORefG).To(HaveValue(Equal(0.34)))
			Expect(proc2.CalculationInputs.CalibrationVersion).To(Equal("personal_chest_v1"))
		})

		It("returns identical response on idempotent retry of identical request", func() {
			body, _ := json.Marshal(controllers.PrepareSensorUploadRequest{
				ProfileID:       profile.ID,
				RequestID:       reqUUID,
				ExpectedVersion: "0",
				SizeBytes:       1024,
				SHA256:          sha256Hash,
			})
			req1 := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", validSessionID), bytes.NewReader(body))
			req1.Header.Set("Content-Type", "application/json")
			authorizeRequest(req1, &user)

			w1 := httptest.NewRecorder()
			router.ServeHTTP(w1, req1)
			Expect(w1.Code).To(Equal(http.StatusOK))

			req2 := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", validSessionID), bytes.NewReader(body))
			req2.Header.Set("Content-Type", "application/json")
			authorizeRequest(req2, &user)

			w2 := httptest.NewRecorder()
			router.ServeHTTP(w2, req2)
			Expect(w2.Code).To(Equal(http.StatusOK))

			var resp1, resp2 controllers.PrepareSensorUploadResponse
			Expect(json.Unmarshal(w1.Body.Bytes(), &resp1)).To(Succeed())
			Expect(json.Unmarshal(w2.Body.Bytes(), &resp2)).To(Succeed())
			Expect(resp2.Version).To(Equal(resp1.Version))
			Expect(resp2.RequestID).To(Equal(resp1.RequestID))
		})

		It("rejects conflicting payload for the same request ID", func() {
			body1, _ := json.Marshal(controllers.PrepareSensorUploadRequest{
				ProfileID:       profile.ID,
				RequestID:       reqUUID,
				ExpectedVersion: "0",
				SizeBytes:       1024,
				SHA256:          sha256Hash,
			})
			req1 := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", validSessionID), bytes.NewReader(body1))
			req1.Header.Set("Content-Type", "application/json")
			authorizeRequest(req1, &user)
			w1 := httptest.NewRecorder()
			router.ServeHTTP(w1, req1)
			Expect(w1.Code).To(Equal(http.StatusOK))

			// Different size
			body2, _ := json.Marshal(controllers.PrepareSensorUploadRequest{
				ProfileID:       profile.ID,
				RequestID:       reqUUID,
				ExpectedVersion: "0",
				SizeBytes:       2048,
				SHA256:          sha256Hash,
			})
			req2 := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", validSessionID), bytes.NewReader(body2))
			req2.Header.Set("Content-Type", "application/json")
			authorizeRequest(req2, &user)
			w2 := httptest.NewRecorder()
			router.ServeHTTP(w2, req2)
			Expect(w2.Code).To(Equal(http.StatusConflict))
			Expect(w2.Body.String()).To(ContainSubstring("REQUEST_CONTENT_CONFLICT"))
		})

		It("rejects version conflict when expected_version does not match current sensor_version", func() {
			body1, _ := json.Marshal(controllers.PrepareSensorUploadRequest{
				ProfileID:       profile.ID,
				RequestID:       reqUUID,
				ExpectedVersion: "0",
				SizeBytes:       1024,
				SHA256:          sha256Hash,
			})
			req1 := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", validSessionID), bytes.NewReader(body1))
			req1.Header.Set("Content-Type", "application/json")
			authorizeRequest(req1, &user)
			w1 := httptest.NewRecorder()
			router.ServeHTTP(w1, req1)
			Expect(w1.Code).To(Equal(http.StatusOK))

			// Attempt another prepare with wrong expected_version "0" (current is 1)
			body2, _ := json.Marshal(controllers.PrepareSensorUploadRequest{
				ProfileID:       profile.ID,
				RequestID:       "b0000000-0000-0000-0000-000000000002",
				ExpectedVersion: "0",
				SizeBytes:       1024,
				SHA256:          sha256Hash,
			})
			req2 := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", validSessionID), bytes.NewReader(body2))
			req2.Header.Set("Content-Type", "application/json")
			authorizeRequest(req2, &user)
			w2 := httptest.NewRecorder()
			router.ServeHTTP(w2, req2)
			Expect(w2.Code).To(Equal(http.StatusConflict))
			Expect(w2.Body.String()).To(ContainSubstring("SENSOR_VERSION_CONFLICT"))
		})

		It("rejects access from user not owning the profile (403)", func() {
			body, _ := json.Marshal(controllers.PrepareSensorUploadRequest{
				ProfileID:       profile.ID,
				RequestID:       reqUUID,
				ExpectedVersion: "0",
				SizeBytes:       1024,
				SHA256:          sha256Hash,
			})
			req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", validSessionID), bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			// user2 tries to act as profile (owned by user1)
			authorizeRequest(req, &user2)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			Expect(w.Code).To(Equal(http.StatusForbidden))
		})

		It("rejects session owned by another user at authorization middleware", func() {
			// Pre-create session owned by profile2
			testhelpers.CreateSession(dbConn, &db.Session{
				SessionID: validSessionID,
				ProfileID: profile2.ID,
			})

			// user1 tries to prepare for validSessionID with profile
			body, _ := json.Marshal(controllers.PrepareSensorUploadRequest{
				ProfileID:       profile.ID,
				RequestID:       reqUUID,
				ExpectedVersion: "0",
				SizeBytes:       1024,
				SHA256:          sha256Hash,
			})
			req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", validSessionID), bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			authorizeRequest(req, &user)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			Expect(w.Code).To(Equal(http.StatusForbidden))
		})
	})

	Context("GET /api/v1/sessions/:session_id/sensor-status", func() {
		const validSessionID = "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"

		It("returns NONE for a session with no sensor record", func() {
			req := httptest.NewRequest("GET", fmt.Sprintf("/api/v1/sessions/%s/sensor-status?profile_id=%d", validSessionID, profile.ID), nil)
			authorizeRequest(req, &user)

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			Expect(w.Code).To(Equal(http.StatusOK))

			var resp controllers.SensorStatusResponse
			Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
			Expect(resp.State).To(Equal(db.SensorStateNone))
			Expect(resp.Version).To(Equal("0"))
		})

		It("allows manual processing even if a retired Redis task was on its last attempt", func() {
			testhelpers.CreateAnalysisResultWithSession(dbConn, &db.AnalysisResult{
				SessionID: validSessionID, ProfileID: profile.ID, Status: "COMPLETED",
				SensorVersion: 1, SensorState: db.SensorStateFailed,
				SensorProcessing: db.JSONDocument(`{
					"request_id":"upload-1", "object_name":"sensor.ndjson", "target_generation":"123",
					"attempts":5, "last_error_code":"REDIS_QUEUE_DISABLED"
				}`),
			})
			path := fmt.Sprintf("/api/v1/sessions/%s/sensor-status?profile_id=%d", validSessionID, profile.ID)
			req := newAuthorizedJSONRequest(http.MethodGet, path, "", &user)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			Expect(w.Code).To(Equal(http.StatusOK))
			var resp controllers.SensorStatusResponse
			Expect(json.Unmarshal(w.Body.Bytes(), &resp)).To(Succeed())
			Expect(resp.LastErrorCode).To(HaveValue(Equal(worker.RedisQueueDisabledCode)))
			Expect(resp.Retryable).To(BeTrue())
		})
	})

	Context("POST /api/v1/sessions/:session_id/sensor-complete", func() {
		const validSessionID = "WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		const reqUUID = "a0000000-0000-0000-0000-000000000001"
		const sha256Hash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

		It("returns 404 UPLOAD_NOT_FOUND when object does not exist in storage", func() {
			// First prepare
			body, _ := json.Marshal(controllers.PrepareSensorUploadRequest{
				ProfileID:       profile.ID,
				RequestID:       reqUUID,
				ExpectedVersion: "0",
				SizeBytes:       1024,
				SHA256:          sha256Hash,
			})
			req1 := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-upload", validSessionID), bytes.NewReader(body))
			req1.Header.Set("Content-Type", "application/json")
			authorizeRequest(req1, &user)
			w1 := httptest.NewRecorder()
			router.ServeHTTP(w1, req1)
			Expect(w1.Code).To(Equal(http.StatusOK))

			// Metadata lookup must return an actual GCS 404.
			object := fmt.Sprintf("videos/%d/%s/sensor_telemetry_v1_%s.ndjson", profile.ID, validSessionID, reqUUID)
			transport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/test-bucket/o/" + url.PathEscape(object)).Reply(http.StatusNotFound).JSON(map[string]any{"error": map[string]any{"code": 404, "message": "Not Found"}})
			// Now complete without uploading
			completeBody, _ := json.Marshal(controllers.CompleteSensorUploadRequest{
				ProfileID: profile.ID,
				RequestID: reqUUID,
				Version:   "1",
			})
			req2 := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/sessions/%s/sensor-complete", validSessionID), bytes.NewReader(completeBody))
			req2.Header.Set("Content-Type", "application/json")
			authorizeRequest(req2, &user)
			w2 := httptest.NewRecorder()
			router.ServeHTTP(w2, req2)
			Expect(w2.Code).To(Equal(http.StatusNotFound))
			Expect(w2.Body.String()).To(ContainSubstring("UPLOAD_NOT_FOUND"))
		})
	})
})

var _ = Describe("POST /api/v1/sessions/:session_id/sensor-upload calculation version", func() {
	BeforeEach(func() {
		ensureTestDB()
		testhelpers.CleanupDB(dbConn)
		testhelpers.FlushRedis()
	})

	It("pins version two or three per request and defaults legacy requests to version one", func() {
		storage, err := testhelpers.NewStorageClientWithSigning("test-bucket", testhelpers.NewMockTransport())
		Expect(err).NotTo(HaveOccurred())
		router := newTestRouterWithAuthService(controllers.Config{StorageClient: storage})
		profile := testhelpers.CreateProfile(dbConn, &db.Profile{})
		var user db.User
		Expect(dbConn.First(&user, profile.UserID).Error).To(Succeed())
		for _, version := range []int{0, 2, 3} {
			sid := fmt.Sprintf("WOD-20260908-01JQXYZ3K4M5N6P7Q8R9ABCDEF%d", version)
			payload := controllers.PrepareSensorUploadRequest{ProfileID: profile.ID, RequestID: fmt.Sprintf("a0000000-0000-0000-0000-00000000000%d", version), ExpectedVersion: "0", SizeBytes: 1024, SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", CalculationVersion: version}
			send := func() *httptest.ResponseRecorder {
				body, err := json.Marshal(payload)
				Expect(err).NotTo(HaveOccurred())
				req := httptest.NewRequest("POST", "/api/v1/sessions/"+sid+"/sensor-upload", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				authorizeRequest(req, &user)
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				return w
			}
			w := send()
			Expect(w.Code).To(Equal(http.StatusOK), w.Body.String())
			var row db.AnalysisResult
			Expect(dbConn.Where("session_id = ?", sid).First(&row).Error).To(Succeed())
			var proc controllers.SensorProcessingData
			Expect(json.Unmarshal(row.SensorProcessing, &proc)).To(Succeed())
			expected := version
			if expected == 0 {
				expected = 1
			}
			Expect(proc.CalculationInputs.CalculationVersion).To(Equal(expected))
			Expect(send().Code).To(Equal(http.StatusOK))
			mismatch := 1
			if expected == 1 {
				mismatch = 2
			}
			payload.CalculationVersion = mismatch
			Expect(send().Code).To(Equal(http.StatusConflict))
			if expected != 3 {
				payload.CalculationVersion = 3
				Expect(send().Code).To(Equal(http.StatusConflict))
			}
			payload.CalculationVersion = 4
			Expect(send().Code).To(Equal(http.StatusBadRequest))
		}
	})
})

var _ = Describe("POST /api/v1/sessions/:session_id/sensor-complete", Ordered, ContinueOnFailure, func() {
	const (
		sid       = "WOD-20260908-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		requestID = "a0000000-0000-0000-0000-000000000001"
		queue     = "projects/test/locations/asia-northeast3/queues/sensor"
	)
	var (
		router    *gin.Engine
		transport *testhelpers.MockTransport
		user      db.User
		profile   db.Profile
	)

	BeforeAll(func() {
		ensureTestDB()
		transport = testhelpers.NewMockTransport()
		storage, err := testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		service, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(&http.Client{Transport: transport}))
		Expect(err).NotTo(HaveOccurred())
		redis := testhelpers.NewQueueClient()
		DeferCleanup(redis.Close)
		routing := worker.NewRoutingQueueClient(redis, service, worker.CloudTasksConfig{
			EnabledTypes: []string{worker.TypeSensorTelemetry},
			QueuePaths:   map[string]string{worker.TypeSensorTelemetry: queue},
			TargetURL:    "https://worker-http.run.app/tasks",
		})
		router = newTestRouterWithAuthService(controllers.Config{StorageClient: storage, QueueClient: routing})
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(dbConn)
		testhelpers.FlushRedis()
		transport.Reset()
		profile = testhelpers.CreateProfile(dbConn, &db.Profile{})
		Expect(dbConn.First(&user, profile.UserID).Error).To(Succeed())
		object := fmt.Sprintf("videos/%d/%s/sensor_telemetry_v1_%s.ndjson", profile.ID, sid, requestID)
		data, err := json.Marshal(controllers.SensorProcessingData{
			RequestID:         requestID,
			ObjectName:        object,
			UploadExpiresAt:   time.Now().Add(time.Hour),
			ExpectedSizeBytes: 100,
		})
		Expect(err).NotTo(HaveOccurred())
		testhelpers.CreateAnalysisResultWithSession(dbConn, &db.AnalysisResult{
			SessionID: sid, ProfileID: profile.ID, Status: "COMPLETED",
			SensorVersion: 1, SensorState: db.SensorStateUploading, SensorProcessing: db.JSONDocument(data),
		})
		transport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/test-bucket/o/" + url.PathEscape(object)).
			Reply(http.StatusOK).JSON(map[string]string{
			"generation": "12345", "size": "100", "contentType": "application/x-ndjson",
		})
	})

	post := func(action string) *httptest.ResponseRecorder {
		body, err := json.Marshal(controllers.CompleteSensorUploadRequest{
			ProfileID: profile.ID, RequestID: requestID, Version: "1",
		})
		Expect(err).NotTo(HaveOccurred())
		req := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/sessions/"+sid+"/"+action, string(body), &user)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	expectDispatch := func(status int) {
		transport.New("https://cloudtasks.googleapis.com").Post("/v2/" + queue + "/tasks").
			Reply(status).JSON(map[string]any{})
	}

	saved := func() (db.AnalysisResult, controllers.SensorProcessingData) {
		var row db.AnalysisResult
		Expect(dbConn.Where("session_id = ?", sid).First(&row).Error).To(Succeed())
		var processing controllers.SensorProcessingData
		Expect(json.Unmarshal(row.SensorProcessing, &processing)).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
		return row, processing
	}

	It("exposes a rejected Cloud Tasks dispatch as a failed upload with the generation available for manual processing", func() {
		expectDispatch(http.StatusForbidden)
		w := post("sensor-complete")
		Expect(w.Code).To(Equal(http.StatusServiceUnavailable), w.Body.String())
		Expect(decodeMapBody(w)).To(HaveKeyWithValue("error_code", "SENSOR_ENQUEUE_FAILED"))
		row, proc := saved()
		Expect(row.SensorState).To(Equal(db.SensorStateFailed))
		Expect(row.SensorNextAttemptAt).To(BeNil())
		Expect(proc.LastErrorCode).To(HaveValue(Equal("SENSOR_ENQUEUE_FAILED")))
		Expect(proc.TargetGeneration).To(HaveValue(Equal("12345")))
	})

	It("keeps an ambiguous Cloud Tasks dispatch pending and blocks duplicate reprocessing", func() {
		expectDispatch(http.StatusGatewayTimeout)
		Expect(post("sensor-complete").Code).To(Equal(http.StatusAccepted))
		Expect(post("sensor-reprocess").Code).To(Equal(http.StatusConflict))
		row, proc := saved()
		Expect(row.SensorState).To(Equal(db.SensorStatePending))
		Expect(row.SensorNextAttemptAt).To(HaveValue(BeTemporally(">", time.Now())))
		Expect(proc.CloudTaskID).NotTo(BeEmpty())
	})

	It("gives manual reprocessing a fresh Cloud Tasks ID tied to the persisted reservation", func() {
		expectDispatch(http.StatusForbidden)
		Expect(post("sensor-complete").Code).To(Equal(http.StatusServiceUnavailable))
		_, failed := saved()
		transport.Reset()
		expectDispatch(http.StatusOK)
		Expect(post("sensor-reprocess").Code).To(Equal(http.StatusAccepted))
		row, proc := saved()
		Expect(row.SensorState).To(Equal(db.SensorStatePending))
		Expect(proc.CloudTaskID).NotTo(Equal(failed.CloudTaskID))
		Expect(proc.LastErrorCode).To(BeNil())
		var create cloudtasks.CreateTaskRequest
		Expect(json.Unmarshal(transport.Requests()[0].Body, &create)).To(Succeed())
		Expect(create.Task.Name).To(HavePrefix(queue + "/tasks/" + proc.CloudTaskID + "_"))
		body, err := base64.StdEncoding.DecodeString(create.Task.HttpRequest.Body)
		Expect(err).NotTo(HaveOccurred())
		var env worker.CloudTasksTaskEnvelope
		Expect(json.Unmarshal(body, &env)).To(Succeed())
		var payload worker.SensorTelemetryPayload
		Expect(json.Unmarshal(env.Payload, &payload)).To(Succeed())
		Expect(payload.CloudTaskID).To(Equal(proc.CloudTaskID))
		Expect(payload.RequestID).To(Equal(requestID))
	})
})

var _ = Describe("POST /api/v1/sessions/:session_id/sensor-reprocess", func() {
	var (
		router  *gin.Engine
		user    db.User
		profile db.Profile
	)

	BeforeEach(func() {
		ensureTestDB()
		testhelpers.CleanupDB(dbConn)
		testhelpers.FlushRedis()
		storage, err := testhelpers.NewStorageClientWithSigning("test-bucket", testhelpers.NewMockTransport())
		Expect(err).NotTo(HaveOccurred())
		router = newTestRouterWithAuthService(controllers.Config{StorageClient: storage})
		profile = testhelpers.CreateProfile(dbConn, &db.Profile{})
		Expect(dbConn.First(&user, profile.UserID).Error).To(Succeed())
	})

	It("returns 400 if no sensor data was recorded for the session", func() {
		sid := "WOD-20260908-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID: sid,
			ProfileID: profile.ID,
			Status:    "COMPLETED",
		})

		body, _ := json.Marshal(map[string]any{"profile_id": profile.ID})
		req := httptest.NewRequest("POST", "/api/v1/sessions/"+sid+"/sensor-reprocess", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		authorizeRequest(req, &user)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(w.Body.String()).To(ContainSubstring("NO_SENSOR_DATA"))
	})

	It("retains legacy integrity metadata and clears the prior Cloud Tasks reservation after rollback", func() {
		sid := "WOD-20260908-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		row := testhelpers.CreateAnalysisResultWithSession(dbConn, &db.AnalysisResult{
			SessionID:     sid,
			ProfileID:     profile.ID,
			Status:        "COMPLETED",
			SensorState:   db.SensorStateFailed,
			SensorVersion: 1,
			SensorProcessing: db.JSONDocument(`{
				"request_id": "old-upload",
				"cloud_task_id": "previous-dispatch",
				"object_name": "sensor.ndjson",
				"target_generation": "12345",
				"sha256": "prior-digest",
				"size_bytes": 512
			}`),
		})
		path := fmt.Sprintf("/api/v1/sessions/%s/sensor-reprocess?profile_id=%d", sid, profile.ID)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, newAuthorizedJSONRequest(http.MethodPost, path, "", &user))
		Expect(w.Code).To(Equal(http.StatusAccepted), w.Body.String())
		Expect(dbConn.First(&row, row.ID).Error).To(Succeed())
		var saved map[string]any
		Expect(json.Unmarshal(row.SensorProcessing, &saved)).To(Succeed())
		Expect(saved).To(HaveKeyWithValue("sha256", "prior-digest"))
		Expect(saved).To(HaveKeyWithValue("size_bytes", float64(512)))
		Expect(saved).NotTo(HaveKey("cloud_task_id"))
	})

	It("resets FAILED sensor state to PENDING and enqueues task", func() {
		sid := "WOD-20260908-01JQXYZ3K4M5N6P7Q8R9ABCDEF"
		targetGen := "12345"
		lastErr := "QUALITY_CHECK_FAILED"
		proc := controllers.SensorProcessingData{
			SchemaVersion:    1,
			RequestID:        "a0000000-0000-0000-0000-000000000001",
			ObjectName:       fmt.Sprintf("videos/%d/%s/sensor_telemetry_v1_a.ndjson", profile.ID, sid),
			TargetGeneration: &targetGen,
			Attempts:         1,
			LastErrorCode:    &lastErr,
		}
		procJSON, _ := json.Marshal(proc)

		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:        sid,
			ProfileID:        profile.ID,
			Status:           "COMPLETED",
			SensorState:      db.SensorStateFailed,
			SensorVersion:    1,
			SensorProcessing: db.JSONDocument(procJSON),
		})

		body, _ := json.Marshal(map[string]any{"profile_id": profile.ID})
		req := httptest.NewRequest("POST", "/api/v1/sessions/"+sid+"/sensor-reprocess", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		authorizeRequest(req, &user)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusAccepted))

		var updated db.AnalysisResult
		Expect(dbConn.Where("session_id = ?", sid).First(&updated).Error).To(Succeed())
		Expect(updated.SensorState).To(Equal(db.SensorStatePending))

		var procAfter controllers.SensorProcessingData
		Expect(json.Unmarshal(updated.SensorProcessing, &procAfter)).To(Succeed())
		Expect(procAfter.Attempts).To(Equal(0))
		Expect(procAfter.LastErrorCode).To(BeNil())
	})
})
