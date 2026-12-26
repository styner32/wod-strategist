package worker

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/wod-strategist/api/internal/config"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/googleapi"
)

const (
	defaultCloudTasksTimeout        = 20 * time.Minute
	defaultCloudTasksEnqueueTimeout = 10 * time.Second
	minCloudTasksDeadline           = 15 * time.Second
	maxCloudTasksDeadline           = 30 * time.Minute
	maxCloudTasksIDLength           = 500
	cloudTasksIDHashHexLen          = 12
)

// ErrCloudTasksConfigIncomplete is returned when a Cloud Tasks-enabled task cannot be dispatched
// because Cloud Tasks service/queue/target configuration is incomplete.
var ErrCloudTasksConfigIncomplete = errors.New("cloud tasks configuration incomplete")

var (
	ErrTaskDisabled   = errors.New("task is disabled")
	ErrTaskIDConflict = errors.New("task ID already exists")
	// ErrSkipRetry acknowledges a permanently invalid or obsolete delivery.
	ErrSkipRetry = errors.New("skip retry")
)

// Task holds the payload and delivery controls for one Cloud Tasks request.
type Task struct {
	Type      string
	Payload   []byte
	ID        string
	ProcessAt time.Time
	Timeout   time.Duration
	MaxRetry  int
}

func NewTask(kind string, payload []byte) *Task {
	return &Task{Type: kind, Payload: payload}
}

type TaskInfo struct {
	ID            string
	NextProcessAt time.Time
}

// CloudTasksTaskEnvelope is the JSON payload wrapped inside a Cloud Tasks HTTP POST body.
type CloudTasksTaskEnvelope struct {
	Type           string          `json:"type"`
	Payload        json.RawMessage `json:"payload"`
	MaxRetry       int             `json:"max_retry"`
	TimeoutSeconds int64           `json:"timeout_seconds"`
}

// CloudTasksConfig configures dispatch and delivery lookups.
type CloudTasksConfig struct {
	EnabledTypes   []string
	QueuePaths     map[string]string
	TargetURL      string
	ServiceAccount string
	Logger         *zap.Logger
	EnqueueTimeout time.Duration
}

// CloudTasksClient publishes tasks and looks up previously reserved deliveries.
type CloudTasksClient struct {
	tasksService   *cloudtasks.Service
	enabledTypes   map[string]bool
	queuePaths     map[string]string
	serviceAccount string
	enqueueTimeout time.Duration
	logger         *zap.Logger

	mu        sync.RWMutex
	targetURL string
}

// NewCloudTasksRouter configures the shared API and worker client.
func NewCloudTasksRouter(ctx context.Context, cfg config.Common, log *zap.Logger) *CloudTasksClient {
	service, err := cloudtasks.NewService(ctx)
	if err != nil {
		log.Error("Failed to create Cloud Tasks client; Cloud Tasks-enabled tasks will fail explicitly", zap.Error(err))
	}
	fields := []zap.Field{
		zap.Strings("enabled_types", cfg.CloudTasksEnabledTypes),
		zap.Bool("has_target_url", cfg.CloudTasksTargetURL != ""),
	}
	for _, queue := range config.CloudTaskQueues() {
		key := strings.ToLower(strings.TrimPrefix(queue.EnvName, "CLOUD_TASKS_"))
		fields = append(fields, zap.String(key, cfg.CloudTasksQueuePaths[queue.TaskType]))
	}
	log.Info("Cloud Tasks routing configured", fields...)
	return NewCloudTasksClient(service, CloudTasksConfig{
		EnabledTypes:   cfg.CloudTasksEnabledTypes,
		QueuePaths:     cfg.CloudTasksQueuePaths,
		TargetURL:      cfg.CloudTasksTargetURL,
		ServiceAccount: cfg.CloudTasksServiceAccount,
		Logger:         log,
	})
}

func NewCloudTasksClient(tasksService *cloudtasks.Service, cfg CloudTasksConfig) *CloudTasksClient {
	enabled := make(map[string]bool, len(cfg.EnabledTypes))
	for _, t := range cfg.EnabledTypes {
		normalized := strings.ToLower(strings.TrimSpace(t))
		if normalized != "" && normalized != "none" {
			enabled[normalized] = true
		}
	}

	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	enqueueTimeout := cfg.EnqueueTimeout
	if enqueueTimeout <= 0 {
		enqueueTimeout = defaultCloudTasksEnqueueTimeout
	}

	queuePaths := make(map[string]string, len(cfg.QueuePaths))
	for taskType, path := range cfg.QueuePaths {
		queuePaths[taskType] = strings.TrimSpace(path)
	}

	return &CloudTasksClient{
		tasksService:   tasksService,
		enabledTypes:   enabled,
		queuePaths:     queuePaths,
		targetURL:      strings.TrimSpace(cfg.TargetURL),
		serviceAccount: strings.TrimSpace(cfg.ServiceAccount),
		enqueueTimeout: enqueueTimeout,
		logger:         logger,
	}
}

// Enabled controls new reservations. Already reserved work can still be reconciled.
func (r *CloudTasksClient) Enabled(taskType string) bool {
	return r != nil && r.enabledTypes[taskType]
}

// HasCloudTasksQueue reports whether this task type has a queue to drain after rollback.
func (r *CloudTasksClient) HasCloudTasksQueue(taskType string) bool {
	return r != nil && r.queuePaths[taskType] != ""
}

// Historical rows use this code to offer an explicit manual restart.
const RedisQueueDisabledCode = "REDIS_QUEUE_DISABLED"

// CloudTaskExists checks the named delivery, including after its producer flag is disabled.
// taskID is the original task ID passed to Enqueue, before Cloud Tasks sanitization.
func (r *CloudTasksClient) CloudTaskExists(ctx context.Context, taskType, taskID string) (bool, error) {
	if !r.HasCloudTasksQueue(taskType) || r.tasksService == nil {
		return false, ErrCloudTasksConfigIncomplete
	}
	id := sanitizeCloudTaskID(taskID)
	if id == "" {
		return false, errors.New("cloud tasks lookup requires a task ID")
	}
	ctx, cancel := context.WithTimeout(ctx, r.enqueueTimeout)
	defer cancel()

	name := r.queuePaths[taskType] + "/tasks/" + id
	_, err := r.tasksService.Projects.Locations.Queues.Tasks.Get(name).Fields("name").Context(ctx).Do()
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

// A delayed delivery check cannot confirm a task with invalid credentials,
// missing queue configuration, or a malformed request. Leave transient errors
// (including rate limits) for the next recovery sweep.
func isPermanentCloudTaskLookupError(err error) bool {
	if errors.Is(err, ErrCloudTasksConfigIncomplete) {
		return true
	}
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.Code {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return true
	}
	return false
}

// SetTargetURLIfEmpty populates TargetURL when unset (used in WORKER_MODE=http to learn
// the service URL from incoming requests without introducing a Terraform self-reference cycle).
func (r *CloudTasksClient) SetTargetURLIfEmpty(targetURL string) {
	trimmed := strings.TrimSpace(targetURL)
	if trimmed == "" {
		return
	}
	r.mu.Lock()
	if r.targetURL == "" {
		r.targetURL = trimmed
	}
	r.mu.Unlock()
}

func (r *CloudTasksClient) getTargetURL() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.targetURL
}

// Enqueue accepts new work only for enabled task types.
func (r *CloudTasksClient) Enqueue(ctx context.Context, task *Task) (*TaskInfo, error) {
	if r == nil || task == nil {
		return nil, ErrCloudTasksConfigIncomplete
	}
	if !r.Enabled(task.Type) {
		return nil, ErrTaskDisabled
	}
	return r.enqueueReserved(ctx, task)
}

// Follow-up deliveries use the queue recorded when the work was reserved,
// including when a flag has since disabled new requests.
func (r *CloudTasksClient) enqueueReserved(ctx context.Context, task *Task) (*TaskInfo, error) {
	if r == nil || task == nil {
		return nil, ErrCloudTasksConfigIncomplete
	}
	targetURL := r.getTargetURL()
	queuePath := r.queuePaths[task.Type]
	if r.tasksService == nil || queuePath == "" || targetURL == "" {
		r.logger.Error("Cloud Tasks config incomplete; refusing enqueue",
			zap.String("task_type", task.Type),
			zap.Bool("has_service", r.tasksService != nil),
			zap.Bool("has_queue", queuePath != ""),
			zap.Bool("has_target_url", targetURL != ""))
		return nil, ErrCloudTasksConfigIncomplete
	}

	rawPayload := task.Payload
	if len(rawPayload) == 0 {
		rawPayload = []byte("null")
	}
	if !json.Valid(rawPayload) {
		r.logger.Error("Cloud Tasks payload is not valid JSON",
			zap.String("task_type", task.Type))
		return nil, errors.New("cloud tasks payload is not valid JSON")
	}

	timeoutSeconds := int64(task.Timeout / time.Second)
	if timeoutSeconds <= 0 {
		timeoutSeconds = int64(defaultCloudTasksTimeout / time.Second)
	}

	envelope := CloudTasksTaskEnvelope{
		Type:           task.Type,
		Payload:        json.RawMessage(rawPayload),
		MaxRetry:       task.MaxRetry,
		TimeoutSeconds: timeoutSeconds,
	}
	envBytes, err := json.Marshal(envelope)
	if err != nil {
		r.logger.Error("Failed to marshal Cloud Tasks envelope",
			zap.String("task_type", task.Type),
			zap.Error(err))
		return nil, fmt.Errorf("marshal cloud tasks envelope: %w", err)
	}

	dispatchDeadline := clampCloudTasksDeadline(task.Timeout)
	httpReq := &cloudtasks.HttpRequest{
		HttpMethod: http.MethodPost,
		Url:        targetURL,
		Headers: map[string]string{
			"Content-Type": "application/json",
		},
		Body: base64.StdEncoding.EncodeToString(envBytes),
	}
	if r.serviceAccount != "" {
		httpReq.OidcToken = &cloudtasks.OidcToken{
			ServiceAccountEmail: r.serviceAccount,
			Audience:            originFromURL(targetURL),
		}
	}

	ctTask := &cloudtasks.Task{
		HttpRequest:      httpReq,
		DispatchDeadline: fmt.Sprintf("%ds", int64(dispatchDeadline/time.Second)),
	}
	if !task.ProcessAt.IsZero() {
		ctTask.ScheduleTime = task.ProcessAt.UTC().Format(time.RFC3339Nano)
	}

	var sanitizedID string
	if task.ID != "" {
		sanitizedID = sanitizeCloudTaskID(task.ID)
		ctTask.Name = queuePath + "/tasks/" + sanitizedID
	}

	ctx, cancel := context.WithTimeout(ctx, r.enqueueTimeout)
	defer cancel()

	created, err := r.tasksService.Projects.Locations.Queues.Tasks.Create(
		queuePath,
		&cloudtasks.CreateTaskRequest{Task: ctTask},
	).Context(ctx).Do()
	if err != nil {
		if isCloudTasksConflict(err) {
			return nil, fmt.Errorf("%w: %v", ErrTaskIDConflict, err)
		}
		r.logger.Error("Cloud Tasks enqueue failed",
			zap.String("task_type", task.Type),
			zap.String("task_id", sanitizedID),
			zap.Error(err))
		return nil, err
	}

	taskInfoID := sanitizedID
	nextProcessAt := task.ProcessAt
	if created != nil && created.ScheduleTime != "" {
		if scheduled, err := time.Parse(time.RFC3339Nano, created.ScheduleTime); err == nil {
			nextProcessAt = scheduled.UTC()
		}
	}
	if created != nil && created.Name != "" {
		if idx := strings.LastIndex(created.Name, "/"); idx >= 0 && idx+1 < len(created.Name) {
			taskInfoID = created.Name[idx+1:]
		}
	}

	return &TaskInfo{ID: taskInfoID, NextProcessAt: nextProcessAt}, nil
}

// Leave the reservation for the recovery sweep when CreateTask might have succeeded.
func cloudDispatchAcceptedOrUncertain(err error) bool {
	return err == nil || errors.Is(err, ErrTaskIDConflict) || errors.Is(err, context.Canceled) || IsUncertainEnqueueError(err)
}

// IsUncertainEnqueueError reports whether err represents a transport/gateway ambiguity
// where Cloud Tasks may have accepted the CreateTask request before the response arrived.
func IsUncertainEnqueueError(err error) bool {
	if err == nil || errors.Is(err, ErrTaskIDConflict) || errors.Is(err, ErrCloudTasksConfigIncomplete) {
		return false
	}
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		return apiErr.Code == http.StatusRequestTimeout || apiErr.Code == http.StatusGatewayTimeout
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "deadline exceeded") ||
		strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "unexpected eof")
}

func clampCloudTasksDeadline(d time.Duration) time.Duration {
	if d <= 0 {
		d = defaultCloudTasksTimeout
	}
	if d < minCloudTasksDeadline {
		return minCloudTasksDeadline
	}
	if d > maxCloudTasksDeadline {
		return maxCloudTasksDeadline
	}
	return d
}

// sanitizeCloudTaskID maps arbitrary task IDs onto
// Cloud Tasks' allowed [A-Za-z0-9_-]{1,500} alphabet with a SHA-256 suffix so
// distinct inputs such as "a:b" and "a_b" never collide.
func sanitizeCloudTaskID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	suffix := hex.EncodeToString(sum[:])[:cloudTasksIDHashHexLen]

	maxPrefixLen := maxCloudTasksIDLength - 1 - cloudTasksIDHashHexLen
	var b strings.Builder
	b.Grow(min(len(trimmed), maxPrefixLen) + 1 + cloudTasksIDHashHexLen)
	for i := 0; i < len(trimmed) && b.Len() < maxPrefixLen; i++ {
		c := trimmed[i]
		isValid := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-'
		if isValid {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		b.WriteString("task")
	}
	b.WriteByte('_')
	b.WriteString(suffix)
	return b.String()
}

func originFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return rawURL
	}
	return u.Scheme + "://" + u.Host
}

func isCloudTasksConflict(err error) bool {
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) && apiErr.Code == http.StatusConflict {
		return true
	}
	return strings.Contains(strings.ToUpper(err.Error()), "ALREADY_EXISTS")
}
