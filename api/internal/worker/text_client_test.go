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

type stubWorkerTextClient struct {
	textOut       string
	textUsage     *gemini.TokenUsage
	textErr       error
	reasoningOut  string
	reasoningUse  *gemini.TokenUsage
	reasoningErr  error
	textCalls     int
	reasonCalls   int
}

func (s *stubWorkerTextClient) ParseText(context.Context, string) (string, *gemini.TokenUsage, error) {
	s.textCalls++
	return s.textOut, s.textUsage, s.textErr
}

func (s *stubWorkerTextClient) ParseTextReasoning(context.Context, string) (string, *gemini.TokenUsage, error) {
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

var _ = Describe("callTextClient", func() {
	It("routes parseText to ParseText and parseTextReasoning to ParseTextReasoning when TextClient is configured", func() {
		tc := &stubWorkerTextClient{
			textOut:      "luna-out",
			textUsage:    &gemini.TokenUsage{Model: "gpt-6-luna"},
			reasoningOut: "astra-out",
			reasoningUse: &gemini.TokenUsage{Model: "gpt-6.2-astra"},
		}
		gc := &stubWorkerGeminiTextClient{out: "gemini-out"}
		w := &Worker{
			GeminiClient: gc,
			TextClient:   tc,
			logger:       zap.NewNop(),
		}

		out, usage, err := w.parseText(context.Background(), "light")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("luna-out"))
		Expect(usage.Model).To(Equal("gpt-6-luna"))
		Expect(tc.textCalls).To(Equal(1))
		Expect(tc.reasonCalls).To(Equal(0))
		Expect(gc.calls).To(Equal(0))

		out, usage, err = w.parseTextReasoning(context.Background(), "heavy")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("astra-out"))
		Expect(usage.Model).To(Equal("gpt-6.2-astra"))
		Expect(tc.reasonCalls).To(Equal(1))
		Expect(gc.calls).To(Equal(0))
	})

	It("falls back to GeminiClient.ParseText on OpenAI errors but stops on cancellation", func() {
		tc := &stubWorkerTextClient{
			textErr:      errors.New("openai quota exceeded"),
			reasoningErr: db.ErrSessionWorkCancelled,
		}
		gc := &stubWorkerGeminiTextClient{
			out:   "gemini-fallback",
			usage: &gemini.TokenUsage{Model: gemini.ModelHydrogen4},
		}
		w := &Worker{
			GeminiClient: gc,
			TextClient:   tc,
			logger:       zap.NewNop(),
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

	It("uses GeminiClient directly when TextClient is nil and checks hasTextClient", func() {
		Expect((&Worker{}).hasTextClient()).To(BeFalse())

		gc := &stubWorkerGeminiTextClient{
			out:   "gemini-only",
			usage: &gemini.TokenUsage{Model: gemini.ModelHydrogen4},
		}
		w := &Worker{GeminiClient: gc, logger: zap.NewNop()}
		Expect(w.hasTextClient()).To(BeTrue())

		out, usage, err := w.parseTextReasoning(context.Background(), "prompt")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("gemini-only"))
		Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
		Expect(gc.calls).To(Equal(1))
	})
})
