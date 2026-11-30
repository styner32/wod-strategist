package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/storage"
)

// Longer than Asynq's default 30-minute task timeout. Live queue entries always
// take precedence over this grace period, including scheduled and retry tasks.
const orphanChunkGrace = 35 * time.Minute

func (w *Worker) resolvePendingChunks(ctx context.Context, p VideoAnalysisPayload, pending []string) error {
	if w.QueueInspector == nil {
		return errors.New("waiting for chunk analysis to complete: queue inspector is not configured")
	}
	missing := make(map[string]bool, len(pending))
	for _, uri := range pending {
		missing[uri] = true
	}
	archived := make(map[string]VideoAnalysisPayload)
	// Read archives first so a concurrent transition from live to archived
	// cannot be mistaken for proof that a live task has finished.
	lists := []func(string, ...asynq.ListOption) ([]*asynq.TaskInfo, error){
		w.QueueInspector.ListArchivedTasks, w.QueueInspector.ListPendingTasks,
		w.QueueInspector.ListScheduledTasks, w.QueueInspector.ListRetryTasks,
		w.QueueInspector.ListActiveTasks,
	}
	for i, list := range lists {
		for page := 1; ; page++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			tasks, err := list("default", asynq.Page(page), asynq.PageSize(100))
			if errors.Is(err, asynq.ErrQueueNotFound) {
				break
			}
			if err != nil {
				return fmt.Errorf("inspect chunk tasks: %w", err)
			}
			for _, task := range tasks {
				if task.Type != TypeChunkAnalysisWithSession {
					continue
				}
				var chunk VideoAnalysisPayload
				if err := json.Unmarshal(task.Payload, &chunk); err != nil {
					// An invalid task cannot be attributed to this session. In
					// particular, an old malformed archive must not block every merge.
					continue
				}
				if chunk.SessionID != p.SessionID || chunk.ProfileID != p.ProfileID || !missing[chunk.FilePath] {
					continue
				}
				if i != 0 {
					return fmt.Errorf("waiting for chunk analysis to complete: %s is %s", chunk.FilePath, task.State)
				}
				archived[chunk.FilePath] = chunk
			}
			if len(tasks) < 100 {
				break
			}
		}
	}
	for _, uri := range pending {
		chunk, known := archived[uri]
		if !known {
			requestedAt := p.MergeRequestedAt
			if requestedAt.IsZero() {
				// Old queued merge payloads lack an enqueue timestamp.
				_, name, err := storage.ParseGCSURI(uri)
				if err != nil {
					return err
				}
				attrs, err := w.StorageClient.ObjectAttrs(ctx, name)
				if err != nil {
					return fmt.Errorf("check orphan chunk age: %w", err)
				}
				requestedAt = attrs.Created
			}
			if requestedAt.IsZero() || time.Since(requestedAt) < orphanChunkGrace {
				return fmt.Errorf("waiting for chunk analysis to complete: %s has no terminal result", uri)
			}
		}
		result := &db.ChunkAnalysisResult{
			SessionID: p.SessionID, ProfileID: p.ProfileID, FilePath: uri,
			Status: "FAILED", Output: "Chunk analysis was archived or abandoned before merge.",
			WorkoutConfidence: chunk.WorkoutConfidence, HeartRateBPM: chunk.HeartRateBPM,
		}
		if known && chunk.EndSecs > chunk.StartSecs {
			result.StartSecs, result.EndSecs = &chunk.StartSecs, &chunk.EndSecs
		}
		if err := w.persistChunkAnalysisResult(ctx, result); err != nil {
			return err
		}
	}
	return nil
}
