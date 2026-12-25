package controllers_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"
	"github.com/oklog/ulid/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/auth"
	"github.com/wod-strategist/api/internal/controllers"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/logger"
	"github.com/wod-strategist/api/internal/server"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/wodeval"
	"github.com/wod-strategist/api/internal/worker"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var (
	dbConn          *gorm.DB
	inspector       *asynq.Inspector
	authService     *auth.Service
	defaultTestUser db.User
	dbOnce          sync.Once
)

func ensureTestDB() {
	dbOnce.Do(func() {
		var err error
		dbConn, err = testhelpers.InitDB()
		Expect(err).NotTo(HaveOccurred())
		inspector = testhelpers.NewQueueInspector()

		testJWTSecret := []byte(os.Getenv("JWT_SIGNING_SECRET"))
		authService = auth.NewService(dbConn, []byte(testJWTSecret))
	})
}

var _ = BeforeSuite(func() {
	testhelpers.InitLogger()
})

var _ = AfterSuite(func() {
	if inspector != nil {
		_ = inspector.Close()
	}
	if dbConn != nil {
		sqlDB, err := dbConn.DB()
		Expect(err).NotTo(HaveOccurred())
		Expect(sqlDB.Close()).To(Succeed())
	}
})

func resetControllerTestState() uint {
	GinkgoHelper()

	ensureTestDB()
	testhelpers.CleanupDB(dbConn)
	testhelpers.FlushRedis()

	p := testhelpers.CreateProfile(dbConn, &db.Profile{})
	Expect(dbConn.First(&defaultTestUser, p.UserID).Error).NotTo(HaveOccurred())
	return p.ID
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func newTestRouter(config controllers.Config) *gin.Engine {
	gin.SetMode(gin.TestMode)
	if os.Getenv("SHOW_LOG") == "true" {
		loggerConfig := zap.NewDevelopmentConfig()
		loggerConfig.Level = zap.NewAtomicLevelAt(zap.WarnLevel)
		loggerConfig.DisableStacktrace = true
		logger.Log, _ = loggerConfig.Build()
	} else {
		logger.Log = zap.NewNop()
	}

	config.DB = dbConn
	config.AnalysisResults = controllers.NewGormAnalysisResultRepository(dbConn)
	config.Profiles = controllers.NewGormProfileRepository(dbConn)
	config.HighlightResults = controllers.NewGormHighlightResultRepository(dbConn)
	if config.StorageClient == nil {
		storageClient, err := testhelpers.NewStorageClient("test-bucket", testhelpers.NewMockTransport())
		Expect(err).NotTo(HaveOccurred())
		config.StorageClient = storageClient
	}

	controller, err := controllers.New(config)
	Expect(err).NotTo(HaveOccurred())
	router, err := server.SetupRouter("test", nil, controller, nil, authService)
	Expect(err).NotTo(HaveOccurred())
	return router
}

// newTestRouterWithAuthService is an alias retained for older call sites.
// Production SetupRouter always requires an auth service.
func newTestRouterWithAuthService(config controllers.Config) *gin.Engine {
	return newTestRouter(config)
}

func authorizeRequest(req *http.Request, user ...*db.User) {
	u := &defaultTestUser
	if len(user) > 0 {
		u = user[0]
	}
	token, err := authService.IssueTokenByUser(u)
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+token)
}

func newAuthorizedJSONRequest(method string, path string, body string, user ...*db.User) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	authorizeRequest(req, user...)
	return req
}

func decodeMapBody(w *httptest.ResponseRecorder) map[string]any {
	var body map[string]any
	Expect(json.Unmarshal(w.Body.Bytes(), &body)).To(Succeed())
	return body
}

// newBrokenQueueClient returns an asynq.Client that will fail on Enqueue
// because it points at an unreachable Redis address.
func newBrokenQueueClient() *asynq.Client {
	return asynq.NewClient(asynq.RedisClientOpt{Addr: "localhost:1"})
}

// gcsUploadURL builds the exact URL path the GCS Go client sends for a
// multipart upload to the given bucket and object name.
func gcsUploadURL(bucket, objectName string) string {
	return "/upload/storage/v1/b/" + bucket + "/o?alt=json&name=" + objectName + "&prettyPrint=false&projection=full&uploadType=multipart"
}

// gcsListObjectsURL builds the URL path the GCS JSON API uses to list objects
// under a prefix. MockTransport checks only the query params specified in the
// expectation, so other params (alt, prettyPrint, projection) are ignored.
func gcsListObjectsURL(bucket, prefix string) string {
	return "/storage/v1/b/" + bucket + "/o?prefix=" + url.QueryEscape(prefix)
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

var _ = Describe("GET /health", func() {
	BeforeEach(func() {
		ensureTestDB()
	})

	It("returns the configured commit and RFC3339 time", func() {
		router := newTestRouter(controllers.Config{GitCommit: "abc123"})

		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))

		body := decodeMapBody(w)
		Expect(body["status"]).To(Equal("ok"))
		Expect(body["commit"]).To(Equal("abc123"))
		Expect(body).To(HaveKey("time"))
	})
})

var _ = Describe("POST /api/v1/upload-url", func() {
	var router *gin.Engine

	BeforeEach(func() {
		resetControllerTestState()

		transport := testhelpers.NewMockTransport()
		storageClient, err := testhelpers.NewStorageClientWithSigning("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		router = newTestRouter(controllers.Config{
			StorageClient: storageClient,
			BucketName:    "test-bucket",
		})
	})

	It("returns bad request for malformed json", func() {
		req := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/upload-url", `{"session_id":`)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(decodeMapBody(w)["error"]).To(Equal("invalid request body"))
	})

	It("requires session_id", func() {
		req := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/upload-url", `{"filename":"video.mp4"}`)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(decodeMapBody(w)["error"]).To(Equal("session_id is required"))
	})

	It("requires filename", func() {
		req := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/upload-url", `{"session_id":"session-1"}`)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(decodeMapBody(w)["error"]).To(Equal("filename is required"))
	})

	It("rejects invalid session_id and path traversal", func() {
		req := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/upload-url",
			`{"session_id":"../../session-1","filename":"..\\\\folder\\\\video.mp4"}`,
		)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusBadRequest))
		body := decodeMapBody(w)
		Expect(body["error"]).To(Equal("invalid session_id format"))
	})

	It("returns internal error when storage fails", func() {
		// Client WITHOUT signing credentials → GenerateSignedURL will fail.
		transport := testhelpers.NewMockTransport()
		noSignClient, err := testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		failRouter := newTestRouter(controllers.Config{
			StorageClient: noSignClient,
			BucketName:    "test-bucket",
		})

		req := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/upload-url",
			`{"session_id":"session-1","filename":"video.mp4"}`,
		)
		w := httptest.NewRecorder()
		failRouter.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusInternalServerError))
		Expect(decodeMapBody(w)["error"]).To(Equal("failed to generate upload URL"))
	})

	It("routes profile-scoped chunk videos to tmp/ while keeping other assets under videos/", func() {
		req := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/upload-url",
			`{"session_id":"WOD-20261223-01ABC","profile_id":1,"filename":"chunk_abc_01DEF.mp4"}`,
		)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(http.StatusOK))
		Expect(decodeMapBody(w)["gcs_uri"]).To(Equal("gs://test-bucket/tmp/1/WOD-20261223-01ABC/chunk_abc_01DEF.mp4"))

		req2 := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/upload-url",
			`{"session_id":"WOD-20261223-01ABC","profile_id":1,"filename":"apple_ai_01DEF.json"}`,
		)
		w2 := httptest.NewRecorder()
		router.ServeHTTP(w2, req2)
		Expect(w2.Code).To(Equal(http.StatusOK))
		Expect(decodeMapBody(w2)["gcs_uri"]).To(Equal("gs://test-bucket/videos/1/WOD-20261223-01ABC/apple_ai_01DEF.json"))
	})
})

var _ = Describe("POST /api/v1/upload-complete", func() {
	var (
		queueClient *asynq.Client
		router      *gin.Engine
		profileID   uint
	)

	BeforeEach(func() {
		profileID = resetControllerTestState()
		queueClient = testhelpers.NewQueueClient()
		DeferCleanup(queueClient.Close)

		transport := testhelpers.NewMockTransport()
		storageClient, err := testhelpers.NewStorageClientWithSigning("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		router = newTestRouter(controllers.Config{
			QueueClient:          queueClient,
			StorageClient:        storageClient,
			BucketName:           "test-bucket",
			NewVideoAnalysisTask: worker.NewVideoAnalysisTask,
		})
	})

	DescribeTable("returns validation errors for bad input",
		func(body string, wantStatus int, wantError string) {
			req := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/upload-complete", body)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			Expect(w.Code).To(Equal(wantStatus))
			Expect(decodeMapBody(w)["error"]).To(Equal(wantError))
		},
		Entry("malformed json", `{"session_id":`, http.StatusBadRequest, "invalid request body"),
		Entry("missing session id", `{"gcs_uri":"gs://test-bucket-name/videos/1/session-1/video.mp4","movements":[]}`, http.StatusBadRequest, "session_id is required"),
		Entry("missing gcs uri", `{"session_id":"session-1","movements":[]}`, http.StatusBadRequest, "gcs_uri is required"),
		Entry("missing movements", `{"session_id":"session-1","gcs_uri":"gs://test-bucket-name/videos/1/session-1/video.mp4"}`, http.StatusBadRequest, "movements is required"),
		Entry("missing profile id", `{"session_id":"session-1","gcs_uri":"gs://test-bucket-name/videos/1/session-1/video.mp4","movements":[]}`, http.StatusBadRequest, "profile_id is required"),
		Entry("invalid gcs scheme", `{"session_id":"session-1","gcs_uri":"https://test-bucket-name/videos/1/session-1/video.mp4","movements":[],"profile_id":1}`, http.StatusBadRequest, "invalid GCS URI"),
		Entry("missing gcs bucket", `{"session_id":"session-1","gcs_uri":"gs:///videos/1/session-1/video.mp4","movements":[],"profile_id":1}`, http.StatusBadRequest, "invalid GCS URI"),
		Entry("too many movements", `{"session_id":"session-1","gcs_uri":"gs://test-bucket-name/videos/1/session-1/video.mp4","movements":`+repeatedJSONString("Burpee", 201)+`,"profile_id":1}`, http.StatusBadRequest, "too many movements"),
		Entry("empty movement name", `{"session_id":"session-1","gcs_uri":"gs://test-bucket-name/videos/1/session-1/video.mp4","movements":[""],"profile_id":1}`, http.StatusBadRequest, "movement name cannot be empty"),
		Entry("invalid injury", `{"session_id":"session-1","gcs_uri":"gs://test-bucket-name/videos/1/session-1/video.mp4","movements":[],"injuries":["Head"],"profile_id":1}`, http.StatusBadRequest, "invalid injuries"),
		Entry("too many injuries", `{"session_id":"session-1","gcs_uri":"gs://test-bucket-name/videos/1/session-1/video.mp4","movements":[],"injuries":`+repeatedJSONString("Left Knee", 100)+`,"profile_id":1}`, http.StatusBadRequest, "too many injuries"),
	)

	It("returns internal error when enqueue fails", func() {
		failRouter := newTestRouter(controllers.Config{
			QueueClient:          newBrokenQueueClient(),
			StorageClient:        nil,
			BucketName:           "test-bucket",
			NewVideoAnalysisTask: worker.NewVideoAnalysisTask,
		})

		req := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/upload-complete",
			`{"session_id":"session-1","gcs_uri":"gs://test-bucket-name/videos/1/session-1/video.mp4","movements":["Burpee"],"injuries":["Left Knee"],"workout_type":"wod","profile_id":1}`,
		)
		w := httptest.NewRecorder()
		failRouter.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusInternalServerError))
		Expect(decodeMapBody(w)["error"]).To(Equal("failed to enqueue task"))
	})

	It("accepts empty movements and normalizes the default workout type", func() {
		req := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/upload-complete",
			`{"session_id":"session-1","gcs_uri":"gs://test-bucket-name/videos/1/session-1/video.mp4","movements":[],"profile_id":1}`,
		)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusAccepted))

		body := decodeMapBody(w)
		Expect(body["message"]).To(Equal("Analysis started"))
		Expect(body["task_id"]).NotTo(BeEmpty())
		Expect(body["session_id"]).To(Equal("session-1"))

		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())

		var matched []asynq.TaskInfo
		for _, t := range pending {
			if t.Type != worker.TypeVideoAnalysis {
				continue
			}
			var p worker.VideoAnalysisPayload
			if json.Unmarshal(t.Payload, &p) == nil && p.SessionID == "session-1" {
				matched = append(matched, *t)
			}
		}
		Expect(matched).To(HaveLen(1))

		var payload worker.VideoAnalysisPayload
		Expect(json.Unmarshal(matched[0].Payload, &payload)).To(Succeed())
		Expect(payload.WorkoutType).To(Equal(worker.WorkoutTypeWOD))
		Expect(payload.Movements).To(BeEmpty())
	})

	It("updates movement hints for an existing matching session", func() {
		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID:     "session-hints",
			ProfileID:     profileID,
			MovementHints: db.JSONDocument(`["Old hint"]`),
		})

		body := fmt.Sprintf(
			`{"session_id":"session-hints","gcs_uri":"gs://test-bucket-name/videos/%d/session-hints/video.mp4","movements":["Pull-up","Sandbag Over Shoulder"],"profile_id":%d}`,
			profileID, profileID,
		)
		req := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/upload-complete", body)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusAccepted), w.Body.String())
		var session db.Session
		Expect(dbConn.Where("session_id = ?", "session-hints").First(&session).Error).NotTo(HaveOccurred())
		Expect(string(session.MovementHints)).To(MatchJSON(`["Pull-up","Sandbag Over Shoulder"]`))
	})

	It("clears uniqueness lock keys on FlushRedis so identical payloads can be re-enqueued", func() {
		reqBody := fmt.Sprintf(
			`{"session_id":"session-1","gcs_uri":"gs://test-bucket-name/videos/%d/session-1/video.mp4","movements":[],"profile_id":%d}`,
			profileID, profileID,
		)

		first := httptest.NewRecorder()
		router.ServeHTTP(first, newAuthorizedJSONRequest(http.MethodPost, "/api/v1/upload-complete", reqBody))
		Expect(first.Code).To(Equal(http.StatusAccepted))
		Expect(decodeMapBody(first)["message"]).To(Equal("Analysis started"))

		// Without flushing, the 1h asynq.Unique lock returns "Analysis already queued".
		dup := httptest.NewRecorder()
		router.ServeHTTP(dup, newAuthorizedJSONRequest(http.MethodPost, "/api/v1/upload-complete", reqBody))
		Expect(dup.Code).To(Equal(http.StatusAccepted))
		Expect(decodeMapBody(dup)["message"]).To(Equal("Analysis already queued"))

		// FlushRedis must wipe uniqueness lock keys while keeping "default" inspectable.
		testhelpers.FlushRedis()
		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeEmpty())

		second := httptest.NewRecorder()
		router.ServeHTTP(second, newAuthorizedJSONRequest(http.MethodPost, "/api/v1/upload-complete", reqBody))
		Expect(second.Code).To(Equal(http.StatusAccepted))
		secondBody := decodeMapBody(second)
		Expect(secondBody["message"]).To(Equal("Analysis started"))
		Expect(secondBody["task_id"]).NotTo(BeEmpty())
	})
})

var _ = Describe("POST /api/v1/upload", func() {
	var (
		queueClient *asynq.Client
		transport   *testhelpers.MockTransport
		router      *gin.Engine
		profileID   uint
	)

	BeforeEach(func() {
		profileID = resetControllerTestState()
		queueClient = testhelpers.NewQueueClient()
		DeferCleanup(queueClient.Close)

		transport = testhelpers.NewMockTransport()
		storageClient, err := testhelpers.NewStorageClientWithSigning("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		router = newTestRouter(controllers.Config{
			QueueClient:          queueClient,
			StorageClient:        storageClient,
			BucketName:           "test-bucket",
			NewVideoAnalysisTask: worker.NewVideoAnalysisTask,
		})
		testhelpers.CreateSession(dbConn, &db.Session{
			SessionID: "session-1",
			ProfileID: profileID,
		})
	})

	It("requires session_id", func() {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)
		Expect(writer.WriteField("session_id", "   ")).To(Succeed())
		Expect(writer.Close()).To(Succeed())

		req := httptest.NewRequest(http.MethodPost, "/api/v1/upload", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(decodeMapBody(w)["error"]).To(Equal("session_id is required"))
	})

	It("requires a file", func() {
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)
		Expect(writer.WriteField("session_id", "session-1")).To(Succeed())
		Expect(writer.Close()).To(Succeed())

		req := httptest.NewRequest(http.MethodPost, "/api/v1/upload", body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(decodeMapBody(w)["error"]).To(Equal("file is required"))
	})

	It("rejects a current session that has no resolvable profile", func() {
		body, contentType := multipartRequestBody("WOD-20260715-01J00000000000000000000000", "video.mp4", "dummy content")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/upload", body)
		req.Header.Set("Content-Type", contentType)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(decodeMapBody(w)["error"]).To(Equal("profile_id is required"))
		Expect(transport.Requests()).To(BeEmpty())
	})

	It("returns internal error when upload fails", func() {
		transport.New("https://storage.googleapis.com").
			Post(gcsUploadURL("test-bucket", "videos/0/session-1/video.mp4")).
			Reply(http.StatusInternalServerError).
			JSON(map[string]any{"error": map[string]any{"message": "boom"}})

		body, contentType := multipartRequestBody("session-1", "../../video.mp4", "dummy content")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/upload", body)
		req.Header.Set("Content-Type", contentType)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusInternalServerError))
		Expect(decodeMapBody(w)["error"]).To(Equal("failed to upload file"))
	})

	It("returns internal error when enqueue fails", func() {
		failRouter := newTestRouter(controllers.Config{
			QueueClient: newBrokenQueueClient(),
			StorageClient: func() controllers.ObjectStorage {
				t := testhelpers.NewMockTransport()
				t.New("https://storage.googleapis.com").
					Post(gcsUploadURL("test-bucket", "videos/0/session-1/video.mp4")).
					Reply(http.StatusOK).
					JSON(map[string]any{"name": "videos/0/session-1/video.mp4"})
				c, err := testhelpers.NewStorageClientWithSigning("test-bucket", t)
				Expect(err).NotTo(HaveOccurred())
				return c
			}(),
			BucketName:           "test-bucket",
			NewVideoAnalysisTask: worker.NewVideoAnalysisTask,
		})

		body, contentType := multipartRequestBody("session-1", "video.mp4", "dummy content")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/upload", body)
		req.Header.Set("Content-Type", contentType)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		failRouter.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusInternalServerError))
		Expect(decodeMapBody(w)["error"]).To(Equal("failed to enqueue task"))
	})

	It("uploads the file and sanitizes the object name", func() {
		transport.New("https://storage.googleapis.com").
			Post(gcsUploadURL("test-bucket", "videos/0/session-1/video.mp4")).
			Reply(http.StatusOK).
			JSON(map[string]any{"name": "videos/0/session-1/video.mp4"})

		body, contentType := multipartRequestBody("session-1", "..\\\\folder\\\\video.mp4", "dummy content")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/upload", body)
		req.Header.Set("Content-Type", contentType)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusAccepted))

		Expect(transport.Verify()).To(Succeed())
		reqs := transport.Requests()
		Expect(reqs).To(HaveLen(1))
		Expect(reqs[0].URL).To(ContainSubstring("session-1%2Fvideo.mp4"))

		bodyMap := decodeMapBody(w)
		Expect(bodyMap["message"]).To(Equal("File uploaded and analysis started"))
		Expect(bodyMap["task_id"]).NotTo(BeEmpty())
		Expect(bodyMap["file_url"]).To(Equal("gs://test-bucket/videos/0/session-1/video.mp4"))

		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(1))

		var payload worker.VideoAnalysisPayload
		Expect(json.Unmarshal(pending[0].Payload, &payload)).To(Succeed())
		Expect(payload.SessionID).To(Equal("session-1"))
		Expect(payload.FilePath).To(Equal("gs://test-bucket/videos/0/session-1/video.mp4"))
		Expect(payload.ProfileID).To(Equal(profileID))
	})

	It("rejects legacy upload when sessionID is invalid", func() {
		body, contentType := multipartRequestBody("../../session-1", "video.mp4", "dummy content")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/upload", body)
		req.Header.Set("Content-Type", contentType)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(decodeMapBody(w)["error"]).To(Equal("invalid session_id format"))
		Expect(transport.Requests()).To(BeEmpty())
	})

	It("resolves the profile from an old-format session ID", func() {
		sessionID := fmt.Sprintf("P%d-WOD-2026-07-15-18-21", profileID)
		objectName := "videos/0/" + sessionID + "/video.mp4"
		transport.New("https://storage.googleapis.com").
			Post(gcsUploadURL("test-bucket", objectName)).
			Reply(http.StatusOK).
			JSON(map[string]any{"name": objectName})

		body, contentType := multipartRequestBody(sessionID, "video.mp4", "dummy content")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/upload", body)
		req.Header.Set("Content-Type", contentType)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusAccepted))
		pending, err := inspector.ListPendingTasks("default")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(1))

		var payload worker.VideoAnalysisPayload
		Expect(json.Unmarshal(pending[0].Payload, &payload)).To(Succeed())
		Expect(payload.ProfileID).To(Equal(profileID))
	})
})

var _ = Describe("GET /api/v1/analysis/:session_id", func() {
	const sessionA = "session-sanitize-a"
	const sessionB = "session-sanitize-b"

	var (
		router       *gin.Engine
		analysisUser db.User
	)

	BeforeEach(func() {
		resetControllerTestState()
		router = newTestRouter(controllers.Config{})

		analysisUser = testhelpers.CreateUser(dbConn, &db.User{
			Username: "test-user",
		})
		profile := testhelpers.CreateProfile(dbConn, &db.Profile{
			UserID:       analysisUser.ID,
			FitnessLevel: "intermediate",
		})

		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:         sessionA,
			ProfileID:         profile.ID,
			Status:            "COMPLETED",
			Output:            "output-a",
			HighlightSegments: `[{"start_time":1.5,"end_time":4.5,"description":"Good rep"}]`,
		})
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:         sessionB,
			ProfileID:         profile.ID,
			Status:            "COMPLETED",
			Output:            "output-b",
			HighlightSegments: `[{"start":"0:10","end":"0:09","type":"best_form","movement":"Air Squat","reason":"reversed"}]`,
		})
	})

	It("returns repository results for the requested session", func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/analysis/"+sessionA, nil)
		authorizeRequest(req, &analysisUser)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))

		var results []db.AnalysisResult
		Expect(json.Unmarshal(w.Body.Bytes(), &results)).To(Succeed())
		Expect(results).To(HaveLen(1))
		Expect(results[0].SessionID).To(Equal(sessionA))
		Expect(results[0].Output).To(Equal("output-a"))
	})

	It("preserves result field types while normalizing legacy highlights", func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/analysis/"+sessionA, nil)
		authorizeRequest(req, &analysisUser)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))
		var results []map[string]any
		Expect(json.Unmarshal(w.Body.Bytes(), &results)).To(Succeed())
		Expect(results).To(HaveLen(1))

		result := results[0]
		Expect(result["id"]).To(BeAssignableToTypeOf(float64(0)))
		Expect(result["session_id"]).To(Equal(sessionA))
		Expect(result["profile_id"]).To(BeAssignableToTypeOf(float64(0)))
		Expect(result["status"]).To(Equal("COMPLETED"))
		Expect(result["output"]).To(Equal("output-a"))
		Expect(result["created_at"]).To(BeAssignableToTypeOf(""))
		Expect(result["updated_at"]).To(BeAssignableToTypeOf(""))

		highlightSegments, ok := result["highlight_segments"].(string)
		Expect(ok).To(BeTrue(), "highlight_segments must remain a JSON-encoded string")
		Expect(json.Valid([]byte(highlightSegments))).To(BeTrue())
		var normalized []worker.HighlightSegment
		Expect(json.Unmarshal([]byte(highlightSegments), &normalized)).To(Succeed())
		Expect(normalized).To(HaveLen(1))
		Expect(normalized[0].Version).To(Equal(2))
		Expect(normalized[0].Type).To(Equal("key_moment"))
		Expect(normalized[0].Observations).To(HaveLen(1))
		Expect(normalized[0].Observations[0].Type).To(Equal(worker.HighlightObservationTechnique))
		Expect(normalized[0].Observations[0].Reason).To(Equal("Good rep"))
	})

	It("returns only the requested session", func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/analysis/"+sessionB, nil)
		authorizeRequest(req, &analysisUser)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))
		var results []db.AnalysisResult
		Expect(json.Unmarshal(w.Body.Bytes(), &results)).To(Succeed())
		Expect(results).To(HaveLen(1))
		Expect(results[0].SessionID).To(Equal(sessionB))
		Expect(results[0].Output).To(Equal("output-b"))
		Expect(results[0].HighlightSegments).To(MatchJSON(`[]`))
	})
})

var _ = Describe("GET /api/v1/movements", func() {
	var router *gin.Engine

	BeforeEach(func() {
		resetControllerTestState()
		router = newTestRouter(controllers.Config{})
	})

	It("keeps the legacy top-level movement string-array shape", func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/movements", nil)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))
		var got []string
		Expect(json.Unmarshal(w.Body.Bytes(), &got)).To(Succeed())
		Expect(len(got)).To(BeNumerically(">", 0))
		Expect(got[0]).NotTo(BeEmpty())
	})
})

var _ = Describe("GET /api/v1/movement-groups", func() {
	var router *gin.Engine

	BeforeEach(func() {
		resetControllerTestState()
		router = newTestRouter(controllers.Config{})
	})

	It("keeps the legacy top-level movement-group array shape", func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/movement-groups", nil)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))
		var got []controllers.MovementGroup
		Expect(json.Unmarshal(w.Body.Bytes(), &got)).To(Succeed())
		Expect(len(got)).To(BeNumerically(">", 0))
		Expect(got[0].Category).To(Equal("Barbell"))
		Expect(got[0].Movements).NotTo(BeEmpty())
	})
})

var _ = Describe("GET /api/v1/injuries", func() {
	var router *gin.Engine

	BeforeEach(func() {
		resetControllerTestState()
		router = newTestRouter(controllers.Config{})
	})

	It("returns injuries", func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/injuries", nil)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))
		var got []string
		Expect(json.Unmarshal(w.Body.Bytes(), &got)).To(Succeed())
		Expect(len(got)).To(BeNumerically(">", 0))
		Expect(got[0]).NotTo(BeEmpty())
	})
})

var _ = Describe("GET /api/v1/subtitles/:session_id", func() {
	var (
		profileID uint
		router    *gin.Engine
	)

	BeforeEach(func() {
		profileID = resetControllerTestState()
		router = newTestRouter(controllers.Config{
			AnalysisResults: controllers.NewGormAnalysisResultRepository(dbConn),
		})
	})

	It("returns SRT with correct format for completed chunks sorted by start_secs", func() {
		start1, end1 := 10.0, 20.0
		start2, end2 := 0.0, 10.0
		Expect(dbConn.Create(&db.ChunkAnalysisResult{
			SessionID: "session-1",
			Status:    "COMPLETED",
			Output:    "Second chunk",
			ProfileID: profileID,
			StartSecs: &start1,
			EndSecs:   &end1,
		}).Error).NotTo(HaveOccurred())
		Expect(dbConn.Create(&db.ChunkAnalysisResult{
			ProfileID: profileID,
			SessionID: "session-1",
			Status:    "COMPLETED",
			Output:    "First chunk",
			StartSecs: &start2,
			EndSecs:   &end2,
		}).Error).NotTo(HaveOccurred())

		req := httptest.NewRequest(http.MethodGet, "/api/v1/subtitles/session-1", nil)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))
		Expect(w.Header().Get("Content-Type")).To(Equal("text/plain; charset=utf-8"))
		Expect(w.Header().Get("Content-Disposition")).To(ContainSubstring("session-1.srt"))

		body := w.Body.String()
		Expect(body).To(ContainSubstring("1\n00:00:00,000 --> 00:00:10,000\nFirst chunk\n"))
		Expect(body).To(ContainSubstring("2\n00:00:10,000 --> 00:00:20,000\nSecond chunk\n"))
	})

	It("returns empty body when no completed chunks exist", func() {
		start, end := 0.0, 10.0
		Expect(dbConn.Create(&db.ChunkAnalysisResult{
			SessionID: "session-1",
			Status:    "FAILED",
			Output:    "error",
			ProfileID: profileID,
			StartSecs: &start,
			EndSecs:   &end,
		}).Error).NotTo(HaveOccurred())

		req := httptest.NewRequest(http.MethodGet, "/api/v1/subtitles/session-1", nil)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))
		Expect(w.Body.String()).To(BeEmpty())
	})

	It("skips chunks without start/end timestamps", func() {
		start, end := 0.0, 10.0
		Expect(dbConn.Create(&db.ChunkAnalysisResult{
			SessionID: "session-1",
			Status:    "COMPLETED",
			Output:    "has timestamps",
			ProfileID: profileID,
			StartSecs: &start,
			EndSecs:   &end,
		}).Error).NotTo(HaveOccurred())
		Expect(dbConn.Create(&db.ChunkAnalysisResult{
			SessionID: "session-1",
			Status:    "COMPLETED",
			Output:    "no timestamps",
			ProfileID: profileID,
		}).Error).NotTo(HaveOccurred())

		req := httptest.NewRequest(http.MethodGet, "/api/v1/subtitles/session-1", nil)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))
		body := w.Body.String()
		Expect(body).To(ContainSubstring("has timestamps"))
		Expect(body).NotTo(ContainSubstring("no timestamps"))
	})
})

var _ = Describe("GET /api/v1/dev/sessions", Ordered, ContinueOnFailure, func() {
	var (
		transport *testhelpers.MockTransport
		router    *gin.Engine
	)

	BeforeAll(func() {
		ensureTestDB()
		transport = testhelpers.NewMockTransport()
		storageClient, err := testhelpers.NewStorageClientWithSigning("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
		router = newTestRouter(controllers.Config{
			StorageClient: storageClient,
			BucketName:    "test-bucket",
		})
	})

	BeforeEach(func() {
		resetControllerTestState()
		transport.Reset()
	})

	get := func(path string) *httptest.ResponseRecorder {
		GinkgoHelper()
		req := newAuthorizedJSONRequest(http.MethodGet, "/api/v1/dev/sessions"+path, "")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		Expect(transport.Verify()).To(Succeed())
		return w
	}

	It("lists existing sessions discovered from stored assets", func() {
		transport.New("https://storage.googleapis.com").
			Get(gcsListObjectsURL("test-bucket", "videos/")).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"kind": "storage#objects",
				"items": []map[string]any{
					{"name": "videos/WOD-2026-03-30-10-34_chunk_0001_front.mp4", "timeCreated": "2026-03-30T10:35:00Z"},
					{"name": "videos/WOD-2026-03-30-10-34_merged_20260330110000.mp4", "timeCreated": "2026-03-30T11:00:00Z"},
					{"name": "videos/session-1_video.mp4", "timeCreated": "2026-03-30T09:00:00Z"},
					{"name": "videos/session-1_hardsubbed_20260330100500.mp4", "timeCreated": "2026-03-30T10:05:00Z"},
					{"name": "videos/7/session-1/apple_ai_01.json", "timeCreated": "2026-09-21T12:00:00Z"},
					{"name": "videos/7/session-1/apple_ai_01_frame_1.jpg", "timeCreated": "2026-09-21T12:00:00Z"},
					{"name": "videos/7/session-1/sensor_telemetry_v1.ndjson", "timeCreated": "2026-09-21T12:00:00Z"},
					{"name": "videos/7/artifacts-only/apple_ai_02.json", "timeCreated": "2026-09-21T12:00:00Z"},
					{"name": "videos/WOD-2026-03-30-10-34_apple_ai_03.json", "timeCreated": "2026-09-21T12:00:00Z"},
				},
			})

		testhelpers.MockGCSListObjects(transport, "test-bucket", "tmp/", []string{
			"tmp/7/session-1/chunk_0002.MOV",
			"tmp/7/session-2/chunk_0001.mp4",
			"tmp/7/session-2/derived/chunks/abc/chunk_0001.mp4",
			"tmp/7/session-2/merged.mp4",
			"tmp/7/session-3/derived/analysis/abc/token.mp4",
		})
		transport.New("https://storage.googleapis.com").
			Get(gcsListObjectsURL("test-bucket", "highlights/")).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"kind": "storage#objects",
				"items": []map[string]any{
					{"name": "highlights/WOD-2026-03-30-10-34_hl_best_20260330112000.mp4", "timeCreated": "2026-03-30T11:20:00Z"},
					{"name": "highlights/WOD-2026-03-30-10-34_music_20260330112000.mp3", "timeCreated": "2026-03-30T11:20:01Z"},
				},
			})

		w := get("")
		Expect(w.Code).To(Equal(http.StatusOK))

		var response controllers.SessionCatalogResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &response)).To(Succeed())
		Expect(response.Sessions).To(HaveLen(3))

		Expect(response.Sessions[0].SessionID).To(Equal("WOD-2026-03-30-10-34"))
		Expect(response.Sessions[0].ChunkCount).To(Equal(1))
		Expect(response.Sessions[0].HasMerged).To(BeTrue())
		Expect(response.Sessions[0].HasHardsubbed).To(BeFalse())
		Expect(response.Sessions[0].HighlightCount).To(Equal(1))
		Expect(response.Sessions[0].LatestCreatedAt).To(Equal("2026-03-30T11:20:00Z"))

		Expect(response.Sessions[1].SessionID).To(Equal("session-1"))
		Expect(response.Sessions[1].ChunkCount).To(Equal(2))
		Expect(response.Sessions[1].HasMerged).To(BeFalse())
		Expect(response.Sessions[1].HasHardsubbed).To(BeTrue())
		Expect(response.Sessions[1].HighlightCount).To(Equal(0))
		Expect(response.Sessions[1].LatestCreatedAt).To(Equal("2026-03-30T10:05:00Z"))

		Expect(response.Sessions[2].SessionID).To(Equal("session-2"))
		Expect(response.Sessions[2].ChunkCount).To(Equal(1))
		Expect(response.Sessions[2].HasMerged).To(BeFalse())
	})

	It("returns internal error when storage listing fails", func() {
		transport.New("https://storage.googleapis.com").
			Get(gcsListObjectsURL("test-bucket", "videos/")).
			Reply(http.StatusInternalServerError).
			JSON(map[string]any{
				"error": map[string]any{"code": 500, "message": "Internal Server Error"},
			})

		w := get("")
		Expect(w.Code).To(Equal(http.StatusInternalServerError))
		Expect(decodeMapBody(w)["error"]).To(Equal("failed to list sessions"))
	})

	Context("with source chunks across upload layouts", func() {
		BeforeEach(func() {
			transport.New("https://storage.googleapis.com").
				Get(gcsListObjectsURL("test-bucket", "videos/")).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"items": []map[string]any{
						{"name": "videos/session-1_chunk_0002.mp4", "timeCreated": "2026-03-30T10:02:00Z"},
						{"name": "videos/7/session-1/chunk_0003.mp4", "timeCreated": "2026-03-30T10:03:00Z"},
						{"name": "videos/7/session-1/derived/merge/run/staged.mp4"},
						{"name": "videos/7/session-2/session-1_chunk_0000.mp4"},
					},
				})
			transport.New("https://storage.googleapis.com").
				Get(gcsListObjectsURL("test-bucket", "tmp/")).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"items": []map[string]any{
						{"name": "tmp/7/session-1/chunk_0001.MOV", "timeCreated": "2026-03-30T10:01:00Z"},
						{"name": "tmp/7/session-1/derived/chunks/abc/chunk_0000.mp4"},
						{"name": "tmp/7/session-2/chunk_0000.mp4"},
					},
				})
		})

		Describe("/:session_id/assets", func() {
			It("lists only this session's direct uploads in creation order", func() {
				w := get("/session-1/assets")
				Expect(w.Code).To(Equal(http.StatusOK), w.Body.String())
				var response controllers.SessionAssetsResponse
				Expect(json.Unmarshal(w.Body.Bytes(), &response)).To(Succeed())
				Expect(response.Assets).To(HaveLen(3))
				Expect(response.Assets[0].ObjectName).To(Equal("tmp/7/session-1/chunk_0001.MOV"))
				Expect(response.Assets[1].ObjectName).To(Equal("videos/session-1_chunk_0002.mp4"))
				Expect(response.Assets[2].ObjectName).To(Equal("videos/7/session-1/chunk_0003.mp4"))
			})
		})

		Describe("/:session_id/play-url", func() {
			It("signs the temporary source at the same chunk variant", func() {
				w := get("/session-1/play-url?kind=chunk&variant=0")
				Expect(w.Code).To(Equal(http.StatusOK), w.Body.String())
				var response controllers.PlayURLResponse
				Expect(json.Unmarshal(w.Body.Bytes(), &response)).To(Succeed())
				Expect(response.GCSURI).To(Equal("gs://test-bucket/tmp/7/session-1/chunk_0001.MOV"))
				Expect(response.SignedURL).To(ContainSubstring("/tmp/7/session-1/chunk_0001.MOV"))
			})
		})
	})
})

var _ = Describe("GET /api/v1/chunk-analysis/:session_id", func() {
	const sessionA = "session-sanitize-a"

	var (
		router    *gin.Engine
		profileID uint
	)

	BeforeEach(func() {
		profileID = resetControllerTestState()
		router = newTestRouter(controllers.Config{})

		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID: sessionA,
			ProfileID: profileID,
			Status:    "COMPLETED",
			Output:    "output-a",
		})

		start, end := 0.0, 10.0
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:       sessionA,
			ProfileID:       profileID,
			FilePath:        "gs://bucket/videos/1/session-sanitize-a/chunk_0001.mp4",
			ExerciseType:    "Pull-up",
			Status:          "COMPLETED",
			Output:          "chunk-a",
			ObservedSignals: `{"movement":"Pull-up"}`,
			StartSecs:       &start,
			EndSecs:         &end,
		})
	})

	It("returns only the requested session", func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/chunk-analysis/"+sessionA, nil)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))
		var results []db.ChunkAnalysisResult
		Expect(json.Unmarshal(w.Body.Bytes(), &results)).To(Succeed())
		Expect(results).To(HaveLen(1))
		Expect(results[0].SessionID).To(Equal(sessionA))
	})

	It("preserves the legacy chunk array, free-form movement, and created-at ordering", func() {
		olderCreatedAt := time.Now().UTC().Add(-time.Hour)
		Expect(dbConn.Model(&db.ChunkAnalysisResult{}).
			Where("session_id = ?", sessionA).
			UpdateColumn("created_at", olderCreatedAt).Error).NotTo(HaveOccurred())

		start, end := 10.0, 20.0
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:         sessionA,
			ProfileID:         profileID,
			FilePath:          "gs://bucket/videos/1/session-sanitize-a/chunk_0002.mp4",
			ExerciseType:      "Atlas Stone Complex",
			Status:            "COMPLETED",
			Output:            "Keep the legacy coaching output as text.",
			ObservedSignals:   `{"movement":"Atlas Stone Complex"}`,
			HeartRateBPM:      142,
			StartSecs:         &start,
			EndSecs:           &end,
			WorkoutConfidence: 0.91,
		})

		req := httptest.NewRequest(http.MethodGet, "/api/v1/chunk-analysis/"+sessionA, nil)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))
		var results []map[string]any
		Expect(json.Unmarshal(w.Body.Bytes(), &results)).To(Succeed())
		Expect(results).To(HaveLen(2))

		newer := results[0]
		older := results[1]
		Expect(newer["exercise_type"]).To(Equal("Atlas Stone Complex"))
		Expect(newer["status"]).To(Equal("COMPLETED"))
		Expect(newer["output"]).To(Equal("Keep the legacy coaching output as text."))
		Expect(newer["id"]).To(BeAssignableToTypeOf(float64(0)))
		Expect(newer["session_id"]).To(Equal(sessionA))
		Expect(newer["profile_id"]).To(BeAssignableToTypeOf(float64(0)))
		Expect(newer["file_path"]).To(BeAssignableToTypeOf(""))
		Expect(newer["heart_rate_bpm"]).To(BeAssignableToTypeOf(float64(0)))
		Expect(newer["start_secs"]).To(BeAssignableToTypeOf(float64(0)))
		Expect(newer["end_secs"]).To(BeAssignableToTypeOf(float64(0)))
		Expect(newer["workout_confidence"]).To(BeAssignableToTypeOf(float64(0)))

		newerTime, err := time.Parse(time.RFC3339Nano, newer["created_at"].(string))
		Expect(err).NotTo(HaveOccurred())
		olderTime, err := time.Parse(time.RFC3339Nano, older["created_at"].(string))
		Expect(err).NotTo(HaveOccurred())
		Expect(newerTime).To(BeTemporally(">", olderTime))
	})
})

var _ = Describe("GET /api/v1/highlight/:session_id", func() {
	const sessionA = "session-sanitize-a"

	var router *gin.Engine

	BeforeEach(func() {
		profileID := resetControllerTestState()
		router = newTestRouter(controllers.Config{})

		Expect(dbConn.Create(&db.AnalysisResult{
			SessionID: sessionA,
			ProfileID: profileID,
			Status:    "COMPLETED",
			Output:    "output-a",
		}).Error).NotTo(HaveOccurred())

		Expect(dbConn.Create(&db.HighlightResult{
			SessionID: sessionA,
			ProfileID: profileID,
			Status:    "COMPLETED",
			Title:     "highlight-a",
		}).Error).NotTo(HaveOccurred())
	})

	It("returns only the requested session", func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/highlight/"+sessionA, nil)
		authorizeRequest(req)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))
		var results []db.HighlightResult
		Expect(json.Unmarshal(w.Body.Bytes(), &results)).To(Succeed())
		Expect(results).To(HaveLen(1))
		Expect(results[0].SessionID).To(Equal(sessionA))
	})
})

var _ = Describe("POST /api/v1/sessions", func() {
	var (
		router  *gin.Engine
		profile db.Profile
		user    db.User
	)

	canonicalPattern := regexp.MustCompile(`^(WOD|WARMUP|ACCESSORY|COOLDOWN)-(\d{8})-([0-9A-HJKMNP-TV-Z]{26})$`)
	expectCanonicalSessionID := func(sessionID, expectedPrefix, beforeUTCDate, afterUTCDate string) {
		GinkgoHelper()

		matches := canonicalPattern.FindStringSubmatch(sessionID)
		Expect(matches).To(HaveLen(4), "expected canonical session ID, got %q", sessionID)
		Expect(matches[1]).To(Equal(expectedPrefix))
		Expect(matches[2]).To(BeElementOf(beforeUTCDate, afterUTCDate))

		parsed, err := ulid.ParseStrict(matches[3])
		Expect(err).NotTo(HaveOccurred(), "expected valid ULID in %q", sessionID)
		Expect(parsed.Time()).To(BeNumerically(">", 0))
	}

	BeforeEach(func() {
		resetControllerTestState()
		router = newTestRouter(controllers.Config{})
		profile = testhelpers.CreateProfile(dbConn, &db.Profile{})
		err := dbConn.Where("id = ?", profile.UserID).First(&user).Error
		Expect(err).To(BeNil())
	})

	It("creates a session", func() {
		beforeDate := time.Now().UTC().Format("20060102")
		req := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/sessions",
			fmt.Sprintf(`{"profile_id": %d, "movements": ["Pull-up", "Sandbag Over Shoulder"]}`, profile.ID),
			&user,
		)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		afterDate := time.Now().UTC().Format("20060102")

		Expect(w.Code).To(Equal(http.StatusOK))

		var newSession db.Session
		Expect(dbConn.Where("profile_id = ?", profile.ID).First(&newSession).Error).To(BeNil())
		Expect(newSession.SessionID).NotTo(BeEmpty())
		Expect(newSession.Status).To(Equal(db.SessionStatus("started")))
		Expect(newSession.WODEvaluationVersion).To(Equal(wodeval.Version))
		Expect(string(newSession.MovementHints)).To(MatchJSON(`["Pull-up", "Sandbag Over Shoulder"]`))
		expectCanonicalSessionID(newSession.SessionID, "WOD", beforeDate, afterDate)

		var response controllers.CreateSessionResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &response)).To(Succeed())
		Expect(response.SessionID).To(Equal(newSession.SessionID))
		Expect(response.Status).To(Equal("started"))
		Expect(response.WorkoutType).To(Equal("wod"))
	})

	It("returns an error if profile id does not exists", func() {
		req := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/sessions",
			fmt.Sprintf(`{"profile_id": %d}`, 999999),
			&user,
		)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusForbidden))
		Expect(w.Body.String()).To(ContainSubstring("not authorized for this profile"))

		var newSession db.Session
		Expect(dbConn.First(&newSession).Error).To(Equal(gorm.ErrRecordNotFound))
	})

	It("returns an error if profile does not belong to current user", func() {
		profile2 := testhelpers.CreateProfile(dbConn, &db.Profile{})
		user2 := db.User{}
		err := dbConn.Where("id = ?", profile2.UserID).First(&user2).Error
		Expect(err).To(BeNil())

		req := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/sessions",
			fmt.Sprintf(`{"profile_id": %d}`, profile.ID),
			&user2,
		)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusForbidden))
		Expect(w.Body.String()).To(ContainSubstring("not authorized for this profile"))

		var newSession db.Session
		Expect(dbConn.First(&newSession).Error).To(Equal(gorm.ErrRecordNotFound))
	})

	It("stores workout_type when provided", func() {
		beforeDate := time.Now().UTC().Format("20060102")
		req := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/sessions",
			fmt.Sprintf(`{"profile_id": %d, "workout_type": "warmup"}`, profile.ID),
			&user,
		)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		afterDate := time.Now().UTC().Format("20060102")

		Expect(w.Code).To(Equal(http.StatusOK))

		var response controllers.CreateSessionResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &response)).To(Succeed())
		Expect(response.WorkoutType).To(Equal("warmup"))
		Expect(response.Status).To(Equal("started"))
		expectCanonicalSessionID(response.SessionID, "WARMUP", beforeDate, afterDate)

		var newSession db.Session
		Expect(dbConn.Where("profile_id = ?", profile.ID).First(&newSession).Error).To(BeNil())
		Expect(newSession.WorkoutType).To(Equal("warmup"))
		Expect(newSession.WODEvaluationVersion).To(Equal(0))
	})

	It("defaults workout_type to wod when not provided", func() {
		req := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/sessions",
			fmt.Sprintf(`{"profile_id": %d}`, profile.ID),
			&user,
		)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))

		var response controllers.CreateSessionResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &response)).To(Succeed())
		Expect(response.WorkoutType).To(Equal("wod"))
		Expect(response.Status).To(Equal("started"))

		var newSession db.Session
		Expect(dbConn.Where("profile_id = ?", profile.ID).First(&newSession).Error).To(BeNil())
		Expect(newSession.WorkoutType).To(Equal("wod"))
		Expect(newSession.WODEvaluationVersion).To(Equal(wodeval.Version))
	})

	It("normalizes unknown workout_type to wod", func() {
		req := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/sessions",
			fmt.Sprintf(`{"profile_id": %d, "workout_type": "rehab"}`, profile.ID),
			&user,
		)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK))

		var response controllers.CreateSessionResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &response)).To(Succeed())
		Expect(response.WorkoutType).To(Equal("wod"))
		Expect(response.Status).To(Equal("started"))

		var newSession db.Session
		Expect(dbConn.Where("profile_id = ?", profile.ID).First(&newSession).Error).To(BeNil())
		Expect(newSession.WODEvaluationVersion).To(Equal(wodeval.Version))
	})

	It("creates a session with a client-supplied session_id and infers workout_type from its prefix", func() {
		const sid = "WARMUP-20260407-01ARZ3NDEKTSV4RRFFQ69G5FAV"
		body := fmt.Sprintf(`{"profile_id": %d, "session_id": %q, "idempotency_key": "http-client-1"}`, profile.ID, sid)
		req := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/sessions", body, &user)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		Expect(w.Code).To(Equal(http.StatusOK), w.Body.String())

		var response controllers.CreateSessionResponse
		Expect(json.Unmarshal(w.Body.Bytes(), &response)).To(Succeed())
		Expect(response.SessionID).To(Equal(sid))
		Expect(response.WorkoutType).To(Equal("warmup"))
		Expect(response.Status).To(Equal("started"))

		var stored db.Session
		Expect(dbConn.Where("session_id = ?", sid).First(&stored).Error).To(BeNil())
		Expect(stored.WODEvaluationVersion).To(Equal(0))
	})

	It("returns the existing session idempotently on retry with the same idempotency_key", func() {
		body := fmt.Sprintf(
			`{"profile_id": %d, "idempotency_key": "http-idem-1", "workout_type": "wod", "wod_description": "Fran"}`,
			profile.ID,
		)

		req1 := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/sessions", body, &user)
		w1 := httptest.NewRecorder()
		router.ServeHTTP(w1, req1)
		Expect(w1.Code).To(Equal(http.StatusOK), w1.Body.String())

		var resp1 controllers.CreateSessionResponse
		Expect(json.Unmarshal(w1.Body.Bytes(), &resp1)).To(Succeed())

		req2 := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/sessions", body, &user)
		w2 := httptest.NewRecorder()
		router.ServeHTTP(w2, req2)
		Expect(w2.Code).To(Equal(http.StatusOK), w2.Body.String())

		var resp2 controllers.CreateSessionResponse
		Expect(json.Unmarshal(w2.Body.Bytes(), &resp2)).To(Succeed())
		Expect(resp2.SessionID).To(Equal(resp1.SessionID))

		var count int64
		Expect(dbConn.Model(&db.Session{}).Where("profile_id = ?", profile.ID).Count(&count).Error).To(BeNil())
		Expect(count).To(Equal(int64(1)))
	})

	It("returns bad request for invalid client session_id or mismatched workout_type", func() {
		cases := []string{
			fmt.Sprintf(`{"profile_id": %d, "session_id": "P1-WOD-2026-04-07-10-00", "idempotency_key": "http-bad-1"}`, profile.ID),
			fmt.Sprintf(`{"profile_id": %d, "session_id": "WOD-20260230-01ARZ3NDEKTSV4RRFFQ69G5FAV", "idempotency_key": "http-bad-2"}`, profile.ID),
			fmt.Sprintf(`{"profile_id": %d, "session_id": "WARMUP-20260407-01ARZ3NDEKTSV4RRFFQ69G5FAV", "workout_type": "wod", "idempotency_key": "http-bad-3"}`, profile.ID),
		}

		for _, body := range cases {
			req := newAuthorizedJSONRequest(http.MethodPost, "/api/v1/sessions", body, &user)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			Expect(w.Code).To(Equal(http.StatusBadRequest), "body=%s resp=%s", body, w.Body.String())
			Expect(decodeMapBody(w)["error"]).NotTo(BeEmpty())
		}

		var count int64
		Expect(dbConn.Model(&db.Session{}).Count(&count).Error).To(BeNil())
		Expect(count).To(Equal(int64(0)))
	})

	It("returns conflict when client session_id belongs to another profile", func() {
		const sid = "WOD-20260407-01ARZ3NDEKTSV4RRFFQ69G5FAV"

		req1 := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/sessions",
			fmt.Sprintf(`{"profile_id": %d, "session_id": %q, "idempotency_key": "http-owner"}`, profile.ID, sid),
			&user,
		)
		w1 := httptest.NewRecorder()
		router.ServeHTTP(w1, req1)
		Expect(w1.Code).To(Equal(http.StatusOK), w1.Body.String())

		profile2 := testhelpers.CreateProfile(dbConn, &db.Profile{})
		var user2 db.User
		Expect(dbConn.Where("id = ?", profile2.UserID).First(&user2).Error).To(BeNil())

		req2 := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/sessions",
			fmt.Sprintf(`{"profile_id": %d, "session_id": %q, "idempotency_key": "http-other"}`, profile2.ID, sid),
			&user2,
		)
		w2 := httptest.NewRecorder()
		router.ServeHTTP(w2, req2)
		Expect(w2.Code).To(Equal(http.StatusConflict), w2.Body.String())
		Expect(decodeMapBody(w2)["error"]).NotTo(BeEmpty())

		var stored db.Session
		Expect(dbConn.Where("session_id = ?", sid).First(&stored).Error).To(BeNil())
		Expect(stored.ProfileID).To(Equal(profile.ID))
	})

	It("returns conflict when idempotency_key conflicts with an existing session on the same profile", func() {
		const (
			sid1 = "WOD-20260407-01ARZ3NDEKTSV4RRFFQ69G5FAV"
			sid2 = "WOD-20260407-01ARZ3NDEKTSV4RRFFQ69G5FAW"
		)

		req1 := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/sessions",
			fmt.Sprintf(`{"profile_id": %d, "session_id": %q, "idempotency_key": "http-conflict-key"}`, profile.ID, sid1),
			&user,
		)
		w1 := httptest.NewRecorder()
		router.ServeHTTP(w1, req1)
		Expect(w1.Code).To(Equal(http.StatusOK), w1.Body.String())

		req2 := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/sessions",
			fmt.Sprintf(`{"profile_id": %d, "session_id": %q, "idempotency_key": "http-conflict-key"}`, profile.ID, sid2),
			&user,
		)
		w2 := httptest.NewRecorder()
		router.ServeHTTP(w2, req2)
		Expect(w2.Code).To(Equal(http.StatusConflict), w2.Body.String())
		Expect(decodeMapBody(w2)["error"]).NotTo(BeEmpty())

		req3 := newAuthorizedJSONRequest(
			http.MethodPost,
			"/api/v1/sessions",
			fmt.Sprintf(`{"profile_id": %d, "session_id": %q, "idempotency_key": "http-conflict-key-2"}`, profile.ID, sid1),
			&user,
		)
		w3 := httptest.NewRecorder()
		router.ServeHTTP(w3, req3)
		Expect(w3.Code).To(Equal(http.StatusConflict), w3.Body.String())
		Expect(decodeMapBody(w3)["error"]).NotTo(BeEmpty())

		var count int64
		Expect(dbConn.Model(&db.Session{}).Where("profile_id = ?", profile.ID).Count(&count).Error).To(BeNil())
		Expect(count).To(Equal(int64(1)))
	})
})

func repeatedJSONString(value string, count int) string {
	parts := make([]string, count)
	encoded, err := json.Marshal(value)
	Expect(err).NotTo(HaveOccurred())
	for i := range parts {
		parts[i] = string(encoded)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func multipartRequestBody(sessionID string, filename string, content string) (*bytes.Buffer, string) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	Expect(writer.WriteField("session_id", sessionID)).To(Succeed())

	part, err := writer.CreateFormFile("file", filename)
	Expect(err).NotTo(HaveOccurred())
	_, err = io.Copy(part, strings.NewReader(content))
	Expect(err).NotTo(HaveOccurred())

	Expect(writer.Close()).To(Succeed())
	return body, writer.FormDataContentType()
}
