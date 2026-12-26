package worker

// worker_test_helpers_test.go — shared test infrastructure for the worker package.
//
// Migration status:
//   - GeminiClient:  uses real gemini.Client + testhelpers.MockTransport ✓
//   - QueueClient:   uses the Cloud Tasks SDK with a mock HTTP transport
//   - StorageClient: uses real storage.Client + testhelpers.MockTransport ✓
//     Use testhelpers.MockGCSDownload/MockGCSListObjects/MockGCSUpload to
//     register GCS HTTP expectations. Use testhelpers.NewStorageClient to
//     create the real client backed by MockTransport.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/config"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
)

const (
	testGeminiBaseURL = "https://generativelanguage.googleapis.com"
	testGeminiAPIKey  = "test-api-key"
)

// ---------------------------------------------------------------------------
// Gemini test helpers
// ---------------------------------------------------------------------------

// newTestGeminiClient builds a real gemini.Client wired to transport with
// fast polling and no-op sleep. Pass customize callbacks to override fields
// such as Model, ThinkingLevel, IncludeThoughts, APIKey, or BaseURL.
func newTestGeminiClient(transport http.RoundTripper, customize ...func(*gemini.Options)) *gemini.Client {
	opts := gemini.Options{
		APIKey:       testGeminiAPIKey,
		BaseURL:      testGeminiBaseURL,
		HTTPClient:   &http.Client{Transport: transport},
		PollInterval: time.Millisecond,
		Sleep:        func(time.Duration) {},
	}
	for _, fn := range customize {
		if fn != nil {
			fn(&opts)
		}
	}
	client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), opts)
	Expect(err).NotTo(HaveOccurred())
	return client
}

// mockGeminiFileUpload registers the 3-step resumable upload + ACTIVE status
// expectations on testGeminiBaseURL for fileName (e.g. "files/mock-file") and
// returns the resulting file URI.
func mockGeminiFileUpload(transport *testhelpers.MockTransport, fileName, videoDuration string) string {
	cleanName := strings.TrimPrefix(fileName, "/")
	sessionSuffix := strings.TrimPrefix(cleanName, "files/")
	uploadSessionPath := "/upload-session"
	if sessionSuffix != "" {
		uploadSessionPath = "/upload-session/" + sessionSuffix
	}
	fileURI := testGeminiBaseURL + "/" + cleanName

	transport.New(testGeminiBaseURL).
		Post("/upload/v1beta/files").
		Reply(http.StatusOK).
		Header("X-Goog-Upload-Url", testGeminiBaseURL+uploadSessionPath).
		JSON(map[string]any{})

	transport.New(testGeminiBaseURL).
		Post(uploadSessionPath).
		Reply(http.StatusOK).
		Header("X-Goog-Upload-Status", "final").
		JSON(map[string]any{
			"file": map[string]any{
				"name": cleanName,
				"uri":  fileURI,
			},
		})

	statusResp := map[string]any{
		"name":  cleanName,
		"state": "ACTIVE",
	}
	if videoDuration != "" {
		statusResp["videoMetadata"] = map[string]string{
			"videoDuration": videoDuration,
		}
	}
	transport.New(testGeminiBaseURL).
		Get("/v1beta/" + cleanName).
		Reply(http.StatusOK).
		JSON(statusResp)

	return fileURI
}

// mockGeminiFileDelete registers DELETE /v1beta/<fileName> -> 200 {} on testGeminiBaseURL.
func mockGeminiFileDelete(transport *testhelpers.MockTransport, fileName string) *testhelpers.Expectation {
	cleanName := strings.TrimPrefix(fileName, "/")
	return transport.New(testGeminiBaseURL).
		Delete("/v1beta/" + cleanName).
		Reply(http.StatusOK).
		JSON(map[string]any{})
}

// mockGeminiGenerateContent registers POST /v1beta/models/<model>:generateContent -> 200
// with a single text candidate part on testGeminiBaseURL and returns the *testhelpers.Expectation
// so callers can chain MatchBodyContains / MatchHeader if needed.
func mockGeminiGenerateContent(transport *testhelpers.MockTransport, model, text string) *testhelpers.Expectation {
	return transport.New(testGeminiBaseURL).
		Post("/v1beta/models/" + model + ":generateContent").
		Reply(http.StatusOK).
		JSON(map[string]any{
			"candidates": []map[string]any{{
				"content": map[string]any{
					"parts": []map[string]any{{"text": text}},
				},
			}},
		})
}

// ---------------------------------------------------------------------------
// Task payload helpers
// ---------------------------------------------------------------------------

func makeVideoAnalysisTask(p VideoAnalysisPayload) *Task {
	data, _ := json.Marshal(p)
	return NewTask(TypeVideoAnalysis, data)
}

func ptr[T any](v T) *T { return &v }

// ---------------------------------------------------------------------------
// FFmpeg utilities (gated tests)
// ---------------------------------------------------------------------------

// hasFfmpeg returns true if ffmpeg is available in PATH.
func hasFfmpeg() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// createTinyMP4 uses ffmpeg to create a minimal 1-second silent black mp4.
// Skips the test if ffmpeg is unavailable or creation fails.
func createTinyMP4(t interface {
	Helper()
	Skip(args ...interface{})
	TempDir() string
}) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "tiny.mp4")
	cmd := exec.Command("ffmpeg",
		"-f", "lavfi", "-i", "color=c=black:size=64x64:rate=30",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo",
		"-t", "1",
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "51",
		"-c:a", "aac", "-b:a", "32k",
		"-y", out,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Skip("ffmpeg could not create test mp4:", string(output))
	}
	return out
}

func newTestTaskClient(transport *testhelpers.MockTransport) *CloudTasksClient {
	cfg := CloudTasksConfig{QueuePaths: make(map[string]string), TargetURL: "https://worker.test/tasks"}
	names := strings.NewReplacer(":", "-", "_", "-")
	for _, q := range config.CloudTaskQueues() {
		cfg.EnabledTypes = append(cfg.EnabledTypes, q.TaskType)
		cfg.QueuePaths[q.TaskType] = "projects/test/locations/test/queues/" + names.Replace(q.TaskType)
	}
	return NewCloudTasksClient(testhelpers.NewCloudTasksService(transport), cfg)
}

// Completing a WOD may also publish a summary. Locate a delivery by its reservation.
func capturedTaskDelivery(transport *testhelpers.MockTransport, queuePath, id, deadline string) []byte {
	GinkgoHelper()
	name := queuePath + "/tasks/" + sanitizeCloudTaskID(id)
	for _, request := range transport.Requests() {
		if request.Method != http.MethodPost || !strings.HasPrefix(request.URL, "https://cloudtasks.googleapis.com/") {
			continue
		}
		var create cloudtasks.CreateTaskRequest
		Expect(json.Unmarshal(request.Body, &create)).To(Succeed())
		Expect(create.Task).NotTo(BeNil())
		if create.Task.Name != name {
			continue
		}
		Expect(create.Task.DispatchDeadline).To(Equal(deadline))
		Expect(create.Task.HttpRequest).NotTo(BeNil())
		body, err := base64.StdEncoding.DecodeString(create.Task.HttpRequest.Body)
		Expect(err).NotTo(HaveOccurred())
		return body
	}
	Fail("missing Cloud Tasks delivery " + name)
	return nil
}

// Exercise the analysis logic directly for inputs that predate recording runs.
func (w *Worker) HandleVideoAnalysisTask(ctx context.Context, t *Task) error {
	var p VideoAnalysisPayload
	if t == nil || json.Unmarshal(t.Payload, &p) != nil || t.Type != TypeVideoAnalysis {
		return ErrSkipRetry
	}
	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, p.ProfileID, false, nil)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).handleVideoAnalysisTask(workCtx, p, nil))
}

func (w *Worker) HandleChunkAnalysisWithSessionTask(ctx context.Context, t *Task) error {
	var p VideoAnalysisWithSessionPayload
	if t == nil || json.Unmarshal(t.Payload, &p) != nil {
		return ErrSkipRetry
	}
	workCtx, done, err := w.withSessionWorkContext(ctx, p.SessionID, p.ProfileID, false, nil)
	if err != nil {
		return sessionWorkResult(workCtx, err)
	}
	defer done()
	return sessionWorkResult(workCtx, w.scopedSessionWorker(workCtx).processChunkAnalysis(workCtx, p, time.Time{}))
}
