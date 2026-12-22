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

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/config"
	"go.uber.org/zap"
	"google.golang.org/api/cloudtasks/v2"
	"google.golang.org/api/googleapi"
)

const (
	defaultCloudTasksMaxRetry       = 0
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

// ErrRedisQueueDisabled is returned when a legacy Redis-owned task cannot be enqueued
// because Redis fallback is disabled.
var ErrRedisQueueDisabled = errors.New("redis fallback queue is disabled")

// CloudTasksTaskEnvelope is the JSON payload wrapped inside a Cloud Tasks HTTP POST body.
type CloudTasksTaskEnvelope struct {
	Type           string          `json:"type"`
	Payload        json.RawMessage `json:"payload"`
	MaxRetry       int             `json:"max_retry"`
	TimeoutSeconds int64           `json:"timeout_seconds"`
}

// CloudTasksConfig configures selective routing of asynq tasks to Google Cloud Tasks.
type CloudTasksConfig struct {
	EnabledTypes             []string
	QueuePath                string
	SensorQueuePath          string
	SummaryQueuePath         string
	EnrichmentQueuePath      string
	HardSubQueuePath         string
	InjuryAnalysisQueuePath  string
	PrepareChunkQueuePath    string
	PrepareAnalysisQueuePath string
	Pass2PollQueuePath       string
	Pass2SegmentQueuePath    string
	FinalizeQueuePath        string
	VideoAnalysisQueuePath   string
	ChunkAnalysisQueuePath   string
	CoordinateQueuePath      string
	TargetURL                string
	ServiceAccount           string
	Logger                   *zap.Logger
	EnqueueTimeout           time.Duration
}

// RoutingQueueClient selectively dispatches configured task types to Google Cloud Tasks
// and delegates non-enabled task types to the underlying Redis Asynq QueueClient.
// Cloud Tasks-enabled task types never fall back to Redis Asynq.
type RoutingQueueClient struct {
	fallback       QueueClient
	tasksService   *cloudtasks.Service
	enabledTypes   map[string]bool
	queuePaths     map[string]string
	serviceAccount string
	enqueueTimeout time.Duration
	logger         *zap.Logger

	mu        sync.RWMutex
	targetURL string
}

// NewCloudTasksRouter configures the shared API and worker routing client.
// Keep routing enabled on client setup errors so a Cloud-owned task cannot
// silently fall back to Redis.
func NewCloudTasksRouter(ctx context.Context, fallback QueueClient, cfg config.Common, log *zap.Logger) *RoutingQueueClient {
	service, err := cloudtasks.NewService(ctx)
	if err != nil {
		log.Error("Failed to create Cloud Tasks client; Cloud Tasks-enabled tasks will fail explicitly", zap.Error(err))
	}
	log.Info("Cloud Tasks routing configured",
		zap.Strings("enabled_types", cfg.CloudTasksEnabledTypes),
		zap.String("queue_path", cfg.CloudTasksQueuePath),
		zap.String("sensor_queue_path", cfg.CloudTasksSensorQueuePath),
		zap.String("summary_queue_path", cfg.CloudTasksSummaryQueuePath),
		zap.String("enrichment_queue_path", cfg.CloudTasksEnrichmentQueuePath),
		zap.String("hardsub_queue_path", cfg.CloudTasksHardSubQueuePath),
		zap.String("injury_analysis_queue_path", cfg.CloudTasksInjuryAnalysisQueuePath),
		zap.String("prepare_chunk_queue_path", cfg.CloudTasksPrepareChunkQueuePath),
		zap.String("prepare_analysis_queue_path", cfg.CloudTasksPrepareAnalysisQueuePath),
		zap.String("pass2_poll_queue_path", cfg.CloudTasksPass2PollQueuePath),
		zap.String("pass2_segment_queue_path", cfg.CloudTasksPass2SegmentQueuePath),
		zap.String("finalize_queue_path", cfg.CloudTasksFinalizeQueuePath),
		zap.String("video_analysis_queue_path", cfg.CloudTasksVideoAnalysisQueuePath),
		zap.String("chunk_analysis_queue_path", cfg.CloudTasksChunkAnalysisQueuePath),
		zap.String("coordinate_queue_path", cfg.CloudTasksCoordinateQueuePath),
		zap.Bool("has_target_url", cfg.CloudTasksTargetURL != ""))
	return NewRoutingQueueClient(fallback, service, CloudTasksConfig{
		EnabledTypes:             cfg.CloudTasksEnabledTypes,
		QueuePath:                cfg.CloudTasksQueuePath,
		SensorQueuePath:          cfg.CloudTasksSensorQueuePath,
		SummaryQueuePath:         cfg.CloudTasksSummaryQueuePath,
		EnrichmentQueuePath:      cfg.CloudTasksEnrichmentQueuePath,
		HardSubQueuePath:         cfg.CloudTasksHardSubQueuePath,
		InjuryAnalysisQueuePath:  cfg.CloudTasksInjuryAnalysisQueuePath,
		PrepareChunkQueuePath:    cfg.CloudTasksPrepareChunkQueuePath,
		PrepareAnalysisQueuePath: cfg.CloudTasksPrepareAnalysisQueuePath,
		Pass2PollQueuePath:       cfg.CloudTasksPass2PollQueuePath,
		Pass2SegmentQueuePath:    cfg.CloudTasksPass2SegmentQueuePath,
		FinalizeQueuePath:        cfg.CloudTasksFinalizeQueuePath,
		VideoAnalysisQueuePath:   cfg.CloudTasksVideoAnalysisQueuePath,
		ChunkAnalysisQueuePath:   cfg.CloudTasksChunkAnalysisQueuePath,
		CoordinateQueuePath:      cfg.CloudTasksCoordinateQueuePath,
		TargetURL:                cfg.CloudTasksTargetURL,
		ServiceAccount:           cfg.CloudTasksServiceAccount,
		Logger:                   log,
	})
}

// NewRoutingQueueClient constructs a RoutingQueueClient over fallback and tasksService.
func NewRoutingQueueClient(fallback QueueClient, tasksService *cloudtasks.Service, cfg CloudTasksConfig) *RoutingQueueClient {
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

	return &RoutingQueueClient{
		fallback:     fallback,
		tasksService: tasksService,
		enabledTypes: enabled,
		queuePaths: map[string]string{
			TypeActivityReview:           strings.TrimSpace(cfg.QueuePath),
			TypeSensorTelemetry:          strings.TrimSpace(cfg.SensorQueuePath),
			TypeAnalysisSummary:          strings.TrimSpace(cfg.SummaryQueuePath),
			TypeAnalysisEnrichment:       strings.TrimSpace(cfg.EnrichmentQueuePath),
			TypeGenerateHardSub:          strings.TrimSpace(cfg.HardSubQueuePath),
			TypeInjuryAnalysis:           strings.TrimSpace(cfg.InjuryAnalysisQueuePath),
			TypePrepareRecordingChunk:    strings.TrimSpace(cfg.PrepareChunkQueuePath),
			TypePrepareAnalysisVideo:     strings.TrimSpace(cfg.PrepareAnalysisQueuePath),
			TypeRecordingPass2Poll:       strings.TrimSpace(cfg.Pass2PollQueuePath),
			TypeRecordingPass2Segment:    strings.TrimSpace(cfg.Pass2SegmentQueuePath),
			TypeRecordingFinalize:        strings.TrimSpace(cfg.FinalizeQueuePath),
			TypeVideoAnalysis:            strings.TrimSpace(cfg.VideoAnalysisQueuePath),
			TypeChunkAnalysisWithSession: strings.TrimSpace(cfg.ChunkAnalysisQueuePath),
			TypeCoordinateRecordingMedia: strings.TrimSpace(cfg.CoordinateQueuePath),
		},
		targetURL:      strings.TrimSpace(cfg.TargetURL),
		serviceAccount: strings.TrimSpace(cfg.ServiceAccount),
		enqueueTimeout: enqueueTimeout,
		logger:         logger,
	}
}

// RoutesToCloudTasks reports whether taskType is configured to route through Cloud Tasks.
func (r *RoutingQueueClient) RoutesToCloudTasks(taskType string) bool {
	if r == nil {
		return false
	}
	return r.isEnabled(taskType)
}

// HasCloudTasksQueue reports whether this task type has a queue to drain after rollback.
func (r *RoutingQueueClient) HasCloudTasksQueue(taskType string) bool {
	return r != nil && r.queuePaths[taskType] != ""
}

// HasFallbackQueue reports whether a legacy Redis fallback queue is attached.
func (r *RoutingQueueClient) HasFallbackQueue() bool {
	return r != nil && r.fallback != nil
}

const RedisQueueDisabledCode = "REDIS_QUEUE_DISABLED"

// RedisQueueDisabled distinguishes a deliberate cutover from a missing client.
func RedisQueueDisabled(queue QueueClient) bool {
	router, ok := queue.(*RoutingQueueClient)
	return ok && router != nil && !router.HasFallbackQueue()
}

// CloudTaskExists checks the named delivery, including after its producer flag is disabled.
// taskID is the original Asynq task ID passed to Enqueue, before Cloud Tasks sanitization.
func (r *RoutingQueueClient) CloudTaskExists(ctx context.Context, taskType, taskID string) (bool, error) {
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
func (r *RoutingQueueClient) SetTargetURLIfEmpty(targetURL string) {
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

func (r *RoutingQueueClient) getTargetURL() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.targetURL
}

// Enqueue routes configured tasks to Cloud Tasks and legacy work to Asynq.
func (r *RoutingQueueClient) Enqueue(task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	if r == nil {
		return nil, errors.New("routing queue client is nil")
	}
	if task == nil || !r.isEnabled(task.Type()) {
		// Redis summaries use TypeAnalysisEnrichment. Only HTTP accepts TypeAnalysisSummary.
		if task != nil && task.Type() == TypeAnalysisSummary {
			return nil, ErrCloudTasksConfigIncomplete
		}
		return r.enqueueFallback(task, opts...)
	}

	// Only reserved recording v1 deliveries send these tasks directly to
	// Cloud Tasks. Legacy uploads and existing Redis plans keep their owner.
	switch task.Type() {
	case TypeVideoAnalysis, TypeRecordingPass2Segment, TypeChunkAnalysisWithSession, TypeCoordinateRecordingMedia, TypePrepareAnalysisVideo, TypeInjuryAnalysis:
		return r.enqueueFallback(task, opts...)
	default:
		return r.enqueueCloudTask(task, opts...)
	}
}

// An outbox can pin a run to Cloud Tasks before its producer flag is disabled.
// Follow-up phases must use that same backend while the queue drains.
func (r *RoutingQueueClient) enqueueCloudTask(task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	return r.enqueueCloudTaskContext(context.Background(), task, opts...)
}

func (r *RoutingQueueClient) enqueueCloudTaskContext(ctx context.Context, task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	if r == nil {
		return nil, ErrCloudTasksConfigIncomplete
	}
	targetURL := r.getTargetURL()
	queuePath := r.queuePaths[task.Type()]
	if r.tasksService == nil || queuePath == "" || targetURL == "" {
		r.logger.Error("Cloud Tasks config incomplete; refusing enqueue",
			zap.String("task_type", task.Type()),
			zap.Bool("has_service", r.tasksService != nil),
			zap.Bool("has_queue", queuePath != ""),
			zap.Bool("has_target_url", targetURL != ""))
		return nil, ErrCloudTasksConfigIncomplete
	}

	parsed := extractAsynqOptions(opts)
	rawPayload := task.Payload()
	if len(rawPayload) == 0 {
		rawPayload = []byte("null")
	}
	if !json.Valid(rawPayload) {
		r.logger.Error("Cloud Tasks payload is not valid JSON",
			zap.String("task_type", task.Type()))
		return nil, errors.New("cloud tasks payload is not valid JSON")
	}

	timeoutSeconds := int64(parsed.timeout / time.Second)
	if timeoutSeconds <= 0 {
		timeoutSeconds = int64(defaultCloudTasksTimeout / time.Second)
	}

	envelope := CloudTasksTaskEnvelope{
		Type:           task.Type(),
		Payload:        json.RawMessage(rawPayload),
		MaxRetry:       parsed.maxRetry,
		TimeoutSeconds: timeoutSeconds,
	}
	envBytes, err := json.Marshal(envelope)
	if err != nil {
		r.logger.Error("Failed to marshal Cloud Tasks envelope",
			zap.String("task_type", task.Type()),
			zap.Error(err))
		return nil, fmt.Errorf("marshal cloud tasks envelope: %w", err)
	}

	dispatchDeadline := clampCloudTasksDeadline(parsed.timeout)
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
	if !parsed.processAt.IsZero() {
		ctTask.ScheduleTime = parsed.processAt.UTC().Format(time.RFC3339Nano)
	}

	var sanitizedID string
	if parsed.taskID != "" {
		sanitizedID = sanitizeCloudTaskID(parsed.taskID)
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
			return nil, fmt.Errorf("%w: %v", asynq.ErrTaskIDConflict, err)
		}
		r.logger.Error("Cloud Tasks enqueue failed",
			zap.String("task_type", task.Type()),
			zap.String("task_id", sanitizedID),
			zap.Error(err))
		return nil, err
	}

	taskInfoID := sanitizedID
	nextProcessAt := parsed.processAt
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

	return &asynq.TaskInfo{
		ID:            taskInfoID,
		Queue:         parsed.queueName,
		Type:          task.Type(),
		Payload:       task.Payload(),
		MaxRetry:      parsed.maxRetry,
		Timeout:       parsed.timeout,
		NextProcessAt: nextProcessAt,
	}, nil
}

// IsUncertainEnqueueError reports whether err represents a transport/gateway ambiguity
// where Cloud Tasks may have accepted the CreateTask request before the response arrived.
func IsUncertainEnqueueError(err error) bool {
	if err == nil || errors.Is(err, asynq.ErrTaskIDConflict) || errors.Is(err, ErrCloudTasksConfigIncomplete) {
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

func (r *RoutingQueueClient) isEnabled(taskType string) bool {
	return r.enabledTypes[strings.ToLower(strings.TrimSpace(taskType))]
}

func (r *RoutingQueueClient) enqueueFallback(task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	if r.fallback == nil {
		return nil, ErrRedisQueueDisabled
	}
	return r.fallback.Enqueue(task, opts...)
}

type parsedAsynqOptions struct {
	maxRetry  int
	timeout   time.Duration
	processAt time.Time
	taskID    string
	queueName string
}

func extractAsynqOptions(opts []asynq.Option) parsedAsynqOptions {
	parsed := parsedAsynqOptions{
		maxRetry: defaultCloudTasksMaxRetry,
		timeout:  defaultCloudTasksTimeout,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		switch opt.Type() {
		case asynq.MaxRetryOpt:
			if v, ok := opt.Value().(int); ok {
				parsed.maxRetry = v
			}
		case asynq.TimeoutOpt:
			if d, ok := opt.Value().(time.Duration); ok && d > 0 {
				parsed.timeout = d
			}
		case asynq.DeadlineOpt:
			if t, ok := opt.Value().(time.Time); ok {
				if d := time.Until(t); d > 0 && d < parsed.timeout {
					parsed.timeout = d
				}
			}
		case asynq.ProcessAtOpt:
			if t, ok := opt.Value().(time.Time); ok {
				parsed.processAt = t
			}
		case asynq.ProcessInOpt:
			if d, ok := opt.Value().(time.Duration); ok {
				if d > 0 {
					parsed.processAt = time.Now().Add(d)
				} else {
					parsed.processAt = time.Time{}
				}
			}
		case asynq.TaskIDOpt:
			if id, ok := opt.Value().(string); ok {
				parsed.taskID = strings.TrimSpace(id)
			}
		case asynq.QueueOpt:
			if q, ok := opt.Value().(string); ok {
				parsed.queueName = strings.TrimSpace(q)
			}
		}
	}
	return parsed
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

// sanitizeCloudTaskID maps arbitrary task IDs (including colons from Asynq IDs) onto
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
