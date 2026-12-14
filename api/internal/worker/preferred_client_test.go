package worker

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/openai"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/workfence"
	"go.uber.org/zap"
)

const (
	preferredTestOpenAIBase  = "https://api.openai.com/v1"
	preferredTestGeminiBase  = "https://generativelanguage.googleapis.com"
	preferredTestGeminiPath  = "/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent"
	preferredTestOpenAIKey   = "sk-test"
	preferredTestGeminiKey   = "test-api-key"
)

func newPreferredTestClients() (*openai.Client, *testhelpers.MockTransport, *gemini.Client, *testhelpers.MockTransport) {
	oaTransport := testhelpers.NewMockTransport()
	oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
		APIKey:     preferredTestOpenAIKey,
		HTTPClient: &http.Client{Transport: oaTransport},
	})
	Expect(err).NotTo(HaveOccurred())

	gemTransport := testhelpers.NewMockTransport()
	gemClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
		APIKey:     preferredTestGeminiKey,
		BaseURL:    preferredTestGeminiBase,
		HTTPClient: &http.Client{Transport: gemTransport},
	})
	Expect(err).NotTo(HaveOccurred())

	return oaClient, oaTransport, gemClient, gemTransport
}

func mockOpenAISuccess(transport *testhelpers.MockTransport, model, text string) {
	transport.New(preferredTestOpenAIBase).
		Post("/v1/responses").
		MatchBodyContains(`"model":"` + model + `"`).
		Reply(http.StatusOK).
		JSON(map[string]any{
			"model":       model,
			"status":      "completed",
			"output_text": text,
			"usage": map[string]any{
				"input_tokens":  10,
				"output_tokens": 5,
				"total_tokens":  15,
			},
		})
}

func mockGeminiTextSuccess(transport *testhelpers.MockTransport, text string) {
	transport.New(preferredTestGeminiBase).
		Post(preferredTestGeminiPath).
		Reply(http.StatusOK).
		JSON(map[string]any{
			"candidates": []map[string]any{{
				"content": map[string]any{
					"parts": []map[string]any{{"text": text}},
				},
			}},
		})
}

var _ = Describe("Validate", func() {
	It("requires a non-nil worker, GeminiClient, and StorageClient", func() {
		storageClient, err := testhelpers.NewStorageClient("test-bucket", testhelpers.NewMockTransport())
		Expect(err).NotTo(HaveOccurred())
		_, _, gemClient, _ := newPreferredTestClients()

		var nilWorker *Worker
		Expect(nilWorker.Validate()).To(HaveOccurred())
		Expect((&Worker{}).Validate()).To(HaveOccurred())
		Expect((&Worker{GeminiClient: gemClient}).Validate()).To(HaveOccurred())
		Expect((&Worker{StorageClient: storageClient}).Validate()).To(HaveOccurred())

		w := &Worker{
			GeminiClient:  gemClient,
			StorageClient: storageClient,
		}
		Expect(w.Validate()).To(Succeed())
	})
})

var _ = Describe("callTextClient", func() {
	It("prefers OpenAI when PreferredClient is openai and routes Luna vs Astra", func() {
		oa, oaTransport, gc, gemTransport := newPreferredTestClients()
		mockOpenAISuccess(oaTransport, openai.ModelGPT6Luna, "luna-out")
		mockOpenAISuccess(oaTransport, openai.ModelGPT62Astra, "astra-out")

		w := &Worker{
			GeminiClient:    gc,
			OpenAIClient:    oa,
			PreferredClient: "openai",
			logger:          zap.NewNop(),
		}

		out, usage, err := w.parseText(context.Background(), "light")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("luna-out"))
		Expect(usage.Model).To(Equal(openai.ModelGPT6Luna))

		out, usage, err = w.parseTextReasoning(context.Background(), "heavy")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("astra-out"))
		Expect(usage.Model).To(Equal(openai.ModelGPT62Astra))

		Expect(oaTransport.Verify()).To(Succeed())
		Expect(gemTransport.Requests()).To(BeEmpty())
	})

	It("falls back from OpenAI to Gemini on upstream errors unless cancelled", func() {
		oa, oaTransport, gc, gemTransport := newPreferredTestClients()
		oaTransport.New(preferredTestOpenAIBase).
			Post("/v1/responses").
			Reply(http.StatusInternalServerError).
			JSON(map[string]any{"error": map[string]any{"message": "openai quota exceeded"}})
		mockGeminiTextSuccess(gemTransport, "gemini-fallback")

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
		Expect(oaTransport.Verify()).To(Succeed())
		Expect(gemTransport.Verify()).To(Succeed())
		oaBeforeCancel := len(oaTransport.Requests())
		gemBeforeCancel := len(gemTransport.Requests())

		// Session work cancellation must not trigger Gemini fallback.
		fencedCtx := workfence.WithGuard(context.Background(), func(context.Context) error {
			return db.ErrSessionWorkCancelled
		})
		_, _, err = w.parseTextReasoning(fencedCtx, "cancelled-session")
		Expect(err).To(MatchError(db.ErrSessionWorkCancelled))
		Expect(oaTransport.Requests()).To(HaveLen(oaBeforeCancel))
		Expect(gemTransport.Requests()).To(HaveLen(gemBeforeCancel))

		// Context cancellation must not trigger Gemini fallback.
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err = w.parseText(cancelledCtx, "cancelled-ctx")
		Expect(err).To(HaveOccurred())
		Expect(oaTransport.Requests()).To(HaveLen(oaBeforeCancel))
		Expect(gemTransport.Requests()).To(HaveLen(gemBeforeCancel))
	})

	It("prefers Gemini when PreferredClient is gemini or unset and falls back to OpenAI", func() {
		oa, oaTransport, gc, gemTransport := newPreferredTestClients()
		mockGeminiTextSuccess(gemTransport, "gemini-primary")
		gemTransport.New(preferredTestGeminiBase).
			Post(preferredTestGeminiPath).
			Reply(http.StatusInternalServerError).
			JSON(map[string]any{"error": map[string]any{"message": "gemini unavailable"}})
		mockOpenAISuccess(oaTransport, openai.ModelGPT62Astra, "astra-fallback")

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
		Expect(oaTransport.Requests()).To(BeEmpty())

		out, usage, err = w.parseTextReasoning(context.Background(), "heavy-fallback")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("astra-fallback"))
		Expect(usage.Model).To(Equal(openai.ModelGPT62Astra))
		Expect(gemTransport.Verify()).To(Succeed())
		Expect(oaTransport.Verify()).To(Succeed())
	})

	It("uses Gemini directly when PreferredClient is openai without an OpenAIClient", func() {
		_, _, gc, gemTransport := newPreferredTestClients()
		mockGeminiTextSuccess(gemTransport, "gemini-only")

		w := &Worker{
			GeminiClient:    gc,
			PreferredClient: "openai",
			logger:          zap.NewNop(),
		}

		out, usage, err := w.parseTextReasoning(context.Background(), "prompt")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("gemini-only"))
		Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
		Expect(gemTransport.Verify()).To(Succeed())
	})

	It("notifies fallback usage observer with primary usage in both routing directions", func() {
		oa, oaTransport, gc, gemTransport := newPreferredTestClients()
		oaTransport.New(preferredTestOpenAIBase).
			Post("/v1/responses").
			MatchBodyContains(`"model":"`+openai.ModelGPT62Astra+`"`).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":  openai.ModelGPT62Astra,
				"status": "incomplete",
				"incomplete_details": map[string]any{
					"reason": "max_output_tokens",
				},
				"usage": map[string]any{
					"input_tokens":  500,
					"output_tokens": 400,
					"total_tokens":  900,
				},
			})
		gemTransport.New(preferredTestGeminiBase).
			Post(preferredTestGeminiPath).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"parts": []map[string]any{{"text": "gemini-fallback"}},
					},
				}},
				"usageMetadata": map[string]any{
					"promptTokenCount":     80,
					"candidatesTokenCount": 40,
					"totalTokenCount":      120,
				},
			})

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
		Expect(recorded[0].Model).To(Equal(openai.ModelGPT62Astra))
		Expect(recorded[0].TotalTokens).To(Equal(int32(900)))

		// Reverse direction: Gemini primary fails with usage, falls back to OpenAI.
		w.PreferredClient = "gemini"
		gemTransport.New(preferredTestGeminiBase).
			Post(preferredTestGeminiPath).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"candidates": []map[string]any{},
				"usageMetadata": map[string]any{
					"promptTokenCount":     200,
					"candidatesTokenCount": 133,
					"totalTokenCount":      333,
				},
			})
		mockOpenAISuccess(oaTransport, openai.ModelGPT62Astra, "astra-fallback")
		recorded = nil

		out, usage, err = w.parseTextReasoning(context.Background(), "prompt", func(u *gemini.TokenUsage) {
			recorded = append(recorded, u)
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("astra-fallback"))
		Expect(usage.Model).To(Equal(openai.ModelGPT62Astra))
		Expect(recorded).To(HaveLen(1))
		Expect(recorded[0].Model).To(Equal(gemini.ModelHydrogen4))
		Expect(recorded[0].TotalTokens).To(Equal(int32(333)))
		Expect(oaTransport.Verify()).To(Succeed())
		Expect(gemTransport.Verify()).To(Succeed())
	})
})
