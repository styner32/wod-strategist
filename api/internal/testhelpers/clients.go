package testhelpers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"strings"
	"time"

	g "github.com/onsi/gomega"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/option"

	"github.com/wod-strategist/api/internal/storage"
)

// NewStorageClient returns a real storage.Client wired through the given
// http.RoundTripper. Pass a *MockTransport to intercept and verify GCS requests
// without making actual network calls.
//
//	transport := testhelpers.NewMockTransport()
//	// register expectations…
//	client, err := testhelpers.NewStorageClient("my-bucket", transport)
func NewStorageClient(bucketName string, transport http.RoundTripper) (*storage.Client, error) {
	return storage.NewClient(
		context.Background(),
		bucketName,
		option.WithHTTPClient(&http.Client{Transport: transport}),
		option.WithoutAuthentication(),
	)
}

// NewStorageClientWithSigning returns a real storage.Client with test signing
// credentials injected, allowing GenerateSignedURL to work without real GCP auth.
// Use this in controller tests that exercise the upload-url endpoint.
func NewStorageClientWithSigning(bucketName string, transport http.RoundTripper) (*storage.Client, error) {
	client, err := NewStorageClient(bucketName, transport)
	if err != nil {
		return nil, err
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate test RSA key: %w", err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	client.SetSigningCredentials("test@test.iam.gserviceaccount.com", pemKey)
	return client, nil
}

// NewCloudTasksService runs the Google client against the supplied transport.
func NewCloudTasksService(transport http.RoundTripper) *cloudtasks.Service {
	service, err := cloudtasks.NewService(context.Background(),
		option.WithHTTPClient(&http.Client{Transport: transport}), option.WithoutAuthentication())
	g.Expect(err).NotTo(g.HaveOccurred())
	return service
}

// NewTaskTransport accepts task creation and reports no pending deliveries.
// Explicit expectations on the transport override these defaults.
func NewTaskTransport() *MockTransport {
	t := NewMockTransport()
	t.taskDefaults = true
	return t
}

type TaskRequest struct {
	Type           string
	Payload        json.RawMessage
	Name           string
	ScheduleTime   time.Time
	MaxRetry       int   `json:"max_retry"`
	TimeoutSeconds int64 `json:"timeout_seconds"`
}

// CloudTaskRequests decodes only CreateTask requests, preserving dispatch order.
func CloudTaskRequests(transport *MockTransport) []TaskRequest {
	var tasks []TaskRequest
	for _, request := range transport.Requests() {
		if request.Method != http.MethodPost || !strings.HasPrefix(request.URL, "https://cloudtasks.googleapis.com/") {
			continue
		}
		var create cloudtasks.CreateTaskRequest
		g.Expect(json.Unmarshal(request.Body, &create)).To(g.Succeed())
		g.Expect(create.Task).NotTo(g.BeNil())
		g.Expect(create.Task.HttpRequest).NotTo(g.BeNil())
		raw, err := base64.StdEncoding.DecodeString(create.Task.HttpRequest.Body)
		g.Expect(err).NotTo(g.HaveOccurred())
		var task TaskRequest
		g.Expect(json.Unmarshal(raw, &task)).To(g.Succeed())
		task.Name = create.Task.Name
		if create.Task.ScheduleTime != "" {
			task.ScheduleTime, err = time.Parse(time.RFC3339Nano, create.Task.ScheduleTime)
			g.Expect(err).NotTo(g.HaveOccurred())
		}
		tasks = append(tasks, task)
	}
	return tasks
}
