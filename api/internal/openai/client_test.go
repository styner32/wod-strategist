package openai

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/genai"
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
	It("applies gpt-6-luna default, gpt-6.3-astra reasoning, and rejects missing key or reasoning effort none", func() {
		_, err := NewClient(nil, Options{})
		Expect(err).To(HaveOccurred())

		_, err = NewClient(nil, Options{APIKey: "sk-test", ReasoningEffort: "none"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("OPENAI_REASONING_EFFORT"))

		c, err := NewClient(nil, Options{APIKey: "sk-test"})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.DefaultModel()).To(Equal(ModelGPT6Luna))
		Expect(c.ReasoningModel()).To(Equal(ModelGPT63Astra))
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

	It("sends gpt-6.3-astra with reasoning effort and subtracts reasoning_tokens from CandidateTokens", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":       ModelGPT63Astra,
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
		Expect(usage.Model).To(Equal(ModelGPT63Astra))
		Expect(usage.PromptTokens).To(Equal(int32(1000)))
		Expect(usage.CandidateTokens).To(Equal(int32(200)))
		Expect(usage.TotalTokens).To(Equal(int32(1500)))
		Expect(usage.Details.Thinking).To(HaveValue(Equal(int64(300))))

		var sent map[string]any
		Expect(json.Unmarshal(transport.Requests()[0].Body, &sent)).To(Succeed())
		Expect(sent["model"]).To(Equal(ModelGPT63Astra))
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
				"model":  ModelGPT63Astra,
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
				"model":       ModelGPT63Astra,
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
				"model":       ModelGPT63Astra,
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
				"model":       ModelGPT63Astra,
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
		Expect(usage.Model).To(Equal(ModelGPT63Astra))
		Expect(transport.Verify()).To(Succeed())
	})

	It("reports the primary OpenAI usage when falling back after an incomplete response", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":              ModelGPT63Astra,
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
		Expect(observed[0].Model).To(Equal(ModelGPT63Astra))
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

var _ = Describe("ConvertGenAISchemaToOpenAI", func() {
	It("rejects nil, non-object, nullable-root, and empty-property schemas", func() {
		_, err := ConvertGenAISchemaToOpenAI(nil)
		Expect(err).To(HaveOccurred())

		_, err = ConvertGenAISchemaToOpenAI(&genai.Schema{Type: genai.TypeString})
		Expect(err).To(HaveOccurred())

		_, err = ConvertGenAISchemaToOpenAI(&genai.Schema{
			Type:       genai.TypeObject,
			Nullable:   genai.Ptr(true),
			Properties: map[string]*genai.Schema{"ok": {Type: genai.TypeBoolean}},
		})
		Expect(err).To(HaveOccurred())

		_, err = ConvertGenAISchemaToOpenAI(&genai.Schema{
			Type:       genai.TypeObject,
			Properties: map[string]*genai.Schema{},
		})
		Expect(err).To(HaveOccurred())
	})

	It("converts nested objects, arrays, enums, and nullable fields while omitting unsupported keywords", func() {
		src := &genai.Schema{
			Type:             genai.TypeObject,
			PropertyOrdering: []string{"z_count", "a_note", "items"},
			Required:         []string{"z_count"},
			Properties: map[string]*genai.Schema{
				"z_count": {
					Type:    genai.TypeInteger,
					Minimum: genai.Ptr(0.0),
					Maximum: genai.Ptr(100.0),
				},
				"a_note": {
					Type:     genai.TypeString,
					Nullable: genai.Ptr(true),
					Enum:     []string{"tilt", "framing"},
				},
				"items": {
					Type: genai.TypeArray,
					Items: &genai.Schema{
						Type:     genai.TypeObject,
						Nullable: genai.Ptr(true),
						Properties: map[string]*genai.Schema{
							"score": {
								Type:    genai.TypeNumber,
								Minimum: genai.Ptr(0.0),
								Maximum: genai.Ptr(1.0),
							},
						},
					},
				},
			},
		}

		converted, err := ConvertGenAISchemaToOpenAI(src)
		Expect(err).NotTo(HaveOccurred())
		Expect(converted["type"]).To(Equal("object"))
		Expect(converted["additionalProperties"]).To(BeFalse())
		Expect(converted["required"]).To(Equal([]string{"a_note", "items", "z_count"}))
		Expect(converted).NotTo(HaveKey("propertyOrdering"))

		props := converted["properties"].(map[string]any)
		zCount := props["z_count"].(map[string]any)
		Expect(zCount["type"]).To(Equal("integer"))
		Expect(zCount).NotTo(HaveKey("minimum"))
		Expect(zCount).NotTo(HaveKey("maximum"))

		aNote := props["a_note"].(map[string]any)
		Expect(aNote).NotTo(HaveKey("nullable"))
		Expect(aNote["anyOf"]).To(Equal([]any{
			map[string]any{
				"type": "string",
				"enum": []string{"tilt", "framing"},
			},
			map[string]any{"type": "null"},
		}))

		items := props["items"].(map[string]any)
		Expect(items["type"]).To(Equal("array"))
		itemNode := items["items"].(map[string]any)
		itemAnyOf := itemNode["anyOf"].([]any)
		Expect(itemAnyOf).To(HaveLen(2))
		innerObj := itemAnyOf[0].(map[string]any)
		Expect(innerObj["additionalProperties"]).To(BeFalse())
		Expect(innerObj["required"]).To(Equal([]string{"score"}))
		Expect(innerObj["properties"].(map[string]any)["score"]).To(Equal(map[string]any{"type": "number"}))
	})
})

var _ = Describe("AnalyzeFrameGrids", func() {
	const baseURL = "https://openai.example.test/v1"

	It("sends multiple high-detail images, gpt-6.2-sol reasoning effort, max_output_tokens, and strict json_schema", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":       ModelGPT62Sol,
				"status":      "completed",
				"output_text": `{"has_exercise":true,"note":null}`,
				"usage": map[string]any{
					"input_tokens":  2400,
					"output_tokens": 180,
					"total_tokens":  2580,
					"output_tokens_details": map[string]any{
						"reasoning_tokens": 100,
					},
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		schema := &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"has_exercise": {Type: genai.TypeBoolean},
				"note":         {Type: genai.TypeString, Nullable: genai.Ptr(true)},
			},
		}

		img1 := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x01}
		img2 := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x02}
		out, usage, err := client.AnalyzeFrameGrids(
			context.Background(),
			[][]byte{img1, img2},
			"image/jpeg",
			"analyze contact sheets",
			FrameGridOptions{
				Model:           ModelGPT62Sol,
				ReasoningEffort: "low",
				ResponseSchema:  schema,
				SchemaName:      "chunk_test_schema",
				MaxOutputTokens: 4096,
			},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(`{"has_exercise":true,"note":null}`))
		Expect(usage).NotTo(BeNil())
		Expect(usage.Model).To(Equal(ModelGPT62Sol))
		Expect(usage.CandidateTokens).To(Equal(int32(80)))
		Expect(usage.Details.Thinking).To(HaveValue(Equal(int64(100))))

		var sent map[string]any
		Expect(json.Unmarshal(transport.Requests()[0].Body, &sent)).To(Succeed())
		Expect(sent["model"]).To(Equal(ModelGPT62Sol))
		Expect(sent["reasoning"]).To(Equal(map[string]any{"effort": "low"}))
		Expect(sent["max_output_tokens"]).To(Equal(float64(4096)))

		textCfg := sent["text"].(map[string]any)
		fmtCfg := textCfg["format"].(map[string]any)
		Expect(fmtCfg["type"]).To(Equal("json_schema"))
		Expect(fmtCfg["name"]).To(Equal("chunk_test_schema"))
		Expect(fmtCfg["strict"]).To(BeTrue())
		Expect(fmtCfg["schema"]).NotTo(BeNil())

		inputArr := sent["input"].([]any)
		content := inputArr[0].(map[string]any)["content"].([]any)
		Expect(content).To(HaveLen(3))
		Expect(content[0]).To(Equal(map[string]any{"type": "input_text", "text": "analyze contact sheets"}))
		firstImg := content[1].(map[string]any)
		secondImg := content[2].(map[string]any)
		Expect(firstImg["type"]).To(Equal("input_image"))
		Expect(firstImg["detail"]).To(Equal("high"))
		Expect(firstImg["image_url"]).To(Equal("data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img1)))
		Expect(secondImg["type"]).To(Equal("input_image"))
		Expect(secondImg["detail"]).To(Equal("high"))
		Expect(secondImg["image_url"]).To(Equal("data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img2)))
		Expect(transport.Verify()).To(Succeed())
	})

	It("omits reasoning parameter when gpt-6-luna is selected", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":       ModelGPT6Luna,
				"status":      "completed",
				"output_text": `{"ok":true}`,
				"usage": map[string]any{
					"input_tokens":  500,
					"output_tokens": 12,
					"total_tokens":  512,
				},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		out, usage, err := client.AnalyzeFrameGrids(
			context.Background(),
			[][]byte{{0xFF, 0xD8, 0xFF, 0xE0}},
			"image/jpeg",
			"light frame check",
			FrameGridOptions{Model: ModelGPT6Luna},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(Equal(`{"ok":true}`))
		Expect(usage.Model).To(Equal(ModelGPT6Luna))

		var sent map[string]any
		Expect(json.Unmarshal(transport.Requests()[0].Body, &sent)).To(Succeed())
		Expect(sent).NotTo(HaveKey("reasoning"))
		Expect(transport.Verify()).To(Succeed())
	})

	It("returns retained usage on incomplete max_output_tokens and RetryAfterError on HTTP 429", func() {
		transport := testhelpers.NewMockTransport()
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"model":              ModelGPT62Sol,
				"status":             "incomplete",
				"incomplete_details": map[string]any{"reason": "max_output_tokens"},
				"output_text":        "{",
				"usage": map[string]any{
					"input_tokens":  1800,
					"output_tokens": 4096,
					"total_tokens":  5896,
				},
			})
		transport.New(baseURL).
			Post("/v1/responses").
			Reply(http.StatusTooManyRequests).
			Header("Retry-After", "9").
			JSON(map[string]any{
				"error": map[string]any{"message": "rate limit exceeded"},
			})

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		_, usage, incErr := client.AnalyzeFrameGrids(
			context.Background(),
			[][]byte{{0xFF, 0xD8, 0xFF, 0xE0}},
			"image/jpeg",
			"prompt",
			FrameGridOptions{Model: ModelGPT62Sol},
		)
		Expect(incErr).To(HaveOccurred())
		Expect(incErr.Error()).To(ContainSubstring("max_output_tokens"))
		Expect(usage).NotTo(BeNil())
		Expect(usage.TotalTokens).To(Equal(int32(5896)))

		_, errUsage, err429 := client.AnalyzeFrameGrids(
			context.Background(),
			[][]byte{{0xFF, 0xD8, 0xFF, 0xE0}},
			"image/jpeg",
			"prompt",
			FrameGridOptions{Model: ModelGPT62Sol},
		)
		Expect(err429).To(HaveOccurred())
		Expect(errUsage).To(BeNil())
		status, ok := gemini.HTTPStatusCode(err429)
		Expect(ok).To(BeTrue())
		Expect(status).To(Equal(http.StatusTooManyRequests))
		delay, hasDelay := gemini.RetryAfterDuration(err429)
		Expect(hasDelay).To(BeTrue())
		Expect(delay).To(Equal(9 * time.Second))
		Expect(transport.Verify()).To(Succeed())
	})
})

var _ = Describe("summarizeIncompleteOutput", func() {
	decodeReply := func(payload map[string]any) *responsesReply {
		raw, err := json.Marshal(payload)
		Expect(err).NotTo(HaveOccurred())
		var reply responsesReply
		Expect(json.Unmarshal(raw, &reply)).To(Succeed())
		return &reply
	}

	It("extracts output item metadata and rune-safe head and tail previews for long Korean output", func() {
		loopUnit := `{"movement":"Double-under","evidence":"줄넘기 반복 점프 관찰"}`
		longPartial := `{"has_exercise":true,"events":[` + strings.Repeat(loopUnit+",", 18) + loopUnit
		reply := decodeReply(map[string]any{
			"id":     "resp_inc_long",
			"status": "incomplete",
			"output": []map[string]any{
				{"type": "reasoning", "content": []map[string]any{}},
				{
					"type":   "message",
					"status": "incomplete",
					"content": []map[string]any{
						{"type": "output_text", "text": longPartial},
					},
				},
			},
		})

		partialRunes, head, tail, outputItems := summarizeIncompleteOutput(reply)
		Expect(outputItems).To(HaveExactElements("reasoning", "message:incomplete"))
		Expect(partialRunes).To(Equal(utf8.RuneCountInString(longPartial)))
		Expect(utf8.ValidString(head)).To(BeTrue())
		Expect(strings.HasSuffix(head, "...")).To(BeTrue())
		Expect(utf8.RuneCountInString(head)).To(Equal(incompleteLogHeadRunes + 3))
		Expect(utf8.ValidString(tail)).To(BeTrue())
		Expect(strings.HasPrefix(tail, "...")).To(BeTrue())
		Expect(utf8.RuneCountInString(tail)).To(Equal(incompleteLogTailRunes + 3))
		Expect(strings.HasSuffix(tail, loopUnit)).To(BeTrue())
	})

	It("returns the full OutputText in head with empty tail when within the head rune budget", func() {
		shortPartial := `{"has_exercise":true,"coaching_feedback":"짧은 부분 응답"}`
		reply := &responsesReply{OutputText: shortPartial}

		partialRunes, head, tail, outputItems := summarizeIncompleteOutput(reply)
		Expect(partialRunes).To(Equal(utf8.RuneCountInString(shortPartial)))
		Expect(head).To(Equal(shortPartial))
		Expect(tail).To(BeEmpty())
		Expect(outputItems).To(BeEmpty())
	})

	It("falls back to non-final commentary item text when final answer text is absent", func() {
		commentaryText := "중간 추론 텍스트"
		reply := decodeReply(map[string]any{
			"status": "incomplete",
			"output": []map[string]any{
				{
					"type":   "message",
					"phase":  "commentary",
					"status": "incomplete",
					"content": []map[string]any{
						{"type": "output_text", "text": commentaryText},
					},
				},
			},
		})

		partialRunes, head, tail, outputItems := summarizeIncompleteOutput(reply)
		Expect(outputItems).To(HaveExactElements("message:commentary:incomplete"))
		Expect(partialRunes).To(Equal(utf8.RuneCountInString(commentaryText)))
		Expect(head).To(Equal(commentaryText))
		Expect(tail).To(BeEmpty())
	})

	It("handles nil replies safely", func() {
		partialRunes, head, tail, outputItems := summarizeIncompleteOutput(nil)
		Expect(partialRunes).To(Equal(0))
		Expect(head).To(BeEmpty())
		Expect(tail).To(BeEmpty())
		Expect(outputItems).To(BeNil())
	})
})

var _ = Describe("prompt_cache_key helpers and propagation", func() {
	It("builds <= 64-char scoped keys and SHA-256 digests overlong keys", func() {
		shortKey := BuildPromptCacheKey("chunk", "WOD-20261217-01MA1S3JY89VEVS3H1K732V7M5")
		Expect(shortKey).To(Equal("chunk:WOD-20261217-01MA1S3JY89VEVS3H1K732V7M5"))
		Expect(len(shortKey)).To(BeNumerically("<=", maxPromptCacheKeyLen))

		Expect(BuildPromptCacheKey("chunk", "   ")).To(BeEmpty())
		Expect(BuildPromptCacheKey("  ", " WOD-123 ")).To(Equal("WOD-123"))

		longSession := strings.Repeat("A", 70)
		raw := "chunk:" + longSession
		wantHash := sha256.Sum256([]byte(raw))
		got := BuildPromptCacheKey("chunk", longSession)
		Expect(got).To(HaveLen(maxPromptCacheKeyLen))
		Expect(got).To(Equal(hex.EncodeToString(wantHash[:])))
	})

	It("stores and reads normalized keys on context while ignoring blanks", func() {
		Expect(PromptCacheKeyFromContext(nil)).To(BeEmpty())
		Expect(PromptCacheKeyFromContext(context.Background())).To(BeEmpty())

		ctx := WithPromptCacheKey(context.Background(), " review:WOD-1 ")
		Expect(PromptCacheKeyFromContext(ctx)).To(Equal("review:WOD-1"))
		Expect(PromptCacheKeyFromContext(WithPromptCacheKey(ctx, "   "))).To(Equal("review:WOD-1"))

		longKey := strings.Repeat("x", 80)
		wantHash := sha256.Sum256([]byte(longKey))
		Expect(PromptCacheKeyFromContext(WithPromptCacheKey(nil, longKey))).To(Equal(hex.EncodeToString(wantHash[:])))
	})

	It("sends prompt_cache_key from options, falls back to context, and omits when empty", func() {
		const testBaseURL = "https://api.openai.test/v1"
		transport := testhelpers.NewMockTransport()
		for i := 0; i < 3; i++ {
			transport.New(testBaseURL).
				Post("/v1/responses").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"model":       ModelGPT62Sol,
					"status":      "completed",
					"output_text": `{"ok":true}`,
					"usage": map[string]any{
						"input_tokens":  1500,
						"output_tokens": 50,
						"total_tokens":  1550,
						"input_tokens_details": map[string]any{
							"cached_tokens": 1024,
						},
					},
				})
		}

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    testBaseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		img := [][]byte{{0xFF, 0xD8, 0xFF, 0xE0}}

		// 1. Omitted when neither option nor context key is provided.
		_, _, err = client.AnalyzeFrameGrids(context.Background(), img, "image/jpeg", "prompt", FrameGridOptions{Model: ModelGPT62Sol})
		Expect(err).NotTo(HaveOccurred())

		// 2. Context fallback when FrameGridOptions.PromptCacheKey is empty.
		ctxWithKey := WithPromptCacheKey(context.Background(), "review:WOD-CTX")
		_, usage, err := client.AnalyzeFrameGrids(ctxWithKey, img, "image/jpeg", "prompt", FrameGridOptions{Model: ModelGPT62Sol})
		Expect(err).NotTo(HaveOccurred())
		Expect(usage).NotTo(BeNil())
		Expect(usage.Details).NotTo(BeNil())
		Expect(usage.Details.Cached).NotTo(BeNil())
		Expect(*usage.Details.Cached).To(Equal(int64(1024)))

		// 3. Explicit option overrides context fallback.
		_, _, err = client.AnalyzeFrameGrids(ctxWithKey, img, "image/jpeg", "prompt", FrameGridOptions{
			Model:          ModelGPT62Sol,
			PromptCacheKey: "chunk:WOD-OPT",
		})
		Expect(err).NotTo(HaveOccurred())

		reqs := transport.Requests()
		Expect(reqs).To(HaveLen(3))

		var body0, body1, body2 map[string]any
		Expect(json.Unmarshal(reqs[0].Body, &body0)).To(Succeed())
		Expect(json.Unmarshal(reqs[1].Body, &body1)).To(Succeed())
		Expect(json.Unmarshal(reqs[2].Body, &body2)).To(Succeed())

		Expect(body0).NotTo(HaveKey("prompt_cache_key"))
		Expect(body1["prompt_cache_key"]).To(Equal("review:WOD-CTX"))
		Expect(body2["prompt_cache_key"]).To(Equal("chunk:WOD-OPT"))
		Expect(transport.Verify()).To(Succeed())
	})

	It("sends developer message with explicit prompt_cache_breakpoint when DeveloperPrompt is set and omits it when empty", func() {
		const testBaseURL = "https://api.openai.test/v1"
		transport := testhelpers.NewMockTransport()
		for i := 0; i < 2; i++ {
			transport.New(testBaseURL).
				Post("/v1/responses").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"model":       ModelGPT62Sol,
					"status":      "completed",
					"output_text": `{"ok":true}`,
					"usage": map[string]any{
						"input_tokens":  4500,
						"output_tokens": 80,
						"total_tokens":  4580,
						"input_tokens_details": map[string]any{
							"cached_tokens":      3500,
							"cache_write_tokens": 3600,
						},
					},
				})
		}

		client, err := NewClient(zap.NewNop(), Options{
			APIKey:     "sk-test",
			BaseURL:    testBaseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		img := [][]byte{{0xFF, 0xD8, 0xFF, 0xE0}}

		_, usageExplicit, err := client.AnalyzeFrameGrids(
			context.Background(),
			img,
			"image/jpeg",
			"## Dynamic Chunk\nHR: 165 bpm",
			FrameGridOptions{
				Model:           ModelGPT62Sol,
				PromptCacheKey:  "chunk:WOD-EXP",
				DeveloperPrompt: "Static system instructions exceeding 1024 tokens...",
			},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(usageExplicit).NotTo(BeNil())
		Expect(usageExplicit.PromptTokens).To(Equal(int32(4500)))
		Expect(usageExplicit.Details).NotTo(BeNil())
		Expect(usageExplicit.Details.Cached).NotTo(BeNil())
		Expect(*usageExplicit.Details.Cached).To(Equal(int64(3500)))

		_, _, err = client.AnalyzeFrameGrids(
			context.Background(),
			img,
			"image/jpeg",
			"single-turn prompt",
			FrameGridOptions{Model: ModelGPT62Sol},
		)
		Expect(err).NotTo(HaveOccurred())

		reqs := transport.Requests()
		Expect(reqs).To(HaveLen(2))

		var bodyExplicit, bodyPlain map[string]any
		Expect(json.Unmarshal(reqs[0].Body, &bodyExplicit)).To(Succeed())
		Expect(json.Unmarshal(reqs[1].Body, &bodyPlain)).To(Succeed())

		Expect(bodyExplicit["prompt_cache_options"]).To(Equal(map[string]any{"mode": "explicit"}))
		inputExplicit, ok := bodyExplicit["input"].([]any)
		Expect(ok).To(BeTrue())
		Expect(inputExplicit).To(HaveLen(2))

		devMsg := inputExplicit[0].(map[string]any)
		Expect(devMsg["role"]).To(Equal("developer"))
		devContent := devMsg["content"].([]any)
		Expect(devContent).To(HaveLen(1))
		Expect(devContent[0]).To(Equal(map[string]any{
			"type": "input_text",
			"text": "Static system instructions exceeding 1024 tokens...",
			"prompt_cache_breakpoint": map[string]any{
				"mode": "explicit",
			},
		}))

		userMsg := inputExplicit[1].(map[string]any)
		Expect(userMsg["role"]).To(Equal("user"))
		userContent := userMsg["content"].([]any)
		Expect(userContent).To(HaveLen(2))
		Expect(userContent[0].(map[string]any)["type"]).To(Equal("input_text"))
		Expect(userContent[0].(map[string]any)["text"]).To(Equal("## Dynamic Chunk\nHR: 165 bpm"))
		Expect(userContent[0]).NotTo(HaveKey("prompt_cache_breakpoint"))
		Expect(userContent[1].(map[string]any)["type"]).To(Equal("input_image"))

		Expect(bodyPlain).NotTo(HaveKey("prompt_cache_options"))
		inputPlain, ok := bodyPlain["input"].([]any)
		Expect(ok).To(BeTrue())
		Expect(inputPlain).To(HaveLen(1))
		Expect(inputPlain[0].(map[string]any)["role"]).To(Equal("user"))
		Expect(transport.Verify()).To(Succeed())
	})
})
