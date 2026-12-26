package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	maxCloudTasksBodyBytes = 4 << 20 // 4 MiB
	cloudTasksRetryHeader  = "X-CloudTasks-TaskRetryCount"
	cloudTasksNameHeader   = "X-CloudTasks-TaskName"
)

type cloudTaskNameKey struct{}

var (
	errCloudTaskDBBusy = errors.New("cloud task could not acquire a database connection")
	errCloudTaskNotDue = errors.New("cloud task delivered before its scheduled time")
)

// Limit connection checkout for HTTP deliveries. Keep reads and the claim on
// this connection, then use the original worker for external I/O and publication.
func (w *Worker) withTaskClaim(ctx context.Context, cloud bool, claim func(*Worker) error) error {
	if !cloud {
		return claim(w)
	}
	checkoutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	acquired := false
	err := w.DB.WithContext(checkoutCtx).Connection(func(conn *gorm.DB) error {
		if err := checkoutCtx.Err(); err != nil {
			return err
		}
		acquired = true
		scoped := *w
		scoped.DB = conn.WithContext(ctx)
		return claim(&scoped)
	})
	if acquired || ctx.Err() != nil {
		return err
	}
	var pgErr *pgconn.PgError
	if errors.Is(checkoutCtx.Err(), context.DeadlineExceeded) || (errors.As(err, &pgErr) && pgErr.Code == "53300") {
		return errCloudTaskDBBusy
	}
	return err
}

// NewHTTPTaskHandler returns an HTTP handler for WORKER_MODE=http (Cloud Run Service).
// Keep handlers available so queued tasks can finish during a producer rollback.
func (w *Worker) NewHTTPTaskHandler() http.Handler {
	return w.newHTTPTaskHandler(map[string]func(context.Context, *asynq.Task) error{
		TypeActivityReview:           w.handleCloudActivityReviewTask,
		TypeSensorTelemetry:          w.handleCloudSensorTelemetryTask,
		TypeAnalysisSummary:          w.HandleAnalysisEnrichmentTask,
		TypeAnalysisEnrichment:       w.handleCloudEnrichmentTask,
		TypeGenerateHardSub:          w.handleCloudHardSubTask,
		TypeInjuryAnalysis:           w.handleCloudInjuryAnalysisTask,
		TypePrepareRecordingChunk:    w.handleCloudPrepareChunk,
		TypePrepareAnalysisVideo:     w.handleCloudPrepareAnalysisVideo,
		TypeCoordinateRecordingMedia: w.handleCloudCoordinateRecordingMedia,
		TypeChunkAnalysisWithSession: w.handleCloudChunkAnalysis,
		TypeChunkDebugReanalysis:     w.handleCloudChunkDebugReanalysisTask,
		TypeVideoAnalysis:            w.handleCloudRecordingAnalysis,
		TypeRecordingPass2Poll:       w.handleCloudRecordingAnalysis,
		TypeRecordingPass2Segment:    w.handleCloudRecordingAnalysis,
		TypeRecordingFinalize:        w.handleCloudRecordingAnalysis,
	})
}

func (w *Worker) newHTTPTaskHandler(handlers map[string]func(context.Context, *asynq.Task) error) http.Handler {
	mux := http.NewServeMux()
	// Keep the guard closure-local so Worker value copies never copy atomic state.
	var recoveryRunning atomic.Bool
	mux.HandleFunc("/health", func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSONResponse(rw, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("/internal/recover", func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if w == nil || w.DB == nil {
			http.Error(rw, "worker not initialized", http.StatusInternalServerError)
			return
		}
		if rq, ok := w.QueueClient.(*RoutingQueueClient); ok {
			rq.SetTargetURLIfEmpty(deriveTasksTargetURL(r))
		}
		if !recoveryRunning.CompareAndSwap(false, true) {
			writeJSONResponse(rw, http.StatusOK, map[string]string{"status": "already_running"})
			return
		}
		defer recoveryRunning.Store(false)

		sweepCtx, cancel := context.WithTimeout(r.Context(), recoverySweepTimeout)
		defer cancel()
		if err := w.withTaskClaim(sweepCtx, true, func(*Worker) error { return nil }); err != nil {
			if errors.Is(err, errCloudTaskDBBusy) {
				rw.Header().Set("Retry-After", "30")
				writeJSONResponse(rw, http.StatusServiceUnavailable, map[string]string{"status": "db_busy"})
				return
			}
			writeJSONResponse(rw, http.StatusInternalServerError, map[string]string{"status": "failed"})
			return
		}
		result := w.RunRecoverySweep(sweepCtx)
		status := http.StatusOK
		if result.Status != "ok" {
			status = http.StatusInternalServerError
		}
		writeJSONResponse(rw, status, result)
	})

	mux.HandleFunc("/tasks", func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		body, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, maxCloudTasksBodyBytes))
		if err != nil {
			http.Error(rw, "invalid request body", http.StatusBadRequest)
			return
		}

		var env CloudTasksTaskEnvelope
		if err := json.Unmarshal(body, &env); err != nil {
			http.Error(rw, "invalid task envelope json", http.StatusBadRequest)
			return
		}

		taskType := strings.ToLower(strings.TrimSpace(env.Type))
		taskHandler := handlers[taskType]
		if taskHandler == nil {
			http.Error(rw, "task type not allowed", http.StatusBadRequest)
			return
		}
		if w == nil {
			http.Error(rw, "worker not initialized", http.StatusInternalServerError)
			return
		}

		// Populate TargetURL lazily when running in WORKER_MODE=http without
		// CLOUD_TASKS_TARGET_URL so poll/continuation tasks stay on Cloud Tasks.
		if rq, ok := w.QueueClient.(*RoutingQueueClient); ok {
			rq.SetTargetURLIfEmpty(deriveTasksTargetURL(r))
		}

		retryCount := parseCloudTasksRetryCount(r.Header.Get(cloudTasksRetryHeader))
		maxRetry := env.MaxRetry
		if maxRetry < 0 {
			maxRetry = 0
		}
		timeout := time.Duration(env.TimeoutSeconds) * time.Second
		if timeout <= 0 {
			timeout = defaultCloudTasksTimeout
		}

		taskName := r.Header.Get(cloudTasksNameHeader)
		deliveryCtx := context.WithValue(r.Context(), cloudTaskNameKey{}, taskName)
		taskCtx, cancel := context.WithTimeout(
			WithMaxRetry(WithRetryCount(deliveryCtx, retryCount), maxRetry),
			timeout,
		)
		defer cancel()

		task := asynq.NewTask(taskType, env.Payload)
		started := time.Now()
		err = taskHandler(taskCtx, task)
		status, outcome := http.StatusOK, "ok"
		switch {
		case errors.Is(err, asynq.SkipRetry):
			outcome = "skipped"
		case errors.Is(err, errCloudTaskNotDue):
			rw.Header().Set("Retry-After", "10")
			status, outcome = http.StatusServiceUnavailable, "not_due"
		case errors.Is(err, errCloudTaskDBBusy):
			rw.Header().Set("Retry-After", "30")
			status, outcome = http.StatusServiceUnavailable, "db_busy"
		case err != nil:
			status, outcome = http.StatusInternalServerError, "failed"
		}
		if w.logger != nil {
			fields := []zap.Field{
				zap.String("task_type", taskType),
				zap.String("queue", r.Header.Get("X-CloudTasks-QueueName")),
				zap.String("task_id", taskName),
				zap.String("status", outcome),
				zap.Int("http_status", status),
				zap.Duration("duration", time.Since(started)),
				zap.Int("retry_count", retryCount),
			}
			switch status {
			case http.StatusInternalServerError:
				w.logger.Error("Cloud Tasks dispatch completed", fields...)
			case http.StatusServiceUnavailable:
				w.logger.Warn("Cloud Tasks dispatch completed", fields...)
			default:
				w.logger.Info("Cloud Tasks dispatch completed", fields...)
			}
		}
		writeJSONResponse(rw, status, map[string]string{"status": outcome})
	})

	return mux
}

func deriveTasksTargetURL(r *http.Request) string {
	if r == nil {
		return ""
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		host = firstHeaderToken(r.Header.Get("X-Forwarded-Host"))
	}
	if host == "" {
		return ""
	}

	proto := strings.ToLower(firstHeaderToken(r.Header.Get("X-Forwarded-Proto")))
	if proto == "" {
		if r.TLS != nil || strings.HasSuffix(host, ".run.app") {
			proto = "https"
		} else {
			proto = "http"
		}
	}

	return proto + "://" + host + "/tasks"
}

func firstHeaderToken(raw string) string {
	if raw == "" {
		return ""
	}
	if idx := strings.Index(raw, ","); idx >= 0 {
		raw = raw[:idx]
	}
	return strings.TrimSpace(raw)
}

func parseCloudTasksRetryCount(raw string) int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func writeJSONResponse(rw http.ResponseWriter, status int, payload any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(status)
	_ = json.NewEncoder(rw).Encode(payload)
}
