package media

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
)

func (r *Runner) EncodeAccurateClip(ctx context.Context, source, target string, start, end float64) (float64, error) {
	if start < 0 || end <= start || math.IsNaN(start) || math.IsNaN(end) || math.IsInf(start, 0) || math.IsInf(end, 0) {
		return 0, errors.New("invalid diagnostic clip interval")
	}
	if _, err := r.Run(ctx, "encode_recognition_clip", func(execCtx context.Context) error {
		args := []string{
			"-v", "error", "-nostdin",
			"-ss", fmt.Sprintf("%.9f", start), "-i", source,
			"-t", fmt.Sprintf("%.9f", end-start), "-map", "0:v:0", "-an",
			"-vf", "setpts=PTS-STARTPTS", "-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p", "-movflags", "+faststart",
		}

		if r.DecoderThreads() == "1" {
			args = append(args, "-threads", "1")
		}

		args = append(args, "-y", target)
		output, runErr := r.FFmpegCommand(execCtx, args...).CombinedOutput()
		if runErr != nil {
			return fmt.Errorf("encode diagnostic clip: %w (%s)", runErr, strings.TrimSpace(string(output)))
		}
		return nil
	}); err != nil {
		return 0, err
	}

	duration := r.ProbeVideoDuration(ctx, target)
	if duration <= 0 || duration+0.1 < end-start {
		return 0, errors.New("diagnostic clip duration could not be verified")
	}
	return math.Min(duration, end-start), nil
}
