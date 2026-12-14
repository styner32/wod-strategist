// Package workfence fences outbound HTTP requests against caller-supplied work
// guards (such as session cancellation) carried on context.Context.
package workfence

import (
	"context"
	"io"
	"net/http"
)

// Guard returns a non-nil error when work for ctx must stop before making an
// outbound request.
type Guard func(ctx context.Context) error

type guardKey struct{}
type cleanupKey struct{}

// WithGuard attaches guard to ctx. The guard survives context.WithoutCancel so
// detached post-cancellation callbacks remain fenced unless AllowCleanup is set.
func WithGuard(ctx context.Context, guard Guard) context.Context {
	if guard == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, guardKey{}, guard)
}

// HasGuard reports whether ctx carries a work guard.
func HasGuard(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	guard, ok := ctx.Value(guardKey{}).(Guard)
	return ok && guard != nil
}

// AllowCleanup marks ctx so work guards are bypassed for cleanup operations
// (such as deleting temporary remote files or cancelling batch jobs).
func AllowCleanup(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, cleanupKey{}, true)
}

// Check evaluates ctx cancellation and any attached Guard (unless AllowCleanup
// was applied to ctx).
func Check(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if allow, _ := ctx.Value(cleanupKey{}).(bool); allow {
		return nil
	}
	if guard, ok := ctx.Value(guardKey{}).(Guard); ok && guard != nil {
		return guard(ctx)
	}
	return nil
}

// WrapTransport wraps base in an idempotent RoundTripper that runs Check(req.Context())
// before forwarding requests and cancels active response reads when guarded.
func WrapTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if _, already := base.(*fenceTransport); already {
		return base
	}
	return &fenceTransport{base: base}
}

type fenceTransport struct {
	base http.RoundTripper
}

func (t *fenceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if err := Check(ctx); err != nil {
		return nil, err
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	if allow, _ := ctx.Value(cleanupKey{}).(bool); !allow && HasGuard(ctx) {
		resp.Body = &ctxReadCloser{ReadCloser: resp.Body, ctx: ctx}
	}
	return resp, nil
}

type ctxReadCloser struct {
	io.ReadCloser
	ctx context.Context
}

func (r *ctxReadCloser) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ReadCloser.Read(p)
}
