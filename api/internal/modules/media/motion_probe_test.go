package media

import (
	"context"
	"os/exec"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
)

func requireMediaBinaries() {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		Skip("ffmpeg not installed, skipping")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		Skip("ffprobe not installed, skipping")
	}
}

var _ = Describe("parseMotionScore", func() {
	DescribeTable("parses scene_score metadata lines",
		func(raw string, want float64, expectErr bool) {
			got, err := parseMotionScore([]byte(raw))
			if expectErr {
				Expect(err).To(HaveOccurred())
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(BeNumerically("~", want, 1e-6))
		},
		Entry("drops first baseline frame across multiple frames",
			"lavfi.scene_score=0.900000\nlavfi.scene_score=0.100000\nlavfi.scene_score=0.300000\n",
			0.2, false,
		),
		Entry("returns single score when only one frame is present",
			"lavfi.scene_score=0.420000\n",
			0.42, false,
		),
		Entry("errors when no scene scores are emitted",
			"frame=0 fps=0.0",
			0.0, true,
		),
		Entry("errors when all matched scene scores fail float parsing",
			"lavfi.scene_score=.\n",
			0.0, true,
		),
	)
})

var _ = Describe("ProbeMotionScore", func() {
	It("computes higher motion score for dynamic content than static frames and errors on missing files", func() {
		requireMediaBinaries()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		runner := NewRunner(true, zap.NewNop())
		tmpDir := GinkgoT().TempDir()
		staticPath := filepath.Join(tmpDir, "static.mp4")
		dynamicPath := filepath.Join(tmpDir, "dynamic.mp4")

		out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin",
			"-f", "lavfi", "-i", "color=c=black:size=160x120:rate=10:d=2",
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-y", staticPath,
		).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))

		out, err = exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin",
			"-f", "lavfi", "-i", "testsrc2=size=160x120:rate=10:d=2",
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-y", dynamicPath,
		).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))

		staticScore, err := runner.ProbeMotionScore(ctx, staticPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(staticScore).To(BeNumerically("<", 0.05))

		dynamicScore, err := runner.ProbeMotionScore(ctx, dynamicPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(dynamicScore).To(BeNumerically(">", staticScore))

		_, err = runner.ProbeMotionScore(ctx, filepath.Join(tmpDir, "missing.mp4"))
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("ProbeVideoDuration", func() {
	It("returns video duration in seconds and falls back to 0 on invalid files", func() {
		requireMediaBinaries()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		runner := NewRunner(true, zap.NewNop())
		tmpDir := GinkgoT().TempDir()
		clipPath := filepath.Join(tmpDir, "clip.mp4")

		out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin",
			"-f", "lavfi", "-i", "color=c=white:size=160x120:rate=15:d=2.0",
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-y", clipPath,
		).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))

		Expect(runner.ProbeVideoDuration(ctx, clipPath)).To(BeNumerically("~", 2.0, 0.1))
		Expect(runner.ProbeVideoDuration(ctx, filepath.Join(tmpDir, "missing.mp4"))).To(Equal(0.0))
	})
})
