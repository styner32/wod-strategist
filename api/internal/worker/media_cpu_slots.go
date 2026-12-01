package worker

import (
	"context"
	"time"

	"github.com/wod-strategist/api/internal/modules/media"
	"go.uber.org/zap"
)

type (
	mediaLaneContextKey    struct{}
	mediaRuntimeContextKey struct{}
)

var defaultMediaRunner = media.NewRunner(true, zap.NewNop())

func (w *Worker) effectiveMediaRunner() *media.Runner {
	if w != nil && w.MediaRunner != nil {
		return w.MediaRunner
	}
	return defaultMediaRunner
}

type mediaRuntimeConfig struct {
	runner  *media.Runner
	enabled bool
}

func withWorkerMediaRuntime(ctx context.Context, w *Worker) context.Context {
	runner := w.effectiveMediaRunner()
	enabled := w.mediaCPUSlotsEnabled() && runner.Enabled()
	cfg := mediaRuntimeConfig{
		runner:  runner,
		enabled: enabled,
	}
	out := context.WithValue(ctx, mediaRuntimeContextKey{}, cfg)
	if cfg.enabled {
		out = withLimitedMediaThreads(out)
	}
	return out
}

func withMediaExecutionLane(ctx context.Context, lane media.Lane) context.Context {
	return context.WithValue(ctx, mediaLaneContextKey{}, lane)
}

func mediaExecutionLaneFromContext(ctx context.Context) media.Lane {
	if lane, ok := ctx.Value(mediaLaneContextKey{}).(media.Lane); ok && lane != "" {
		return lane
	}
	return media.LaneShared
}

// runMediaExec acquires the lane's CPU execution slot via the shared media.Runner
// strictly for the duration of the underlying media command (ffmpeg/ffprobe) and
// releases it immediately afterward so AI/GCS network waits never hold a CPU slot.
func runMediaExec(ctx context.Context, stage string, fn func(execCtx context.Context) error) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	runtimeCfg := mediaRuntimeConfig{
		runner:  defaultMediaRunner,
		enabled: true,
	}
	if stored, ok := ctx.Value(mediaRuntimeContextKey{}).(mediaRuntimeConfig); ok {
		runtimeCfg = stored
		if runtimeCfg.runner == nil {
			runtimeCfg.runner = defaultMediaRunner
		}
	}
	if !runtimeCfg.enabled {
		return 0, fn(ctx)
	}

	lane := mediaExecutionLaneFromContext(ctx)
	return runtimeCfg.runner.WithLane(lane).Run(ctx, stage, func(execCtx context.Context) error {
		return fn(withLimitedMediaThreads(execCtx))
	})
}
