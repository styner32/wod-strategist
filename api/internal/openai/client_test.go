package openai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
)

type stubTextParser struct {
	text  string
	usage *gemini.TokenUsage
	err   error
	calls int
}

func (s *stubTextParser) ParseText(context.Context, string) (string, *gemini.TokenUsage, error) {
	s.calls++
	return s.text, s.usage, s.err
}

type stubImageParser struct {
	text  string
	usage *gemini.TokenUsage
	err   error
	calls int
}

func (s *stubImageParser) ParseImage(context.Context, []byte, string, string) (string, *gemini.TokenUsage, error) {
	s.calls++
	return s.text, s.usage, s.err
}

var _ = Describe("NewClient", func() {
	It("applies gpt-6-luna default, gpt-6.2-astra reasoning, and rejects missing key or reasoning effort none", func() {
		_, err := NewClient(nil, Options{})
		Expect(err).To(HaveOccurred())

		_, err = NewClient(nil, Options{APIKey: "sk-test", ReasoningEffort: "none"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("OPENAI_REASONING_EFFORT"))

		c, err := NewClient(nil, Options{APIKey: "sk-test"})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.DefaultModel()).To(Equal(ModelGPT6Luna))
		Expect(c.ReasoningModel()).To(Equal(ModelGPT62Astra))
		Expect(c.reasoningEffort).To(Equal(DefaultReasoningEffort))
	})
})

var _ = Describe("ParseText", func() {
	const baseURL = "https://openai.example.test/v1"

	It("calls Responses API with gpt-6-luna without reasoning param and records cached usage", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			MatchHeader("Authorization", "Bearer sk-test").
			MatchHeader("Content-Type", "application/json").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model": ModelGPT6Luna,
				"output": []map[string]any{{
					"type": "message",
					"content": []map[string]any{{
						"type": "output_text",
						"text": `{"ok":true}`,
					}},
				}},
				"usage": map[string]any{
					"input_tokens":  120,
					"output_tokens": 35,
					"total_tokens":  155,
					"input_tokens_details": map[string]any{
						"cached_tokens": 40,
					},
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		text, usage, err := client.ParseText(context.Background(), "normalize wod")
		Expect(err).NotTo(HaveOccurred())
		Expect(text).To(Equal(`{"ok":true}`))
		Expect(usage).NotTo(BeNil())
		Expect(usage.Model).To(Equal(ModelGPT6Luna))
		Expect(usage.PromptTokens).To(Equal(int32(120)))
		Expect(usage.CandidateTokens).To(Equal(int32(35)))
		Expect(usage.TotalTokens).To(Equal(int32(155)))
		Expect(usage.Details.Cached).To(HaveValue(Equal(int64(40))))
		Expect(usage.Details.Thinking).To(BeNil())

		var sent map[string]any
		Expect(json.Unmarshal(transport.Requests()[0].Body, &sent)).To(Succeed())
		Expect(sent["model"]).To(Equal(ModelGPT6Luna))
		Expect(sent).NotTo(HaveKey("reasoning"))
		Expect(transport.Verify()).To(Succeed())
	})

	It("returns measured usage on empty output and RetryAfterError on HTTP 429", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model": ModelGPT6Luna,
				"usage": map[string]any{
					"input_tokens":  15,
					"output_tokens": 0,
					"total_tokens":  15,
				},
			})
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusTooManyRequests).
			Header("Retry-After", "12").
			JSON(map[string]any{
				"error": map[string]any{
					"message": "rate limit exceeded",
					"type":    "rate_limit_error",
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		_, usage, err := client.ParseText(context.Background(), "empty")
		Expect(err).To(HaveOccurred())
		Expect(usage).NotTo(BeNil())
		Expect(usage.TotalTokens).To(Equal(int32(15)))

		_, errUsage, err429 := client.ParseText(context.Background(), "limited")
		Expect(err429).To(HaveOccurred())
		Expect(errUsage).To(BeNil())
		status, hasStatus := gemini.HTTPStatusCode(err429)
		Expect(hasStatus).To(BeTrue())
		Expect(status).To(Equal(http.StatusTooManyRequests))
		delay, hasDelay := gemini.RetryAfterDuration(err429)
		Expect(hasDelay).To(BeTrue())
		Expect(delay).To(Equal(12 * time.Second))
		Expect(transport.Verify()).To(Succeed())
	})
})

var _ = Describe("ParseTextReasoning", func() {
	const baseURL = "https://openai.example.test/v1"

	It("sends gpt-6.2-astra with reasoning effort and subtracts reasoning_tokens from CandidateTokens", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":       ModelGPT62Astra,
				"output_text": `{"form":88}`,
				"usage": map[string]any{
					"input_tokens":  1000,
					"output_tokens": 500,
					"total_tokens":  1500,
					"output_tokens_details": map[string]any{
						"reasoning_tokens": 300,
					},
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:          "sk-test",
			BaseURL:         baseURL,
			ReasoningEffort: "high",
			HTTPClient:      &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		text, usage, err := client.ParseTextReasoning(context.Background(), "evaluate workout")
		Expect(err).NotTo(HaveOccurred())
		Expect(text).To(Equal(`{"form":88}`))
		Expect(usage).NotTo(BeNil())
		Expect(usage.Model).To(Equal(ModelGPT62Astra))
		Expect(usage.PromptTokens).To(Equal(int32(1000)))
		Expect(usage.CandidateTokens).To(Equal(int32(200)))
		Expect(usage.TotalTokens).To(Equal(int32(1500)))
		Expect(usage.Details.Thinking).To(HaveValue(Equal(int64(300))))

		var sent map[string]any
		Expect(json.Unmarshal(transport.Requests()[0].Body, &sent)).To(Succeed())
		Expect(sent["model"]).To(Equal(ModelGPT62Astra))
		Expect(sent["reasoning"]).To(Equal(map[string]any{"effort": "high"}))
		Expect(transport.Verify()).To(Succeed())
	})
})

var _ = Describe("ParseImage", func() {
	const baseURL = "https://openai.example.test/v1"

	It("encodes image bytes as base64 data URL using gpt-6-luna", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":       ModelGPT6Luna,
				"output_text": "```workout\n{\"raw_text\":\"Fran\"}\n```",
				"usage": map[string]any{
					"input_tokens":  640,
					"output_tokens": 25,
					"total_tokens":  665,
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		img := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}
		out, usage, err := client.ParseImage(context.Background(), img, "", "parse whiteboard")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("Fran"))
		Expect(usage.TotalTokens).To(Equal(int32(665)))

		var sent struct {
			Model string `json:"model"`
			Input []struct {
				Content []struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					ImageURL string `json:"image_url"`
				} `json:"content"`
			} `json:"input"`
		}
		Expect(json.Unmarshal(transport.Requests()[0].Body, &sent)).To(Succeed())
		Expect(sent.Model).To(Equal(ModelGPT6Luna))
		Expect(sent.Input).To(HaveLen(1))
		Expect(sent.Input[0].Content).To(HaveLen(2))
		Expect(sent.Input[0].Content[0].Type).To(Equal("input_image"))
		Expect(sent.Input[0].Content[0].ImageURL).To(Equal("data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img)))
		Expect(sent.Input[0].Content[1].Type).To(Equal("input_text"))
		Expect(sent.Input[0].Content[1].Text).To(Equal("parse whiteboard"))
		Expect(transport.Verify()).To(Succeed())
	})
})

var _ = Describe("Responses API completion status", func() {
	const baseURL = "https://openai.example.test/v1"

	It("rejects incomplete and failed statuses while preserving measured usage", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":  ModelGPT62Astra,
				"status": "incomplete",
				"incomplete_details": map[string]any{
					"reason": "max_output_tokens",
				},
				"output_text": `{"partial":`,
				"usage": map[string]any{
					"input_tokens":  400,
					"output_tokens": 120,
					"total_tokens":  520,
				},
			})
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":  ModelGPT6Luna,
				"status": "failed",
				"error": map[string]any{
					"message": "upstream processing error",
				},
				"output_text": "partial",
				"usage": map[string]any{
					"input_tokens":  50,
					"output_tokens": 10,
					"total_tokens":  60,
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		text, usage, err := client.ParseTextReasoning(context.Background(), "truncated")
		Expect(err).To(MatchError(ContainSubstring("status=incomplete, reason=max_output_tokens")))
		Expect(text).To(BeEmpty())
		Expect(usage).NotTo(BeNil())
		Expect(usage.TotalTokens).To(Equal(int32(520)))

		_, usage2, err := client.ParseText(context.Background(), "failed status")
		Expect(err).To(MatchError(ContainSubstring("status=failed, reason=upstream processing error")))
		Expect(usage2).NotTo(BeNil())
		Expect(usage2.TotalTokens).To(Equal(int32(60)))
		Expect(transport.Verify()).To(Succeed())
	})

	It("extracts only final_answer message text and ignores reasoning and commentary items", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":       ModelGPT62Astra,
				"status":      "completed",
				"output_text": "Checking observations...{\"form\":88}",
				"output": []map[string]any{
					{
						"type": "reasoning",
						"content": []map[string]any{{
							"type": "text",
							"text": "internal reasoning notes",
						}},
					},
					{
						"type":  "message",
						"phase": "commentary",
						"content": []map[string]any{{
							"type": "output_text",
							"text": "Checking observations...",
						}},
					},
					{
						"type":  "message",
						"phase": "final_answer",
						"content": []map[string]any{{
							"type": "output_text",
							"text": `{"form":88}`,
						}},
					},
				},
				"usage": map[string]any{
					"input_tokens":  200,
					"output_tokens": 50,
					"total_tokens":  250,
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		text, usage, err := client.ParseTextReasoning(context.Background(), "evaluate workout")
		Expect(err).NotTo(HaveOccurred())
		Expect(text).To(Equal(`{"form":88}`))
		Expect(usage).NotTo(BeNil())
		Expect(usage.TotalTokens).To(Equal(int32(250)))
		Expect(transport.Verify()).To(Succeed())
	})

	It("returns an error with preserved usage when output contains only commentary without a final_answer", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":       ModelGPT62Astra,
				"status":      "completed",
				"output_text": "Still working...",
				"output": []map[string]any{{
					"type":  "message",
					"phase": "commentary",
					"content": []map[string]any{{
						"type": "output_text",
						"text": "Still working...",
					}},
				}},
				"usage": map[string]any{
					"input_tokens":  300,
					"output_tokens": 40,
					"total_tokens":  340,
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		text, usage, err := client.ParseTextReasoning(context.Background(), "evaluate workout")
		Expect(err).To(MatchError(ContainSubstring("no content from openai response")))
		Expect(text).To(BeEmpty())
		Expect(usage).NotTo(BeNil())
		Expect(usage.PromptTokens).To(Equal(int32(300)))
		Expect(transport.Verify()).To(Succeed())
	})
})

var _ = Describe("NewRoutedTextParser", func() {
	const baseURL = "https://openai.example.test/v1"

	It("returns nil when both clients are nil", func() {
		Expect(NewRoutedTextParser(nil, true, nil, true, zap.NewNop())).To(BeNil())
	})

	It("prefers OpenAI when preferOpenAI is true and falls back to Gemini unless cancelled", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusTooManyRequests).
			JSON(map[string]any{"error": map[string]any{"message": "insufficient_quota"}})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		fallback := &stubTextParser{
			text:  "gemini fallback output",
			usage: &gemini.TokenUsage{Model: gemini.ModelHydrogen4, TotalTokens: 42},
		}
		parser := NewRoutedTextParser(client, true, fallback, true, zap.NewNop())

		out, usage, err := parser.ParseText(context.Background(), "strategy")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("gemini fallback output"))
		Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
		Expect(fallback.calls).To(Equal(1))

		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err = parser.ParseText(cancelledCtx, "strategy")
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, context.Canceled)).To(BeTrue())
		Expect(fallback.calls).To(Equal(1))
		Expect(transport.Verify()).To(Succeed())
	})

	It("prefers Gemini when preferOpenAI is false and falls back to OpenAI on error", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":       ModelGPT62Astra,
				"output_text": "openai fallback output",
				"usage": map[string]any{
					"input_tokens":  10,
					"output_tokens": 5,
					"total_tokens":  15,
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		geminiPrimary := &stubTextParser{
			text:  "gemini primary output",
			usage: &gemini.TokenUsage{Model: gemini.ModelHydrogen4},
		}
		parser := NewRoutedTextParser(client, true, geminiPrimary, false, zap.NewNop())

		out, _, err := parser.ParseText(context.Background(), "strategy")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("gemini primary output"))
		Expect(geminiPrimary.calls).To(Equal(1))

		geminiPrimary.err = errors.New("gemini unavailable")
		out, usage, err := parser.ParseText(context.Background(), "strategy")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("openai fallback output"))
		Expect(usage.Model).To(Equal(ModelGPT62Astra))
		Expect(transport.Verify()).To(Succeed())
	})

	It("reports the primary OpenAI usage when falling back after an incomplete response", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":              ModelGPT62Astra,
				"status":             "incomplete",
				"incomplete_details": map[string]any{"reason": "max_output_tokens"},
				"output_text":        "truncated",
				"usage": map[string]any{
					"input_tokens":  1000,
					"output_tokens": 500,
					"total_tokens":  1500,
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		geminiFallback := &stubTextParser{
			text:  "gemini recovered",
			usage: &gemini.TokenUsage{Model: gemini.ModelHydrogen4, TotalTokens: 80},
		}
		parser := NewRoutedTextParser(client, true, geminiFallback, true, zap.NewNop())

		var observed []*gemini.TokenUsage
		ctx := WithFallbackUsageObserver(context.Background(), func(u *gemini.TokenUsage) {
			observed = append(observed, u)
		})

		out, usage, err := parser.ParseText(ctx, "strategy")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("gemini recovered"))
		Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
		Expect(observed).To(HaveLen(1))
		Expect(observed[0].Model).To(Equal(ModelGPT62Astra))
		Expect(observed[0].TotalTokens).To(Equal(int32(1500)))
		Expect(transport.Verify()).To(Succeed())
	})
})

var _ = Describe("NewRoutedImageParser", func() {
	const baseURL = "https://openai.example.test/v1"

	It("returns nil when both clients are nil", func() {
		Expect(NewRoutedImageParser(nil, nil, true, zap.NewNop())).To(BeNil())
	})

	It("prefers OpenAI when preferOpenAI is true and falls back to Gemini on error", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusInternalServerError).
			JSON(map[string]any{"error": map[string]any{"message": "server error"}})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		fallback := &stubImageParser{
			text:  "gemini image output",
			usage: &gemini.TokenUsage{Model: gemini.ModelHydrogen4, TotalTokens: 88},
		}
		parser := NewRoutedImageParser(client, fallback, true, zap.NewNop())

		out, usage, err := parser.ParseImage(context.Background(), []byte("jpeg-bytes"), "image/jpeg", "parse")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("gemini image output"))
		Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
		Expect(fallback.calls).To(Equal(1))
		Expect(transport.Verify()).To(Succeed())
	})

	It("prefers Gemini when preferOpenAI is false and falls back to OpenAI on error", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":       ModelGPT6Luna,
				"output_text": "openai image output",
				"usage": map[string]any{
					"input_tokens":  20,
					"output_tokens": 10,
					"total_tokens":  30,
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		geminiPrimary := &stubImageParser{err: errors.New("gemini unavailable")}
		parser := NewRoutedImageParser(client, geminiPrimary, false, zap.NewNop())

		out, usage, err := parser.ParseImage(context.Background(), []byte("jpeg-bytes"), "image/jpeg", "parse")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("openai image output"))
		Expect(usage.Model).To(Equal(ModelGPT6Luna))
		Expect(geminiPrimary.calls).To(Equal(1))
		Expect(transport.Verify()).To(Succeed())
	})

	It("reports the primary OpenAI usage when falling back after an incomplete image response", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":       ModelGPT6Luna,
				"status":      "incomplete",
				"output_text": "partial",
				"usage": map[string]any{
					"input_tokens":  300,
					"output_tokens": 20,
					"total_tokens":  320,
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		fallback := &stubImageParser{
			text:  "gemini image recovered",
			usage: &gemini.TokenUsage{Model: gemini.ModelHydrogen4, TotalTokens: 55},
		}
		parser := NewRoutedImageParser(client, fallback, true, zap.NewNop())

		var observed []*gemini.TokenUsage
		ctx := WithFallbackUsageObserver(context.Background(), func(u *gemini.TokenUsage) {
			observed = append(observed, u)
		})

		out, usage, err := parser.ParseImage(ctx, []byte("jpeg-bytes"), "image/jpeg", "parse")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal("gemini image recovered"))
		Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
		Expect(observed).To(HaveLen(1))
		Expect(observed[0].Model).To(Equal(ModelGPT6Luna))
		Expect(observed[0].TotalTokens).To(Equal(int32(320)))
		Expect(transport.Verify()).To(Succeed())
	})
})
