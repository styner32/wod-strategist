package media

import (
	"context"
	"os/exec"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

type Lane string

const (
	LaneShared    Lane = "shared"
	LaneLiveChunk Lane = "live_chunk"
)

type (
	heldLaneKey    struct{}
	waitTrackerKey struct{}
)

type slotPool struct {
	shared chan struct{}
	live   chan struct{}
}

// Runner serializes ffmpeg/ffprobe CPU execution per lane so heavy shared media
// jobs do not starve live chunk preparation, and AI/GCS I/O never holds a slot.
type Runner struct {
	enabled bool
	lane    Lane
	pool    *slotPool
	logger  *zap.Logger
}

func NewRunner(enabled bool, logger *zap.Logger) *Runner {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Runner{
		enabled: enabled,
		lane:    LaneShared,
		pool: &slotPool{
			shared: make(chan struct{}, 1),
			live:   make(chan struct{}, 1),
		},
		logger: logger,
	}
}

// WithLane returns a shallow view bound to the given lane sharing the same CPU slots.
func (r *Runner) WithLane(lane Lane) *Runner {
	if r == nil {
		return nil
	}
	cp := *r
	cp.lane = lane
	return &cp
}

// Enabled reports whether CPU slot isolation is enabled on this runner.
func (r *Runner) Enabled() bool {
	return r != nil && r.enabled
}

// SlotInUse reports how many slots are currently held in the given lane.
func (r *Runner) SlotInUse(lane Lane) int {
	if r == nil || r.pool == nil {
		return 0
	}
	if lane == LaneLiveChunk {
		return len(r.pool.live)
	}
	return len(r.pool.shared)
}

// DecoderThreads returns the ffmpeg/ffprobe -threads value for this runner.
func (r *Runner) DecoderThreads() string {
	if r.enabled {
		return "1"
	}
	return "0"
}

// FFmpegArgs prepends thread-limiting flags when CPU slot isolation is enabled.
func (r *Runner) FFmpegArgs(args ...string) []string {
	if !r.enabled {
		return args
	}
	return append([]string{"-threads", "1", "-filter_threads", "1", "-filter_complex_threads", "1"}, args...)
}

// FFmpegCommand builds an ffmpeg command with runner thread limits applied.
func (r *Runner) FFmpegCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "ffmpeg", r.FFmpegArgs(args...)...)
}

// FFprobeCommand builds an ffprobe command with runner decoder thread limits applied.
func (r *Runner) FFprobeCommand(ctx context.Context, args ...string) *exec.Cmd {
	full := append([]string{"-threads", r.DecoderThreads()}, args...)
	return exec.CommandContext(ctx, "ffprobe", full...)
}

// Run acquires the runner's lane CPU slot strictly for the duration of fn.
func (r *Runner) Run(ctx context.Context, stage string, fn func(context.Context) error) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !r.enabled {
		return 0, fn(ctx)
	}
	// Prevent deadlock on nested Run calls within the same lane (e.g. frame_grid_extract -> frame_grid_ffmpeg).
	if held, ok := ctx.Value(heldLaneKey{}).(Lane); ok && held == r.lane {
		return 0, fn(ctx)
	}

	slot := r.pool.shared
	if r.lane == LaneLiveChunk {
		slot = r.pool.live
	}

	waitStart := time.Now()
	select {
	case slot <- struct{}{}:
	case <-ctx.Done():
		return time.Since(waitStart), ctx.Err()
	}
	waitDur := time.Since(waitStart)
	defer func() { <-slot }()

	if tracker, ok := ctx.Value(waitTrackerKey{}).(*WaitTracker); ok {
		tracker.add(waitDur)
	}
	if waitDur >= 25*time.Millisecond {
		r.logger.Info("Media CPU slot acquired after wait",
			zap.String("stage", stage),
			zap.String("lane", string(r.lane)),
			zap.Int64("media_cpu_slot_wait_ms", waitDur.Milliseconds()),
		)
	}

	return waitDur, fn(context.WithValue(ctx, heldLaneKey{}, r.lane))
}

// WaitTracker accumulates total CPU slot wait time across multiple Run calls in one task.
type WaitTracker struct {
	totalNs atomic.Int64
	count   atomic.Int64
}

func WithWaitTracker(ctx context.Context) (context.Context, *WaitTracker) {
	t := &WaitTracker{}
	return context.WithValue(ctx, waitTrackerKey{}, t), t
}

func (t *WaitTracker) add(d time.Duration) {
	if t != nil && d > 0 {
		t.totalNs.Add(int64(d))
		t.count.Add(1)
	}
}

func (t *WaitTracker) WaitDuration() time.Duration {
	if t == nil {
		return 0
	}
	return time.Duration(t.totalNs.Load())
}

func (t *WaitTracker) WaitCount() int {
	if t == nil {
		return 0
	}
	return int(t.count.Load())
}
