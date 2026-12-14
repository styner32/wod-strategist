package media

import (
	"context"
	"math"
	"os/exec"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
)

var _ = Describe("EncodeAccurateClip", func() {
	DescribeTable("rejects invalid intervals before invoking ffmpeg",
		func(start, end float64) {
			runner := NewRunner(true, zap.NewNop())
			_, err := runner.EncodeAccurateClip(context.Background(), "src.mp4", "dst.mp4", start, end)
			Expect(err).To(MatchError("invalid diagnostic clip interval"))
		},
		Entry("negative start", -0.5, 1.0),
		Entry("end equals start", 1.0, 1.0),
		Entry("end before start", 2.0, 1.0),
		Entry("NaN start", math.NaN(), 1.0),
		Entry("Inf end", 0.0, math.Inf(1)),
	)

	It("clips a sub-interval accurately and verifies the target duration", func() {
		requireMediaBinaries()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		runner := NewRunner(true, zap.NewNop())
		tmpDir := GinkgoT().TempDir()
		src := filepath.Join(tmpDir, "src.mp4")
		dst := filepath.Join(tmpDir, "dst.mp4")

		out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin",
			"-f", "lavfi", "-i", "testsrc2=size=160x120:rate=30:d=3.0",
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-y", src,
		).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))

		dur, err := runner.EncodeAccurateClip(ctx, src, dst, 0.5, 2.0)
		Expect(err).NotTo(HaveOccurred())
		Expect(dur).To(BeNumerically("~", 1.5, 0.1))
		Expect(runner.ProbeVideoDuration(ctx, dst)).To(BeNumerically("~", 1.5, 0.1))
	})
})
