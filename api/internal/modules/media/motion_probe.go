package media

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var sceneScoreRegex = regexp.MustCompile(`lavfi\.scene_score=([\d.]+)`)

type ProbeResult struct {
	Score float64
	Err   error
}

// ProbeMotionScore returns the mean inter-frame scene-change score of a video clip.
// Downscaled to 160px @ 2fps so the probe costs ~100ms CPU per 10s chunk.
// Score ~0.0 = static frame, higher = more motion.
func (r *Runner) ProbeMotionScore(ctx context.Context, chunkPath string) (float64, error) {
	var out []byte
	_, err := r.Run(ctx, "motion_probe", func(execCtx context.Context) error {
		cmd := r.FFmpegCommand(execCtx,
			"-i", chunkPath,
			"-vf", "scale=160:-2,fps=2,select='gte(scene,0)',metadata=print",
			"-an", "-f", "null", "-",
		)
		var runErr error
		out, runErr = cmd.CombinedOutput() // metadata=print writes to stderr
		return runErr
	})
	if err != nil {
		return 0, fmt.Errorf("ffmpeg motion probe: %w", err)
	}
	return parseMotionScore(out)
}

func parseMotionScore(out []byte) (float64, error) {
	matches := sceneScoreRegex.FindAllSubmatch(out, -1)
	if len(matches) == 0 {
		return 0, fmt.Errorf("no scene scores in probe output")
	}
	// Drop the first frame's baseline score when multiple frames exist.
	if len(matches) > 1 {
		matches = matches[1:]
	}

	var sum float64
	var count int
	for _, m := range matches {
		v, err := strconv.ParseFloat(string(m[1]), 64)
		if err != nil {
			continue
		}
		sum += v
		count++
	}
	if count == 0 {
		return 0, fmt.Errorf("no valid scene scores in probe output")
	}
	return sum / float64(count), nil
}

// ProbeVideoDuration uses ffprobe to determine the duration of a video file in seconds.
// Returns 0 if ffprobe is unavailable or the probe fails. Best-effort only.
func (r *Runner) ProbeVideoDuration(ctx context.Context, filePath string) float64 {
	var output []byte
	_, err := r.Run(ctx, "probe_video_duration", func(execCtx context.Context) error {
		var runErr error
		output, runErr = r.FFprobeCommand(execCtx,
			"-v", "error",
			"-show_entries", "format=duration",
			"-of", "default=noprint_wrappers=1:nokey=1",
			filePath).Output()
		return runErr
	})
	if err != nil {
		return 0
	}

	var duration float64
	if _, err := fmt.Sscanf(strings.TrimSpace(string(output)), "%f", &duration); err != nil {
		return 0
	}
	return duration
}
