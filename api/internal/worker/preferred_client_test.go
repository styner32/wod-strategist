package worker

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"go.uber.org/zap"
)

type stubWorkerOpenAIClient struct {
	textOut      string
	textUsage    *gemini.TokenUsage
	textErr      error
	reasoningOut string
	reasoningUse *gemini.TokenUsage
	reasoningErr error
	textCalls    int
	reasonCalls  int
}

func (s *stubWorkerOpenAIClient) ParseText(context.Context, string) (string, *gemini.TokenUsage, error) {
	s.textCalls++
	return s.textOut, s.textUsage, s.textErr
}

func (s *stubWorkerOpenAIClient) ParseTextReasoning(context.Context, string) (string, *gemini.TokenUsage, error) {
	s.reasonCalls++
	return s.reasoningOut, s.reasoningUse, s.reasoningErr
}

type stubWorkerGeminiTextClient struct {
	GeminiClient
	out   string
	usage *gemini.TokenUsage
	err   error
	calls int
}

func (s *stubWorkerGeminiTextClient) ParseText(context.Context, string) (string, *gemini.TokenUsage, error) {
	s.calls++
	return s.out, s.usage, s.err
}

type stubWorkerStorageClient struct {
	StorageClient
}

var _ = Describe("Validate", func() {
	It("requires a non-nil worker, GeminiClient, and StorageClient", func() {
		var nilWorker *Worker
		Expect(nilWorker.Validate()).To(HaveOccurred())
		Expect((&Worker{}).Validate()).To(HaveOccurred())
		Expect((&Worker{GeminiClient: &stubWorkerGeminiTextClient{}}).Validate()).To(HaveOccurred())
		Expect((&Worker{StorageClient: &stubWorkerStorageClient{}}).Validate()).To(HaveOccurred())

		w := &Worker{
			GeminiClient:  &stubWorkerGeminiTextClient{},
			StorageClient: &stubWorkerStorageClient{},
		}
		Expect(w.Validate()).To(Succeed())
	})
})

var _ = Describe("callTextClient", func() {
	It("prefers OpenAI when PreferredClient is openai and routes Luna vs Astra", func() {
		oa := &stubWorkerOpenAIClient{
			textOut:      "luna-out",
			textUsage:    &gemini.TokenUsage{Model: "gpt-6-luna"},
			reasoningOut: "astra-out",
			reasoningUse: &gemini.TokenUsage{Model: "gpt-6.2-astra"},
		}
		gc := &stubWorkerGeminiTextClient{out: "gemini-out"}
		w := &Worker{
			GeminiClient:    gc,
			OpenAIClient:    oa,
			PreferredClient: "openai",
			logger:          zap.NewNop(),
		}

		out, usage, err := w.parseText(context.Background(), "light")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("luna-out"))
		Expect(usage.Model).To(Equal("gpt-6-luna"))
		Expect(oa.textCalls).To(Equal(1))
		Expect(oa.reasonCalls).To(Equal(0))
		Expect(gc.calls).To(Equal(0))

		out, usage, err = w.parseTextReasoning(context.Background(), "heavy")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("astra-out"))
		Expect(usage.Model).To(Equal("gpt-6.2-astra"))
		Expect(oa.reasonCalls).To(Equal(1))
		Expect(gc.calls).To(Equal(0))
	})

	It("falls back from OpenAI to Gemini on upstream errors unless cancelled", func() {
		oa := &stubWorkerOpenAIClient{
			textErr:      errors.New("openai quota exceeded"),
			reasoningErr: db.ErrSessionWorkCancelled,
		}
		gc := &stubWorkerGeminiTextClient{
			out:   "gemini-fallback",
			usage: &gemini.TokenUsage{Model: gemini.ModelHydrogen4},
		}
		w := &Worker{
			GeminiClient:    gc,
			OpenAIClient:    oa,
			PreferredClient: "openai",
			logger:          zap.NewNop(),
		}

		out, usage, err := w.parseText(context.Background(), "fallback-prompt")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("gemini-fallback"))
		Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
		Expect(gc.calls).To(Equal(1))

		// Session work cancellation must not trigger Gemini fallback.
		_, _, err = w.parseTextReasoning(context.Background(), "cancelled-session")
		Expect(err).To(MatchError(db.ErrSessionWorkCancelled))
		Expect(gc.calls).To(Equal(1))

		// Context cancellation must not trigger Gemini fallback.
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err = w.parseText(cancelledCtx, "cancelled-ctx")
		Expect(err).To(HaveOccurred())
		Expect(gc.calls).To(Equal(1))
	})

	It("prefers Gemini when PreferredClient is gemini or unset and falls back to OpenAI", func() {
		oa := &stubWorkerOpenAIClient{
			textOut:      "luna-fallback",
			textUsage:    &gemini.TokenUsage{Model: "gpt-6-luna"},
			reasoningOut: "astra-fallback",
			reasoningUse: &gemini.TokenUsage{Model: "gpt-6.2-astra"},
		}
		gc := &stubWorkerGeminiTextClient{
			out:   "gemini-primary",
			usage: &gemini.TokenUsage{Model: gemini.ModelHydrogen4},
		}
		w := &Worker{
			GeminiClient:    gc,
			OpenAIClient:    oa,
			PreferredClient: "gemini",
			logger:          zap.NewNop(),
		}

		out, usage, err := w.parseText(context.Background(), "prompt")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("gemini-primary"))
		Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
		Expect(gc.calls).To(Equal(1))
		Expect(oa.textCalls).To(Equal(0))

		gc.err = errors.New("gemini unavailable")
		out, usage, err = w.parseTextReasoning(context.Background(), "heavy-fallback")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("astra-fallback"))
		Expect(usage.Model).To(Equal("gpt-6.2-astra"))
		Expect(gc.calls).To(Equal(2))
		Expect(oa.reasonCalls).To(Equal(1))
	})

	It("uses Gemini directly when PreferredClient is openai without an OpenAIClient", func() {
		gc := &stubWorkerGeminiTextClient{
			out:   "gemini-only",
			usage: &gemini.TokenUsage{Model: gemini.ModelHydrogen4},
		}
		w := &Worker{
			GeminiClient:    gc,
			PreferredClient: "openai",
			logger:          zap.NewNop(),
		}

		out, usage, err := w.parseTextReasoning(context.Background(), "prompt")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("gemini-only"))
		Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
		Expect(gc.calls).To(Equal(1))
	})

	It("notifies fallback usage observer with primary usage in both routing directions", func() {
		oa := &stubWorkerOpenAIClient{
			reasoningOut: "astra-fallback",
			reasoningUse: &gemini.TokenUsage{Model: "gpt-6.2-astra", TotalTokens: 900},
			reasoningErr: errors.New("openai incomplete"),
		}
		gc := &stubWorkerGeminiTextClient{
			out:   "gemini-fallback",
			usage: &gemini.TokenUsage{Model: gemini.ModelHydrogen4, TotalTokens: 120},
		}
		w := &Worker{
			GeminiClient:    gc,
			OpenAIClient:    oa,
			PreferredClient: "openai",
			logger:          zap.NewNop(),
		}

		var recorded []*gemini.TokenUsage
		out, usage, err := w.parseTextReasoning(context.Background(), "prompt", func(u *gemini.TokenUsage) {
			recorded = append(recorded, u)
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("gemini-fallback"))
		Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
		Expect(recorded).To(HaveLen(1))
		Expect(recorded[0].Model).To(Equal("gpt-6.2-astra"))
		Expect(recorded[0].TotalTokens).To(Equal(int32(900)))

		// Reverse direction: Gemini primary fails with usage, falls back to OpenAI.
		w.PreferredClient = "gemini"
		gc.err = errors.New("gemini incomplete")
		gc.usage = &gemini.TokenUsage{Model: gemini.ModelHydrogen4, TotalTokens: 333}
		oa.reasoningErr = nil
		recorded = nil

		out, usage, err = w.parseTextReasoning(context.Background(), "prompt", func(u *gemini.TokenUsage) {
			recorded = append(recorded, u)
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("astra-fallback"))
		Expect(usage.Model).To(Equal("gpt-6.2-astra"))
		Expect(recorded).To(HaveLen(1))
		Expect(recorded[0].Model).To(Equal(gemini.ModelHydrogen4))
		Expect(recorded[0].TotalTokens).To(Equal(int32(333)))
	})
})
