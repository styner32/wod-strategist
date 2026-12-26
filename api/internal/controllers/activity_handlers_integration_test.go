package controllers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/controllers"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/worker"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"
	"gorm.io/gorm"
)

type fakeResumeQueueClient struct {
	Tasks []*asynq.Task
}

func (f *fakeResumeQueueClient) Enqueue(task *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
	f.Tasks = append(f.Tasks, task)
	return &asynq.TaskInfo{ID: "redis-fallback"}, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func newTestCloudTasksService(handler http.HandlerFunc) *cloudtasks.Service {
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler(rec, r)
			return rec.Result(), nil
		}),
	}
	svc, err := cloudtasks.NewService(context.Background(), option.WithHTTPClient(httpClient))
	Expect(err).NotTo(HaveOccurred())
	return svc
}

var _ = Describe("GET /api/v1/sessions/:session_id/activity-summary", func() {
	var router *gin.Engine
	var profile db.Profile
	var user db.User
	var session db.Session
	BeforeEach(func() {
		ensureTestDB()
		testhelpers.CleanupDB(dbConn)
		router = newTestRouterWithAuthService(controllers.Config{})
		profile = testhelpers.CreateProfile(dbConn, &db.Profile{})
		Expect(dbConn.First(&user, profile.UserID).Error).To(Succeed())
		session = testhelpers.CreateSession(dbConn, &db.Session{SessionID: "WOD-20260916-01JACTIVITYAPITEST0000000", ProfileID: profile.ID})
	})
	It("returns additive observed counts and separates incomplete coverage from zero", func() {
		start, end := 0.0, 10.0
		observations := db.NullableJSONDocument(`{"duration_secs":10,"version":1,"target_state":"identified","activity_state":"exercise","events":[{"movement":"Air Squat","unit":"reps","start_secs":1,"end_secs":3,"complete":true,"evidence":"complete cycle"}],"unassessed":[{"start_secs":8,"end_secs":10,"reason":"occlusion"}]}`)
		row := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{SessionID: session.SessionID, ProfileID: profile.ID, FilePath: "gs://bucket/chunk.mp4", Status: "COMPLETED", StartSecs: &start, EndSecs: &end, MovementObservations: observations, ObservedSignals: `{"rep_count":100}`})
		duplicate := row
		duplicate.ID = 0
		testhelpers.CreateChunkAnalysisResult(dbConn, &duplicate)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, newAuthorizedJSONRequest(http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/activity-summary?profile_id=%d", session.SessionID, profile.ID), "", &user))
		Expect(response.Code).To(Equal(http.StatusOK))
		var summary activity.Summary
		Expect(json.Unmarshal(response.Body.Bytes(), &summary)).To(Succeed())
		Expect(summary.Available).To(BeTrue())
		Expect(summary.Movements[0].Count).To(Equal(1))
		Expect(summary.Unassessed).To(HaveLen(1))
	})
	It("does not expose a session belonging to another profile before any analysis exists", func() {
		other := testhelpers.CreateProfile(dbConn, &db.Profile{UserID: user.ID})
		response := httptest.NewRecorder()
		router.ServeHTTP(response, newAuthorizedJSONRequest(http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/activity-summary?profile_id=%d", session.SessionID, other.ID), "", &user))
		Expect(response.Code).To(Equal(http.StatusForbidden))
	})
	It("rejects another user and requires an explicit owned profile", func() {
		other := testhelpers.CreateProfile(dbConn, &db.Profile{})
		var otherUser db.User
		Expect(dbConn.First(&otherUser, other.UserID).Error).To(Succeed())
		response := httptest.NewRecorder()
		router.ServeHTTP(response, newAuthorizedJSONRequest(http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/activity-summary?profile_id=%d", session.SessionID, profile.ID), "", &otherUser))
		Expect(response.Code).To(Equal(http.StatusForbidden))
		response = httptest.NewRecorder()
		router.ServeHTTP(response, newAuthorizedJSONRequest(http.MethodGet, "/api/v1/sessions/"+session.SessionID+"/activity-summary", "", &user))
		Expect(response.Code).To(Equal(http.StatusBadRequest))
	})
	It("leaves old recordings unevaluated even when legacy estimates exist", func() {
		start, end := 0.0, 10.0
		testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{SessionID: session.SessionID, ProfileID: profile.ID, Status: "COMPLETED", StartSecs: &start, EndSecs: &end, ObservedSignals: `{"movement":"Air Squat","rep_count":20}`})
		response := httptest.NewRecorder()
		router.ServeHTTP(response, newAuthorizedJSONRequest(http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/activity-summary?profile_id=%d", session.SessionID, profile.ID), "", &user))
		var summary activity.Summary
		Expect(json.Unmarshal(response.Body.Bytes(), &summary)).To(Succeed())
		Expect(summary.Available).To(BeFalse())
		Expect(summary.ReviewState).To(Equal("unavailable"))
		Expect(summary.Movements).To(BeEmpty())
	})
	It("computes dynamic can_resume and resume_reason across failed, stale queued, active/stalled running, archived, and exhausted partial states", func() {
		start, end := 0.0, 10.0
		obs := db.NullableJSONDocument(`{"duration_secs":10,"version":1,"target_state":"identified","activity_state":"exercise","events":[{"movement":"Air Squat","unit":"reps","start_secs":1,"end_secs":3,"complete":true,"evidence":"rep"}],"unassessed":[]}`)
		row := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:            session.SessionID,
			ProfileID:            profile.ID,
			FilePath:             "gs://bucket/chunk.mp4",
			Status:               "COMPLETED",
			StartSecs:            &start,
			EndSecs:              &end,
			MovementObservations: obs,
		})
		srcVer := activity.SourceVersion([]db.ChunkAnalysisResult{row})

		getSummary := func() activity.Summary {
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, newAuthorizedJSONRequest(http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/activity-summary?profile_id=%d", session.SessionID, profile.ID), "", &user))
			Expect(resp.Code).To(Equal(http.StatusOK))
			var out activity.Summary
			Expect(json.Unmarshal(resp.Body.Bytes(), &out)).To(Succeed())
			return out
		}
		updateState := func(state string, ledger activity.ReviewWindowLedger) {
			sum := activity.Build([]db.ChunkAnalysisResult{row}, &activity.Summary{
				SourceVersion:   srcVer,
				MediaGeneration: "7",
				ReviewVersion:   activity.Version,
				ReviewState:     state,
			})
			rawSum, err := json.Marshal(sum)
			Expect(err).NotTo(HaveOccurred())
			rawLed, err := json.Marshal(ledger)
			Expect(err).NotTo(HaveOccurred())
			Expect(dbConn.Model(&session).Updates(map[string]any{
				"activity_summary":         db.NullableJSONDocument(rawSum),
				"activity_review_attempts": db.NullableJSONDocument(rawLed),
			}).Error).To(Succeed())
		}

		// 1. Definitive enqueue failure -> can_resume: true, reason: enqueue_failed
		now := time.Now().UTC()
		updateState("failed", activity.ReviewWindowLedger{
			SourceVersion:   srcVer,
			MediaGeneration: 7,
			ReviewVersion:   activity.Version,
			RunSeq:          1,
			EnqueueStatus:   activity.ReviewEnqueueFailed,
			QueuedAt:        &now,
		})
		s1 := getSummary()
		Expect(s1.CanResume).To(BeTrue())
		Expect(s1.ResumeReason).To(Equal(activity.ResumeReasonEnqueueFailed))

		// 2. Stale queued (e.g. OIDC 403 / dropped task) -> queue_timeout
		staleQueuedAt := now.Add(-activity.ReviewQueuedStaleAfter - time.Second)
		updateState("queued", activity.ReviewWindowLedger{
			SourceVersion:   srcVer,
			MediaGeneration: 7,
			ReviewVersion:   activity.Version,
			RunSeq:          1,
			EnqueueStatus:   activity.ReviewEnqueueDispatched,
			QueuedAt:        &staleQueuedAt,
		})
		s2 := getSummary()
		Expect(s2.CanResume).To(BeTrue())
		Expect(s2.ResumeReason).To(Equal(activity.ResumeReasonQueueTimeout))

		// 3. Running with active lease -> can_resume: false
		leaseExp := now.Add(2 * time.Minute)
		startedOld := now.Add(-10 * time.Minute)
		updateState("running", activity.ReviewWindowLedger{
			SourceVersion:   srcVer,
			MediaGeneration: 7,
			ReviewVersion:   activity.Version,
			Planned:         true,
			RunSeq:          1,
			EnqueueStatus:   activity.ReviewEnqueueDispatched,
			StartedAt:       &startedOld,
			Windows:         []activity.ReviewWindowSlot{{Key: "w1", State: "pending", LeaseToken: "tok", LeaseExpiresAt: &leaseExp}},
		})
		Expect(getSummary().CanResume).To(BeFalse())

		// 4. Running stalled -> execution_stalled
		updateState("running", activity.ReviewWindowLedger{
			SourceVersion:   srcVer,
			MediaGeneration: 7,
			ReviewVersion:   activity.Version,
			Planned:         true,
			RunSeq:          1,
			EnqueueStatus:   activity.ReviewEnqueueDispatched,
			StartedAt:       &startedOld,
			Windows:         []activity.ReviewWindowSlot{{Key: "w1", State: "pending"}},
		})
		s4 := getSummary()
		Expect(s4.CanResume).To(BeTrue())
		Expect(s4.ResumeReason).To(Equal(activity.ResumeReasonExecutionStalled))

		// 5. Exhausted partial -> can_resume: false
		updateState("partial", activity.ReviewWindowLedger{
			SourceVersion:   srcVer,
			MediaGeneration: 7,
			ReviewVersion:   activity.Version,
			Planned:         true,
			RunSeq:          1,
			Windows:         []activity.ReviewWindowSlot{{Key: "w1", State: "pending", ReservedAttempts: activity.ReviewMaxWindowAttempts}},
		})
		Expect(getSummary().CanResume).To(BeFalse())

		// 6. Archived session blocks resume even when review_state is failed
		updateState("failed", activity.ReviewWindowLedger{
			SourceVersion:   srcVer,
			MediaGeneration: 7,
			ReviewVersion:   activity.Version,
			RunSeq:          1,
			EnqueueStatus:   activity.ReviewEnqueueFailed,
		})
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:  session.SessionID,
			ProfileID:  profile.ID,
			Status:     "COMPLETED",
			ArchivedAt: &now,
		})
		Expect(getSummary().CanResume).To(BeFalse())
	})
})

var _ = Describe("POST /api/v1/sessions/:session_id/activity-review/resume", func() {
	var (
		profile          db.Profile
		user             db.User
		session          db.Session
		srcVer           string
		redisQueue       *fakeResumeQueueClient
		storageTransport *testhelpers.MockTransport
	)

	const (
		testQueuePath = "projects/my-proj/locations/asia-northeast3/queues/activity-review"
		testTargetURL = "https://worker-http.run.app/tasks"
	)

	makeResumeRouter := func(ctService *cloudtasks.Service) *gin.Engine {
		redisQueue = &fakeResumeQueueClient{}
		routing := worker.NewRoutingQueueClient(redisQueue, ctService, worker.CloudTasksConfig{
			EnabledTypes:   []string{worker.TypeActivityReview},
			QueuePaths:     map[string]string{worker.TypeActivityReview: testQueuePath},
			TargetURL:      testTargetURL,
			ServiceAccount: "run-sa@my-proj.iam.gserviceaccount.com",
		})
		storageTransport = testhelpers.NewMockTransport()
		storageClient, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
		Expect(err).NotTo(HaveOccurred())
		return newTestRouterWithAuthService(controllers.Config{
			QueueClient:   routing,
			StorageClient: storageClient,
		})
	}

	BeforeEach(func() {
		ensureTestDB()
		testhelpers.CleanupDB(dbConn)
		testhelpers.FlushRedis()
		profile = testhelpers.CreateProfile(dbConn, &db.Profile{})
		Expect(dbConn.First(&user, profile.UserID).Error).To(Succeed())
		session = testhelpers.CreateSession(dbConn, &db.Session{SessionID: "WOD-20261202-01JRESUMETEST000000000", ProfileID: profile.ID})

		start, end := 0.0, 10.0
		obs := db.NullableJSONDocument(`{"duration_secs":10,"version":1,"target_state":"identified","activity_state":"exercise","events":[{"movement":"Air Squat","unit":"reps","start_secs":1,"end_secs":3,"complete":true,"evidence":"rep"}],"unassessed":[]}`)
		row := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
			SessionID:            session.SessionID,
			ProfileID:            profile.ID,
			FilePath:             "gs://bucket/chunk.mp4",
			Status:               "COMPLETED",
			StartSecs:            &start,
			EndSecs:              &end,
			MovementObservations: obs,
		})
		srcVer = activity.SourceVersion([]db.ChunkAnalysisResult{row})

		now := time.Now().UTC()
		sum := activity.Build([]db.ChunkAnalysisResult{row}, &activity.Summary{
			SourceVersion:   srcVer,
			MediaGeneration: "17",
			ReviewVersion:   activity.Version,
			ReviewState:     "failed",
		})
		ledger := activity.ReviewWindowLedger{
			SourceVersion:   srcVer,
			MediaGeneration: 17,
			ReviewVersion:   activity.Version,
			RunSeq:          1,
			EnqueueStatus:   activity.ReviewEnqueueFailed,
			QueuedAt:        &now,
		}
		rawSum, err := json.Marshal(sum)
		Expect(err).NotTo(HaveOccurred())
		rawLed, err := json.Marshal(ledger)
		Expect(err).NotTo(HaveOccurred())
		Expect(dbConn.Model(&session).Updates(map[string]any{
			"activity_summary":         db.NullableJSONDocument(rawSum),
			"activity_review_attempts": db.NullableJSONDocument(rawLed),
		}).Error).To(Succeed())
	})

	Context("when a Cloud Tasks delivery appears stalled", func() {
		saveStaleReview := func(state string, runSeq, pollSeq int) activity.ReviewWindowLedger {
			stale := time.Now().UTC().Add(-10 * time.Minute)
			ledger := activity.ReviewWindowLedger{
				SourceVersion: srcVer, MediaGeneration: 17, ReviewVersion: activity.Version,
				RunSeq: runSeq, QueuedAt: &stale, EnqueueStatus: activity.ReviewEnqueueDispatched,
			}
			if state == "running" {
				ledger.StartedAt = &stale
				ledger.Planned = true
			}
			if pollSeq > 0 {
				ledger.BatchPollSeq = pollSeq
				ledger.NextPollAt = &stale
				ledger.PollEnqueueStatus = activity.ReviewEnqueueDispatched
				ledger.BatchJobs = []activity.ReviewBatchJob{{JobName: "batches/review"}}
			}
			raw, err := json.Marshal(ledger)
			Expect(err).NotTo(HaveOccurred())
			sum, err := json.Marshal(activity.Summary{
				SourceVersion: srcVer, MediaGeneration: "17", ReviewVersion: activity.Version, ReviewState: state,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(dbConn.Model(&session).Updates(map[string]any{
				"activity_summary": db.NullableJSONDocument(sum), "activity_review_attempts": db.NullableJSONDocument(raw),
			}).Error).To(Succeed())
			return ledger
		}

		request := func(router *gin.Engine, method, endpoint string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			path := fmt.Sprintf("/api/v1/sessions/%s/%s?profile_id=%d", session.SessionID, endpoint, profile.ID)
			router.ServeHTTP(rec, newAuthorizedJSONRequest(method, path, "", &user))
			return rec
		}

		DescribeTable("checks the delivery before advertising or reserving a manual resume",
			func(state string, pollSeq, lookupStatus, wantPost int) {
				saveStaleReview(state, 1, pollSeq)
				taskID := worker.ActivityReviewTaskID(profile.ID, session.SessionID, srcVer, 17, 1)
				if pollSeq > 0 {
					taskID = worker.ActivityReviewPollTaskID(profile.ID, session.SessionID, srcVer, 17, 1, pollSeq)
				}
				taskPath := "/v2/" + testQueuePath + "/tasks/" + strings.ReplaceAll(taskID, ":", "_") + "_"
				var lookups, creates int
				router := makeResumeRouter(newTestCloudTasksService(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, taskPath):
						lookups++
						w.WriteHeader(lookupStatus)
					case r.Method == http.MethodPost:
						creates++
					default:
						w.WriteHeader(http.StatusNotFound)
					}
					_, _ = w.Write([]byte(`{}`))
				}))

				get := request(router, http.MethodGet, "activity-summary")
				Expect(get.Code).To(Equal(http.StatusOK), get.Body.String())
				var summary activity.Summary
				Expect(json.Unmarshal(get.Body.Bytes(), &summary)).To(Succeed())
				Expect(summary.CanResume).To(Equal(wantPost == http.StatusOK))
				post := request(router, http.MethodPost, "activity-review/resume")
				Expect(post.Code).To(Equal(wantPost), post.Body.String())
				Expect(lookups).To(Equal(2))
				wantCreates := 0
				if wantPost == http.StatusOK {
					wantCreates = 1
				}
				Expect(creates).To(Equal(wantCreates))
				Expect(dbConn.First(&session, session.ID).Error).To(Succeed())
				ledger, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
				Expect(ok).To(BeTrue())
				Expect(ledger.RunSeq).To(Equal(1 + wantCreates))
				Expect(redisQueue.Tasks).To(BeEmpty())
			},
			Entry("an initial task waiting behind another review", "queued", 0, http.StatusOK, http.StatusConflict),
			Entry("an initial task still executing", "running", 0, http.StatusOK, http.StatusConflict),
			Entry("a delayed batch poll waiting in the queue", "running", 3, http.StatusOK, http.StatusConflict),
			Entry("a deleted initial task", "queued", 0, http.StatusNotFound, http.StatusOK),
			Entry("a deleted batch poll", "running", 3, http.StatusNotFound, http.StatusOK),
			Entry("an inaccessible queue", "queued", 0, http.StatusForbidden, http.StatusServiceUnavailable),
		)

		It("preserves a newer poll reserved while the previous poll is being looked up", func() {
			ledger := saveStaleReview("running", 1, 3)
			advanced := false
			router := makeResumeRouter(newTestCloudTasksService(func(w http.ResponseWriter, r *http.Request) {
				Expect(r.Method).To(Equal(http.MethodGet))
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL.Path, "_r1_4_") {
					_, _ = w.Write([]byte(`{}`))
					return
				}
				if strings.Contains(r.URL.Path, "_r1_3_") && !advanced {
					advanced = true
					ledger.BatchPollSeq++
					raw, err := json.Marshal(ledger)
					Expect(err).NotTo(HaveOccurred())
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					Expect(db.WithSessionAutomaticWork(ctx, dbConn, profile.ID, session.SessionID, func(tx *gorm.DB) error {
						return tx.Model(&session).Update("activity_review_attempts", db.NullableJSONDocument(raw)).Error
					})).To(Succeed())
				}
				w.WriteHeader(http.StatusNotFound)
			}))

			post := request(router, http.MethodPost, "activity-review/resume")
			Expect(post.Code).To(Equal(http.StatusConflict), post.Body.String())
			Expect(advanced).To(BeTrue())
			Expect(dbConn.First(&session, session.ID).Error).To(Succeed())
			current, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
			Expect(ok).To(BeTrue())
			Expect(current.RunSeq).To(Equal(1))
			Expect(current.BatchPollSeq).To(Equal(4))
		})

		DescribeTable("resumes without a lookup when the current Cloud Task cannot be identified", func(runSeq int, removeLedger bool) {
			saveStaleReview("queued", runSeq, 0)
			if removeLedger {
				Expect(dbConn.Model(&session).Update("activity_review_attempts", nil).Error).To(Succeed())
			}
			router := makeResumeRouter(newTestCloudTasksService(func(w http.ResponseWriter, r *http.Request) {
				Expect(r.Method).To(Equal(http.MethodPost))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			post := request(router, http.MethodPost, "activity-review/resume")
			Expect(post.Code).To(Equal(http.StatusOK), post.Body.String())
		}, Entry("an unsequenced legacy review", 0, false), Entry("a missing ledger", 1, true))

		It("checks outstanding reviews after new dispatches switch back to Redis", func() {
			saveStaleReview("queued", 1, 0)
			service := newTestCloudTasksService(func(w http.ResponseWriter, r *http.Request) {
				Expect(r.Method).To(Equal(http.MethodGet))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			})
			routing := worker.NewRoutingQueueClient(nil, service, worker.CloudTasksConfig{
				QueuePaths: map[string]string{worker.TypeActivityReview: testQueuePath},
			})
			router := newTestRouterWithAuthService(controllers.Config{QueueClient: routing})
			post := request(router, http.MethodPost, "activity-review/resume")
			Expect(post.Code).To(Equal(http.StatusConflict), post.Body.String())
		})

		It("keeps manual resume available for stale Redis reviews", func() {
			saveStaleReview("queued", 1, 0)
			queue := testhelpers.NewQueueClient()
			defer queue.Close()
			router := newTestRouterWithAuthService(controllers.Config{QueueClient: queue})
			post := request(router, http.MethodPost, "activity-review/resume")
			Expect(post.Code).To(Equal(http.StatusOK), post.Body.String())
			inspector := testhelpers.NewQueueInspector()
			defer inspector.Close()
			task, err := inspector.GetTaskInfo("default", worker.ActivityReviewTaskID(profile.ID, session.SessionID, srcVer, 17, 2))
			Expect(err).NotTo(HaveOccurred())
			Expect(task.State).To(Equal(asynq.TaskStatePending))
		})
	})

	It("enforces ownership, archive fence, and 409 non-resumable conflicts", func() {
		ctService := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			rw.WriteHeader(http.StatusInternalServerError)
		})
		router := makeResumeRouter(ctService)

		// Wrong user -> 403
		otherProfile := testhelpers.CreateProfile(dbConn, &db.Profile{})
		var otherUser db.User
		Expect(dbConn.First(&otherUser, otherProfile.UserID).Error).To(Succeed())
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, newAuthorizedJSONRequest(http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/activity-review/resume?profile_id=%d", session.SessionID, profile.ID), "", &otherUser))
		Expect(resp.Code).To(Equal(http.StatusForbidden))

		// Wrong profile owned by same user -> 403
		secondProfile := testhelpers.CreateProfile(dbConn, &db.Profile{UserID: user.ID})
		resp = httptest.NewRecorder()
		router.ServeHTTP(resp, newAuthorizedJSONRequest(http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/activity-review/resume?profile_id=%d", session.SessionID, secondProfile.ID), "", &user))
		Expect(resp.Code).To(Equal(http.StatusForbidden))

		// Completed session -> 409
		Expect(dbConn.Model(&session).Update("activity_summary", db.NullableJSONDocument(fmt.Sprintf(`{"available":true,"source_version":%q,"media_generation":"17","review_version":1,"review_state":"completed"}`, srcVer))).Error).To(Succeed())
		resp = httptest.NewRecorder()
		router.ServeHTTP(resp, newAuthorizedJSONRequest(http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/activity-review/resume?profile_id=%d", session.SessionID, profile.ID), "", &user))
		Expect(resp.Code).To(Equal(http.StatusConflict))

		// Archived session -> 409
		Expect(dbConn.Model(&session).Update("activity_summary", db.NullableJSONDocument(fmt.Sprintf(`{"available":true,"source_version":%q,"media_generation":"17","review_version":1,"review_state":"failed"}`, srcVer))).Error).To(Succeed())
		now := time.Now().UTC()
		testhelpers.CreateAnalysisResult(dbConn, &db.AnalysisResult{
			SessionID:  session.SessionID,
			ProfileID:  profile.ID,
			Status:     "COMPLETED",
			ArchivedAt: &now,
		})
		resp = httptest.NewRecorder()
		router.ServeHTTP(resp, newAuthorizedJSONRequest(http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/activity-review/resume?profile_id=%d", session.SessionID, profile.ID), "", &user))
		Expect(resp.Code).To(Equal(http.StatusConflict))
		Expect(redisQueue.Tasks).To(BeEmpty())
	})

	It("rejects a provisional review with no dispatch history even if the merged video exists", func() {
		router := makeResumeRouter(nil)
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID)
		storageTransport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/test-bucket/o/" + object).
			Reply(200).JSON(map[string]any{"name": object, "generation": "42"})
		Expect(dbConn.Model(&session).Updates(map[string]any{
			"activity_summary": nil, "activity_review_attempts": nil,
		}).Error).To(Succeed())

		get := httptest.NewRecorder()
		router.ServeHTTP(get, newAuthorizedJSONRequest(http.MethodGet, fmt.Sprintf("/api/v1/sessions/%s/activity-summary?profile_id=%d", session.SessionID, profile.ID), "", &user))
		Expect(get.Code).To(Equal(http.StatusOK))
		var summary activity.Summary
		Expect(json.Unmarshal(get.Body.Bytes(), &summary)).To(Succeed())
		Expect(summary.ReviewState).To(Equal("provisional"))
		Expect(summary.CanResume).To(BeFalse())

		post := httptest.NewRecorder()
		router.ServeHTTP(post, newAuthorizedJSONRequest(http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/activity-review/resume?profile_id=%d", session.SessionID, profile.ID), "", &user))
		Expect(post.Code).To(Equal(http.StatusConflict))
		var conflict struct {
			Summary activity.Summary `json:"activity_summary"`
		}
		Expect(json.Unmarshal(post.Body.Bytes(), &conflict)).To(Succeed())
		Expect(conflict.Summary).To(Equal(summary))
		Expect(storageTransport.Requests()).To(BeEmpty())
		Expect(dbConn.First(&session, session.ID).Error).To(Succeed())
		Expect(session.ActivityReviewAttempts).To(BeEmpty())
	})

	It("resolves a missing legacy generation only for an eligible failed review", func() {
		router := makeResumeRouter(newTestCloudTasksService(func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			_, _ = rw.Write([]byte(`{}`))
		}))
		object := fmt.Sprintf("videos/%d/%s/merged.mp4", profile.ID, session.SessionID)
		storageTransport.New(testhelpers.GCSBaseURL).Get("/storage/v1/b/test-bucket/o/" + object).
			Reply(200).JSON(map[string]any{"name": object, "generation": "42"})
		Expect(dbConn.Model(&session).Updates(map[string]any{
			"activity_summary":         db.NullableJSONDocument(fmt.Sprintf(`{"source_version":%q,"review_version":%d,"review_state":"failed"}`, srcVer, activity.Version)),
			"activity_review_attempts": nil,
		}).Error).To(Succeed())
		post := httptest.NewRecorder()
		router.ServeHTTP(post, newAuthorizedJSONRequest(http.MethodPost, fmt.Sprintf("/api/v1/sessions/%s/activity-review/resume?profile_id=%d", session.SessionID, profile.ID), "", &user))
		Expect(post.Code).To(Equal(http.StatusOK), post.Body.String())
		var summary activity.Summary
		Expect(json.Unmarshal(post.Body.Bytes(), &summary)).To(Succeed())
		Expect(summary.ReviewState).To(Equal("queued"))
		Expect(summary.MediaGeneration).To(Equal("42"))
		Expect(storageTransport.Verify()).To(Succeed())
	})

	It("serializes concurrent resume clicks so only one RunSeq and one Cloud Task are issued with zero Redis fallback", func() {
		// A freshly arrived chunk changed the source after the cached summary
		// was written. Only the current ledger identifies the resumable review.
		Expect(dbConn.Model(&session).Update("activity_summary", db.NullableJSONDocument(
			`{"source_version":"previous-source","media_generation":"999","review_version":1,"review_state":"failed"}`,
		)).Error).To(Succeed())
		var createCalls atomic.Int32
		firstStarted := make(chan struct{})
		releaseCreate := make(chan struct{})
		ctService := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			if createCalls.Add(1) == 1 {
				close(firstStarted)
				<-releaseCreate
			}
			rw.Header().Set("Content-Type", "application/json")
			_, _ = rw.Write([]byte(`{"name":"projects/my-proj/locations/asia-northeast3/queues/activity-review/tasks/resumed-1"}`))
		})
		router := makeResumeRouter(ctService)

		var (
			wg        sync.WaitGroup
			codes     = make([]int, 2)
			responses = make([]string, 2)
		)
		reqPath := fmt.Sprintf("/api/v1/sessions/%s/activity-review/resume?profile_id=%d", session.SessionID, profile.ID)

		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, newAuthorizedJSONRequest(http.MethodPost, reqPath, "", &user))
			codes[0] = rec.Code
			responses[0] = rec.Body.String()
		}()

		Eventually(firstStarted, 3*time.Second).Should(BeClosed())

		// Second tab click arrives after TX #1 committed RunSeq=2 and queued state:
		// must fail with 409 without blocking on releaseCreate and without issuing RunSeq=3!
		recSecond := httptest.NewRecorder()
		router.ServeHTTP(recSecond, newAuthorizedJSONRequest(http.MethodPost, reqPath, "", &user))
		codes[1] = recSecond.Code
		responses[1] = recSecond.Body.String()
		Expect(codes[1]).To(Equal(http.StatusConflict))

		close(releaseCreate)
		wg.Wait()

		Expect(codes[0]).To(Equal(http.StatusOK), responses[0])
		Expect(createCalls.Load()).To(Equal(int32(1)))
		Expect(redisQueue.Tasks).To(BeEmpty())

		var sum activity.Summary
		Expect(json.Unmarshal([]byte(responses[0]), &sum)).To(Succeed())
		Expect(sum.ReviewState).To(Equal("queued"))
		Expect(sum.SourceVersion).To(Equal(srcVer))
		Expect(sum.MediaGeneration).To(Equal("17"))
		Expect(sum.CanResume).To(BeFalse())

		Expect(dbConn.First(&session, session.ID).Error).To(Succeed())
		ledger, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
		Expect(ok).To(BeTrue())
		Expect(ledger.RunSeq).To(Equal(2))
		Expect(ledger.EnqueueStatus).To(Equal(activity.ReviewEnqueueDispatched))
	})

	It("returns 502 and persists resumable failed state on definitive Cloud Tasks 403 rejection", func() {
		ctService := newTestCloudTasksService(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusForbidden)
			_, _ = rw.Write([]byte(`{"error":{"code":403,"message":"forbidden"}}`))
		})
		router := makeResumeRouter(ctService)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, newAuthorizedJSONRequest(
			http.MethodPost,
			fmt.Sprintf("/api/v1/sessions/%s/activity-review/resume", session.SessionID),
			fmt.Sprintf(`{"profile_id":%d}`, profile.ID),
			&user,
		))
		Expect(rec.Code).To(Equal(http.StatusBadGateway))
		Expect(redisQueue.Tasks).To(BeEmpty())

		var payload struct {
			Error           string           `json:"error"`
			ActivitySummary activity.Summary `json:"activity_summary"`
		}
		Expect(json.Unmarshal(rec.Body.Bytes(), &payload)).To(Succeed())
		Expect(payload.ActivitySummary.ReviewState).To(Equal("failed"))
		Expect(payload.ActivitySummary.CanResume).To(BeTrue())
		Expect(payload.ActivitySummary.ResumeReason).To(Equal(activity.ResumeReasonEnqueueFailed))

		Expect(dbConn.First(&session, session.ID).Error).To(Succeed())
		ledger, ok := activity.ParseReviewLedger(session.ActivityReviewAttempts)
		Expect(ok).To(BeTrue())
		Expect(ledger.RunSeq).To(Equal(2))
		Expect(ledger.EnqueueStatus).To(Equal(activity.ReviewEnqueueFailed))
	})
})
