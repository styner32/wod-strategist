package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"go.uber.org/zap"
)

const (
	maxCloudTasksBodyBytes = 4 << 20 // 4 MiB
	cloudTasksRetryHeader  = "X-CloudTasks-TaskRetryCount"
)

// NewHTTPTaskHandler returns an HTTP handler for WORKER_MODE=http (Cloud Run Service).
// It serves GET /health and POST /tasks for envelope types in allowedTypes (defaulting to
// activity:review when allowedTypes is empty). Errors return HTTP 500 without Redis fallback
// so Cloud Tasks delivery and DB manual-resume state remain authoritative.
func (w *Worker) NewHTTPTaskHandler(allowedTypes []string) http.Handler {
	return w.newHTTPTaskHandler(allowedTypes, nil)
}

func (w *Worker) newHTTPTaskHandler(
	allowedTypes []string,
	handlers map[string]func(context.Context, *asynq.Task) error,
) http.Handler {
	allowed := make(map[string]bool)
	for _, t := range allowedTypes {
		normalized := strings.ToLower(strings.TrimSpace(t))
		if normalized != "" && normalized != "none" {
			allowed[normalized] = true
		}
	}
	if len(allowed) == 0 {
		allowed[TypeActivityReview] = true
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSONResponse(rw, http.StatusOK, map[string]string{"status": "ok"})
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
		if taskType == "" || !allowed[taskType] {
			http.Error(rw, "task type not allowed", http.StatusBadRequest)
			return
		}

		var taskHandler func(context.Context, *asynq.Task) error
		if fn := handlers[taskType]; fn != nil {
			taskHandler = fn
		} else if taskType == TypeActivityReview {
			if w == nil {
				http.Error(rw, "worker not initialized", http.StatusInternalServerError)
				return
			}
			taskHandler = w.HandleActivityReviewTask
		} else {
			http.Error(rw, "unsupported task type", http.StatusBadRequest)
			return
		}

		// Populate TargetURL lazily when running in WORKER_MODE=http without
		// CLOUD_TASKS_TARGET_URL so poll/continuation tasks stay on Cloud Tasks.
		if w != nil {
			if rq, ok := w.QueueClient.(*RoutingQueueClient); ok {
				if derived := deriveTasksTargetURL(r); derived != "" {
					rq.SetTargetURLIfEmpty(derived)
				}
			}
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

		taskCtx, cancel := context.WithTimeout(
			WithMaxRetry(WithRetryCount(r.Context(), retryCount), maxRetry),
			timeout,
		)
		defer cancel()

		task := asynq.NewTask(taskType, env.Payload)
		runErr := taskHandler(taskCtx, task)
		if runErr == nil {
			writeJSONResponse(rw, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		if errors.Is(runErr, asynq.SkipRetry) {
			writeJSONResponse(rw, http.StatusOK, map[string]string{"status": "skipped"})
			return
		}

		if w != nil && w.logger != nil {
			w.logger.Error("HTTP worker task failed",
				zap.String("task_type", taskType),
				zap.Int("retry_count", retryCount),
				zap.Int("max_retry", maxRetry),
				zap.Error(runErr))
		}
		http.Error(rw, runErr.Error(), http.StatusInternalServerError)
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
