package worker

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/modules/media"
	"go.uber.org/zap"
)

var _ = Describe("runMediaExec", func() {
	It("shares CPU slots and WaitTracker metrics across runMediaExec and MediaRunner.Run", func() {
		runner := media.NewRunner(true, zap.NewNop())
		w := &Worker{
			MediaRunner: runner,
			logger:      zap.NewNop(),
		}
		baseCtx := withWorkerMediaRuntime(context.Background(), w)

		// 1. Holding LaneShared via runMediaExec must block MediaRunner.Run on LaneShared.
		execEntered := make(chan struct{})
		releaseExec := make(chan struct{})
		var activeShared, maxShared atomic.Int32
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer GinkgoRecover()
			defer wg.Done()
			_, err := runMediaExec(withMediaExecutionLane(baseCtx, media.LaneShared), "worker_ffmpeg", func(execCtx context.Context) error {
				cur := activeShared.Add(1)
				if cur > maxShared.Load() {
					maxShared.Store(cur)
				}
				Expect(mediaThreadsLimited(execCtx)).To(BeTrue())
				close(execEntered)
				<-releaseExec
				activeShared.Add(-1)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
		}()

		<-execEntered
		Expect(runner.SlotInUse(media.LaneShared)).To(Equal(1))

		runnerTrackedCtx, runnerTracker := media.WithWaitTracker(baseCtx)
		runnerDone := make(chan time.Duration, 1)
		go func() {
			defer GinkgoRecover()
			waitDur, err := runner.Run(runnerTrackedCtx, "runner_probe", func(context.Context) error {
				cur := activeShared.Add(1)
				if cur > maxShared.Load() {
					maxShared.Store(cur)
				}
				activeShared.Add(-1)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			runnerDone <- waitDur
		}()

		time.Sleep(25 * time.Millisecond)
		Expect(maxShared.Load()).To(Equal(int32(1)))
		close(releaseExec)
		Expect(<-runnerDone).To(BeNumerically(">=", 15*time.Millisecond))
		Expect(runnerTracker.WaitCount()).To(Equal(1))
		Expect(runnerTracker.WaitDuration()).To(BeNumerically(">=", 15*time.Millisecond))
		wg.Wait()

		// 2. Holding LaneShared via MediaRunner.Run must block runMediaExec(LaneShared)
		// while runMediaExec(LaneLiveChunk) runs immediately.
		runnerEntered := make(chan struct{})
		releaseRunner := make(chan struct{})
		wg.Add(1)
		go func() {
			defer GinkgoRecover()
			defer wg.Done()
			_, err := runner.Run(context.Background(), "runner_encode", func(context.Context) error {
				cur := activeShared.Add(1)
				if cur > maxShared.Load() {
					maxShared.Store(cur)
				}
				close(runnerEntered)
				<-releaseRunner
				activeShared.Add(-1)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
		}()

		<-runnerEntered
		execTrackedCtx, execTracker := media.WithWaitTracker(withMediaExecutionLane(baseCtx, media.LaneShared))
		execDone := make(chan time.Duration, 1)
		go func() {
			defer GinkgoRecover()
			waitDur, err := runMediaExec(execTrackedCtx, "worker_hardsub", func(context.Context) error {
				cur := activeShared.Add(1)
				if cur > maxShared.Load() {
					maxShared.Store(cur)
				}
				activeShared.Add(-1)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			execDone <- waitDur
		}()

		liveStart := time.Now()
		liveRan := false
		_, liveErr := runMediaExec(withMediaExecutionLane(baseCtx, media.LaneLiveChunk), "live_chunk_prep", func(context.Context) error {
			liveRan = true
			return nil
		})
		Expect(liveErr).NotTo(HaveOccurred())
		Expect(liveRan).To(BeTrue())
		Expect(time.Since(liveStart)).To(BeNumerically("<", 100*time.Millisecond))

		time.Sleep(25 * time.Millisecond)
		close(releaseRunner)
		Expect(<-execDone).To(BeNumerically(">=", 15*time.Millisecond))
		Expect(execTracker.WaitCount()).To(Equal(1))
		Expect(maxShared.Load()).To(Equal(int32(1)))
		wg.Wait()
	})

	It("allows nested re-entrancy across runMediaExec and MediaRunner.Run on the same lane", func() {
		runner := media.NewRunner(true, zap.NewNop())
		w := &Worker{
			MediaRunner: runner,
			logger:      zap.NewNop(),
		}
		baseCtx := withWorkerMediaRuntime(context.Background(), w)

		wait1, err := runMediaExec(withMediaExecutionLane(baseCtx, media.LaneShared), "outer_exec", func(execCtx context.Context) error {
			nestedWait, nestedErr := runner.Run(execCtx, "inner_runner", func(context.Context) error {
				return nil
			})
			Expect(nestedErr).NotTo(HaveOccurred())
			Expect(nestedWait).To(Equal(time.Duration(0)))
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(wait1).To(BeNumerically("<", 10*time.Millisecond))

		wait2, err := runner.Run(baseCtx, "outer_runner", func(execCtx context.Context) error {
			nestedWait, nestedErr := runMediaExec(execCtx, "inner_exec", func(innerCtx context.Context) error {
				Expect(mediaThreadsLimited(innerCtx)).To(BeTrue())
				return nil
			})
			Expect(nestedErr).NotTo(HaveOccurred())
			Expect(nestedWait).To(Equal(time.Duration(0)))
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(wait2).To(BeNumerically("<", 10*time.Millisecond))
	})

	It("disables serialization and thread limits when MediaCPUSlotsEnabled is false or MediaRunner is disabled", func() {
		disabledFlagWorker := &Worker{
			MediaCPUSlotsEnabled: BoolPtr(false),
			MediaRunner:          media.NewRunner(true, zap.NewNop()),
			logger:               zap.NewNop(),
		}
		disabledRunnerWorker := &Worker{
			MediaCPUSlotsEnabled: BoolPtr(true),
			MediaRunner:          media.NewRunner(false, zap.NewNop()),
			logger:               zap.NewNop(),
		}

		for _, w := range []*Worker{disabledFlagWorker, disabledRunnerWorker} {
			baseCtx := withWorkerMediaRuntime(context.Background(), w)
			bothEntered := make(chan struct{})
			var active atomic.Int32
			var wg sync.WaitGroup
			wg.Add(2)
			for range 2 {
				go func() {
					defer GinkgoRecover()
					defer wg.Done()
					_, err := runMediaExec(baseCtx, "disabled", func(execCtx context.Context) error {
						Expect(mediaThreadsLimited(execCtx)).To(BeFalse())
						if active.Add(1) == 2 {
							close(bothEntered)
						}
						select {
						case <-bothEntered:
						case <-time.After(time.Second):
							Fail("disabled runtime should not serialize concurrent runMediaExec calls")
						}
						return nil
					})
					Expect(err).NotTo(HaveOccurred())
				}()
			}
			wg.Wait()
		}
	})
})
