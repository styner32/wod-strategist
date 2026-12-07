package workfence_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/workfence"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

var _ = Describe("workfence", func() {
	var (
		errFenced = errors.New("session work cancelled")
		calls     atomic.Int32
	)

	makeClient := func(rt http.RoundTripper) *http.Client {
		calls.Store(0)
		if rt == nil {
			rt = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("payload-bytes")),
				}, nil
			})
		}
		return &http.Client{Transport: workfence.WrapTransport(rt)}
	}

	It("passes requests through unchanged when no guard is attached", func() {
		client := makeClient(nil)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://example.test/ok", nil)
		Expect(err).NotTo(HaveOccurred())

		resp, err := client.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()

		Expect(calls.Load()).To(Equal(int32(1)))
		body, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(body)).To(Equal("payload-bytes"))
	})

	It("evaluates the guard before forwarding and blocks detached WithoutCancel follow-ups", func() {
		var allow atomic.Bool
		allow.Store(true)

		client := makeClient(nil)
		ctx := workfence.WithGuard(context.Background(), func(context.Context) error {
			if !allow.Load() {
				return errFenced
			}
			return nil
		})
		Expect(workfence.HasGuard(ctx)).To(BeTrue())

		req1, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/first", nil)
		Expect(err).NotTo(HaveOccurred())
		resp1, err := client.Do(req1)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp1.Body.Close()).To(Succeed())
		Expect(calls.Load()).To(Equal(int32(1)))

		allow.Store(false)

		req2, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/blocked", nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = client.Do(req2)
		Expect(errors.Is(err, errFenced)).To(BeTrue())

		detached := context.WithoutCancel(ctx)
		req3, err := http.NewRequestWithContext(detached, http.MethodGet, "https://example.test/detached", nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = client.Do(req3)
		Expect(errors.Is(err, errFenced)).To(BeTrue())

		Expect(calls.Load()).To(Equal(int32(1)))
	})

	It("bypasses the guard when AllowCleanup is applied", func() {
		client := makeClient(nil)
		ctx := workfence.WithGuard(context.Background(), func(context.Context) error {
			return errFenced
		})

		cleanupCtx := workfence.AllowCleanup(ctx)
		Expect(workfence.Check(cleanupCtx)).To(Succeed())

		req, err := http.NewRequestWithContext(cleanupCtx, http.MethodDelete, "https://example.test/cleanup", nil)
		Expect(err).NotTo(HaveOccurred())
		resp, err := client.Do(req)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Body.Close()).To(Succeed())
		Expect(calls.Load()).To(Equal(int32(1)))
	})

	It("aborts mid-stream response reads with ctx.Err when guarded context is cancelled", func() {
		client := makeClient(nil)
		ctx, cancel := context.WithCancel(workfence.WithGuard(context.Background(), func(context.Context) error {
			return nil
		}))

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/stream", nil)
		Expect(err).NotTo(HaveOccurred())
		resp, err := client.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer resp.Body.Close()

		buf := make([]byte, 7)
		n, err := io.ReadFull(resp.Body, buf)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(buf[:n])).To(Equal("payload"))

		cancel()
		n, err = resp.Body.Read(buf)
		Expect(n).To(Equal(0))
		Expect(errors.Is(err, context.Canceled)).To(BeTrue())
	})

	It("is idempotent when WrapTransport wraps an already-wrapped transport", func() {
		var guardCalls atomic.Int32
		base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("ok")),
			}, nil
		})
		calls.Store(0)

		wrappedTwice := workfence.WrapTransport(workfence.WrapTransport(base))
		client := &http.Client{Transport: wrappedTwice}
		ctx := workfence.WithGuard(context.Background(), func(context.Context) error {
			guardCalls.Add(1)
			return nil
		})

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/once", nil)
		Expect(err).NotTo(HaveOccurred())
		resp, err := client.Do(req)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Body.Close()).To(Succeed())

		Expect(guardCalls.Load()).To(Equal(int32(1)))
		Expect(calls.Load()).To(Equal(int32(1)))
	})
})
