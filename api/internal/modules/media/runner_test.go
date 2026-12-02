package media

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
)

var _ = Describe("NewRunner", func() {
	It("handles a nil logger and configures thread-limiting command helpers", func() {
		limited := NewRunner(true, nil)
		Expect(limited.DecoderThreads()).To(Equal("1"))
		Expect(limited.FFmpegArgs("-i", "in.mp4")).To(Equal([]string{
			"-threads", "1", "-filter_threads", "1", "-filter_complex_threads", "1", "-i", "in.mp4",
		}))
		Expect(limited.FFmpegCommand(context.Background(), "-i", "in.mp4").Args).To(Equal([]string{
			"ffmpeg", "-threads", "1", "-filter_threads", "1", "-filter_complex_threads", "1", "-i", "in.mp4",
		}))
		Expect(limited.FFprobeCommand(context.Background(), "-v", "error", "in.mp4").Args).To(Equal([]string{
			"ffprobe", "-threads", "1", "-v", "error", "in.mp4",
		}))

		unlimited := NewRunner(false, zap.NewNop())
		Expect(unlimited.DecoderThreads()).To(Equal("0"))
		Expect(unlimited.FFmpegArgs("-i", "in.mp4")).To(Equal([]string{"-i", "in.mp4"}))
		Expect(unlimited.FFprobeCommand(context.Background(), "-v", "error", "in.mp4").Args).To(Equal([]string{
			"ffprobe", "-threads", "0", "-v", "error", "in.mp4",
		}))
	})
})

var _ = Describe("Run", func() {
	It("runs concurrently when CPU slot isolation is disabled", func() {
		r := NewRunner(false, zap.NewNop())
		bothEntered := make(chan struct{})
		var count atomic.Int32

		var wg sync.WaitGroup
		wg.Add(2)
		for range 2 {
			go func() {
				defer wg.Done()
				_, err := r.Run(context.Background(), "disabled", func(context.Context) error {
					if count.Add(1) == 2 {
						close(bothEntered)
					}
					select {
					case <-bothEntered:
					case <-time.After(time.Second):
						Fail("disabled runner should not serialize concurrent Run calls")
					}
					return nil
				})
				Expect(err).NotTo(HaveOccurred())
			}()
		}
		wg.Wait()
	})

	It("serializes same-lane calls while allowing separate lanes and nested same-lane calls without deadlock", func() {
		r := NewRunner(true, zap.NewNop())
		live := r.WithLane(LaneLiveChunk)

		firstEntered := make(chan struct{})
		releaseFirst := make(chan struct{})
		var activeShared atomic.Int32
		var maxShared atomic.Int32
		var firstDone sync.WaitGroup
		firstDone.Add(1)

		go func() {
			defer firstDone.Done()
			_, err := r.Run(context.Background(), "shared_1", func(execCtx context.Context) error {
				cur := activeShared.Add(1)
				if cur > maxShared.Load() {
					maxShared.Store(cur)
				}
				close(firstEntered)
				// Nested Run on the same lane must not deadlock.
				nestedWait, nestedErr := r.Run(execCtx, "shared_nested", func(context.Context) error {
					return nil
				})
				Expect(nestedErr).NotTo(HaveOccurred())
				Expect(nestedWait).To(Equal(time.Duration(0)))
				<-releaseFirst
				activeShared.Add(-1)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
		}()

		<-firstEntered

		// Distinct lane must proceed without waiting on LaneShared.
		liveDone := make(chan error, 1)
		go func() {
			_, err := live.Run(context.Background(), "live_1", func(context.Context) error {
				return nil
			})
			liveDone <- err
		}()
		Eventually(liveDone, time.Second).Should(Receive(BeNil()))

		// Second shared call blocks until the first releases the slot and records wait stats.
		ctxTracked, tracker := WithWaitTracker(context.Background())
		secondDone := make(chan time.Duration, 1)
		go func() {
			waitDur, err := r.Run(ctxTracked, "shared_2", func(context.Context) error {
				cur := activeShared.Add(1)
				if cur > maxShared.Load() {
					maxShared.Store(cur)
				}
				time.Sleep(5 * time.Millisecond)
				activeShared.Add(-1)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			secondDone <- waitDur
		}()

		time.Sleep(20 * time.Millisecond)
		Expect(maxShared.Load()).To(Equal(int32(1)))
		close(releaseFirst)

		Eventually(secondDone, time.Second).Should(Receive(BeNumerically(">", 0)))
		Expect(maxShared.Load()).To(Equal(int32(1)))
		Expect(tracker.WaitCount()).To(Equal(1))
		Expect(tracker.WaitDuration()).To(BeNumerically(">", 0))
		firstDone.Wait()
	})

	It("returns context cancellation error when waiting for an occupied slot", func() {
		r := NewRunner(true, zap.NewNop())
		held := make(chan struct{})
		release := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = r.Run(context.Background(), "holder", func(context.Context) error {
				close(held)
				<-release
				return nil
			})
		}()
		<-held

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := r.Run(ctx, "cancelled", func(context.Context) error {
			Fail("cancelled context should not invoke fn")
			return nil
		})
		Expect(err).To(MatchError(context.Canceled))

		close(release)
		wg.Wait()
	})
})

var _ = Describe("Enabled", func() {
	It("reports enabled state and safely returns false for nil receivers", func() {
		var nilRunner *Runner
		Expect(nilRunner.Enabled()).To(BeFalse())
		Expect(nilRunner.WithLane(LaneLiveChunk)).To(BeNil())
		Expect(NewRunner(true, nil).Enabled()).To(BeTrue())
		Expect(NewRunner(false, nil).Enabled()).To(BeFalse())
	})
})

var _ = Describe("SlotInUse", func() {
	It("tracks held slots per lane and handles nil receivers safely", func() {
		var nilRunner *Runner
		Expect(nilRunner.SlotInUse(LaneShared)).To(Equal(0))
		Expect(nilRunner.SlotInUse(LaneLiveChunk)).To(Equal(0))

		r := NewRunner(true, zap.NewNop())
		Expect(r.SlotInUse(LaneShared)).To(Equal(0))
		Expect(r.SlotInUse(LaneLiveChunk)).To(Equal(0))

		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := r.Run(context.Background(), "slot_probe", func(context.Context) error {
				close(entered)
				<-release
				return nil
			})
			done <- err
		}()

		<-entered
		Expect(r.SlotInUse(LaneShared)).To(Equal(1))
		Expect(r.SlotInUse(LaneLiveChunk)).To(Equal(0))
		close(release)
		Expect(<-done).NotTo(HaveOccurred())
		Expect(r.SlotInUse(LaneShared)).To(Equal(0))
	})
})

var _ = Describe("WithWaitTracker", func() {
	It("handles nil trackers safely", func() {
		var nilTracker *WaitTracker
		nilTracker.add(10 * time.Millisecond)
		Expect(nilTracker.WaitDuration()).To(Equal(time.Duration(0)))
		Expect(nilTracker.WaitCount()).To(Equal(0))
	})
})
