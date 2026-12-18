package openai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/workfence"
	"go.uber.org/zap"
	"google.golang.org/genai"
)

const (
	ModelGPT6Luna                   = "gpt-6-luna"
	ModelGPT62Astra                 = "gpt-6.2-astra"
	ModelGPT63Astra                 = "gpt-6.3-astra"
	ModelGPT62Sol                   = "gpt-6.2-sol"
	DefaultReasoningEffort          = "medium"
	DefaultFrameGridReasoningEffort = "low"
	defaultFrameGridImageDetail     = "high"
	defaultFrameGridSchemaName      = "frame_grid_response"

	defaultBaseURL         = "https://api.openai.com/v1"
	defaultRequestTimeout  = 3 * time.Minute
	maxResponseBytes       = 4 << 20
	incompleteLogHeadRunes = 240
	incompleteLogTailRunes = 320
)

// Options configures an OpenAI Responses API client.
type Options struct {
	APIKey          string
	BaseURL         string
	HTTPClient      *http.Client
	DefaultModel    string
	ReasoningModel  string
	ReasoningEffort string
}

// Client invokes OpenAI's Responses API for text and inline-image tasks.
type Client struct {
	apiKey          string
	baseURL         string
	httpClient      *http.Client
	logger          *zap.Logger
	defaultModel    string
	reasoningModel  string
	reasoningEffort string
}

// ValidateReasoningEffort checks whether effort is supported by GPT-6.3 Astra.
// Explicitly rejects "none", which Astra does not permit.
func ValidateReasoningEffort(effort string) error {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low", "medium", "high", "xhigh", "max":
		return nil
	default:
		return fmt.Errorf("invalid OPENAI_REASONING_EFFORT %q: must be one of low, medium, high, xhigh, max", effort)
	}
}

// NewClient constructs an OpenAI Responses API client with validated options.
func NewClient(logger *zap.Logger, opts Options) (*Client, error) {
	apiKey := strings.TrimSpace(opts.APIKey)
	if apiKey == "" {
		return nil, errors.New("openai API key is required")
	}
	if logger == nil {
		logger = zap.NewNop()
	}

	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultRequestTimeout}
	}
	wrappedHTTPClient := *httpClient
	wrappedHTTPClient.Transport = workfence.WrapTransport(wrappedHTTPClient.Transport)

	defaultModel := strings.TrimSpace(opts.DefaultModel)
	if defaultModel == "" {
		defaultModel = ModelGPT6Luna
	}

	reasoningModel := strings.TrimSpace(opts.ReasoningModel)
	if reasoningModel == "" {
		reasoningModel = ModelGPT63Astra
	}

	effort := strings.ToLower(strings.TrimSpace(opts.ReasoningEffort))
	if effort == "" {
		effort = DefaultReasoningEffort
	}
	if err := ValidateReasoningEffort(effort); err != nil {
		return nil, err
	}

	return &Client{
		apiKey:          apiKey,
		baseURL:         baseURL,
		httpClient:      &wrappedHTTPClient,
		logger:          logger,
		defaultModel:    defaultModel,
		reasoningModel:  reasoningModel,
		reasoningEffort: effort,
	}, nil
}

// DefaultModel returns the model used for lightweight text and image tasks.
func (c *Client) DefaultModel() string {
	if c == nil {
		return ""
	}
	return c.defaultModel
}

// ReasoningModel returns the model used for heavy-reasoning text synthesis tasks.
func (c *Client) ReasoningModel() string {
	if c == nil {
		return ""
	}
	return c.reasoningModel
}

func isReasoningModel(model string) bool {
	norm := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(norm, "astra") || strings.Contains(norm, "sol")
}

// ParseText sends a text prompt using the configured default model (gpt-6-luna).
func (c *Client) ParseText(ctx context.Context, prompt string) (string, *gemini.TokenUsage, error) {
	if c == nil {
		return "", nil, errors.New("openai client is nil")
	}
	c.logger.Info("Parsing text with OpenAI",
		zap.String("model", c.defaultModel),
		zap.Int("prompt_length", len(prompt)))

	text, usage, err := c.createResponse(ctx, c.defaultModel, false, []inputContent{
		{Type: "input_text", Text: prompt},
	})
	if err != nil {
		return "", usage, fmt.Errorf("failed to parse text: %w", err)
	}
	c.logger.Info("OpenAI text parsed", zap.String("model", usageModelOr(usage, c.defaultModel)), zap.Int("response_length", len(text)))
	return text, usage, nil
}

// ParseTextReasoning sends a text prompt using the configured heavy-reasoning model (gpt-6.3-astra).
func (c *Client) ParseTextReasoning(ctx context.Context, prompt string) (string, *gemini.TokenUsage, error) {
	if c == nil {
		return "", nil, errors.New("openai client is nil")
	}
	c.logger.Info("Parsing text with OpenAI reasoning model",
		zap.String("model", c.reasoningModel),
		zap.String("reasoning_effort", c.reasoningEffort),
		zap.Int("prompt_length", len(prompt)))

	text, usage, err := c.createResponse(ctx, c.reasoningModel, true, []inputContent{
		{Type: "input_text", Text: prompt},
	})
	if err != nil {
		return "", usage, fmt.Errorf("failed to parse reasoning text: %w", err)
	}
	c.logger.Info("OpenAI reasoning text parsed", zap.String("model", usageModelOr(usage, c.reasoningModel)), zap.Int("response_length", len(text)))
	return text, usage, nil
}

// ParseImage analyzes an inline JPEG/PNG image with the configured default model (gpt-6-luna).
func (c *Client) ParseImage(ctx context.Context, imageBytes []byte, mimeType string, prompt string) (string, *gemini.TokenUsage, error) {
	if c == nil {
		return "", nil, errors.New("openai client is nil")
	}
	if len(imageBytes) == 0 {
		return "", nil, errors.New("image bytes are required")
	}
	resolvedMIME := strings.TrimSpace(mimeType)
	if resolvedMIME == "" {
		resolvedMIME = gemini.DetectImageMIME(imageBytes)
	}
	if resolvedMIME == "" {
		resolvedMIME = "image/jpeg"
	}

	c.logger.Info("Parsing image with OpenAI",
		zap.String("model", c.defaultModel),
		zap.Int("image_bytes", len(imageBytes)),
		zap.String("mime_type", resolvedMIME))

	dataURL := "data:" + resolvedMIME + ";base64," + base64.StdEncoding.EncodeToString(imageBytes)
	text, usage, err := c.createResponse(ctx, c.defaultModel, false, []inputContent{
		{Type: "input_image", ImageURL: dataURL},
		{Type: "input_text", Text: prompt},
	})
	if err != nil {
		return "", usage, fmt.Errorf("failed to parse image: %w", err)
	}
	c.logger.Info("OpenAI image parsed", zap.String("model", usageModelOr(usage, c.defaultModel)), zap.Int("response_length", len(text)))
	return text, usage, nil
}

const maxPromptCacheKeyLen = 64

type promptCacheKeyContextKey struct{}

// WithPromptCacheKey attaches a normalized OpenAI prompt_cache_key hint to ctx.
// Blank keys leave ctx unchanged.
func WithPromptCacheKey(ctx context.Context, key string) context.Context {
	normalized := normalizePromptCacheKey(key)
	if normalized == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, promptCacheKeyContextKey{}, normalized)
}

// PromptCacheKeyFromContext returns the normalized prompt_cache_key attached to ctx, or "".
func PromptCacheKeyFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if key, ok := ctx.Value(promptCacheKeyContextKey{}).(string); ok {
		return normalizePromptCacheKey(key)
	}
	return ""
}

// BuildPromptCacheKey constructs a deterministic <= 64-char OpenAI prompt_cache_key
// scoped to a workflow stage and session ID. Returns "" when sessionID is blank.
func BuildPromptCacheKey(scope, sessionID string) string {
	cleanScope := strings.TrimSpace(scope)
	cleanSession := strings.TrimSpace(sessionID)
	if cleanSession == "" {
		return ""
	}
	if cleanScope == "" {
		return normalizePromptCacheKey(cleanSession)
	}
	return normalizePromptCacheKey(cleanScope + ":" + cleanSession)
}

func normalizePromptCacheKey(key string) string {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) <= maxPromptCacheKeyLen {
		return trimmed
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])
}

// FrameGridOptions configures multi-image Frame-Grid inference via OpenAI's Responses API.
type FrameGridOptions struct {
	Model           string
	ReasoningEffort string
	ImageDetail     string        // default "high"
	ResponseSchema  *genai.Schema // optional; converted via ConvertGenAISchemaToOpenAI
	SchemaName      string        // default "frame_grid_response"
	MaxOutputTokens int32         // optional; maps to max_output_tokens when > 0
	PromptCacheKey  string        // optional; maps to prompt_cache_key (capped at 64 chars)
	DeveloperPrompt string        // optional; stable >=1024-token prefix sent as role:"developer" with explicit cache breakpoint
}

// AnalyzeFrameGrids analyzes one or more stitched contact-sheet or reference images
// with OpenAI's Responses API, enforcing detail level and optional strict JSON Schema.
func (c *Client) AnalyzeFrameGrids(ctx context.Context, images [][]byte, mimeType, prompt string, opts FrameGridOptions) (string, *gemini.TokenUsage, error) {
	if c == nil {
		return "", nil, errors.New("openai client is nil")
	}
	if len(images) == 0 {
		return "", nil, errors.New("at least one frame grid image is required")
	}

	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = ModelGPT62Sol
	}

	detail := strings.ToLower(strings.TrimSpace(opts.ImageDetail))
	if detail == "" {
		detail = defaultFrameGridImageDetail
	}

	effort := strings.ToLower(strings.TrimSpace(opts.ReasoningEffort))
	if effort == "" {
		effort = DefaultFrameGridReasoningEffort
	}
	if err := ValidateReasoningEffort(effort); err != nil {
		return "", nil, err
	}

	schemaName := strings.TrimSpace(opts.SchemaName)
	if schemaName == "" {
		schemaName = defaultFrameGridSchemaName
	}

	var textFmt *textParam
	if opts.ResponseSchema != nil {
		converted, err := ConvertGenAISchemaToOpenAI(opts.ResponseSchema)
		if err != nil {
			return "", nil, fmt.Errorf("convert response schema for OpenAI: %w", err)
		}
		textFmt = &textParam{
			Format: &textFormatParam{
				Type:   "json_schema",
				Name:   schemaName,
				Strict: true,
				Schema: converted,
			},
		}
	}

	devPrompt := strings.TrimSpace(opts.DeveloperPrompt)
	contents := make([]inputContent, 0, len(images)+1)
	if devPrompt == "" || strings.TrimSpace(prompt) != "" {
		contents = append(contents, inputContent{Type: "input_text", Text: prompt})
	}
	totalBytes := 0
	for i, imgBytes := range images {
		if len(imgBytes) == 0 {
			return "", nil, fmt.Errorf("frame grid image at index %d is empty", i)
		}
		resolvedMIME := strings.TrimSpace(mimeType)
		if resolvedMIME == "" {
			resolvedMIME = gemini.DetectImageMIME(imgBytes)
		}
		if resolvedMIME == "" {
			resolvedMIME = "image/jpeg"
		}
		dataURL := "data:" + resolvedMIME + ";base64," + base64.StdEncoding.EncodeToString(imgBytes)
		contents = append(contents, inputContent{
			Type:     "input_image",
			ImageURL: dataURL,
			Detail:   detail,
		})
		totalBytes += len(imgBytes)
	}

	var inputMessages []inputMessage
	var cacheOpts *promptCacheOptions
	if devPrompt != "" {
		inputMessages = []inputMessage{
			{
				Role: "developer",
				Content: []inputContent{{
					Type:                  "input_text",
					Text:                  devPrompt,
					PromptCacheBreakpoint: &promptCacheBreakpoint{Mode: "explicit"},
				}},
			},
			{
				Role:    "user",
				Content: contents,
			},
		}
		cacheOpts = &promptCacheOptions{Mode: "explicit"}
	} else {
		inputMessages = []inputMessage{{
			Role:    "user",
			Content: contents,
		}}
	}

	cacheKey := normalizePromptCacheKey(opts.PromptCacheKey)
	if cacheKey == "" {
		cacheKey = PromptCacheKeyFromContext(ctx)
	}

	c.logger.Info("Analyzing frame grids with OpenAI",
		zap.String("model", model),
		zap.String("image_detail", detail),
		zap.Int("image_count", len(images)),
		zap.Int("total_image_bytes", totalBytes),
		zap.Bool("has_schema", textFmt != nil),
		zap.String("prompt_cache_key", cacheKey),
		zap.Bool("explicit_cache", devPrompt != ""),
		zap.Int("developer_prompt_chars", len(devPrompt)))

	text, usage, cacheWriteTokens, err := c.createResponseWithOptions(
		ctx,
		model,
		false,
		effort,
		inputMessages,
		textFmt,
		opts.MaxOutputTokens,
		cacheKey,
		cacheOpts,
	)
	if err != nil {
		return "", usage, fmt.Errorf("failed to analyze frame grids: %w", err)
	}
	var cachedTokens int64
	if usage != nil && usage.Details != nil && usage.Details.Cached != nil {
		cachedTokens = *usage.Details.Cached
	}
	c.logger.Info("OpenAI frame grids analyzed",
		zap.String("model", usageModelOr(usage, model)),
		zap.Int("image_count", len(images)),
		zap.Int("response_length", len(text)),
		zap.String("prompt_cache_key", cacheKey),
		zap.Bool("explicit_cache", devPrompt != ""),
		zap.Int64("cached_tokens", cachedTokens),
		zap.Int64("cache_write_tokens", cacheWriteTokens))
	return text, usage, nil
}

func usageModelOr(usage *gemini.TokenUsage, fallback string) string {
	if usage != nil && strings.TrimSpace(usage.Model) != "" {
		return usage.Model
	}
	return fallback
}

type promptCacheOptions struct {
	Mode string `json:"mode,omitempty"`
}

type promptCacheBreakpoint struct {
	Mode string `json:"mode,omitempty"`
}

type responsesRequest struct {
	Model              string              `json:"model"`
	Reasoning          *reasoningParam     `json:"reasoning,omitempty"`
	Input              []inputMessage      `json:"input"`
	Text               *textParam          `json:"text,omitempty"`
	MaxOutputTokens    int32               `json:"max_output_tokens,omitempty"`
	PromptCacheKey     string              `json:"prompt_cache_key,omitempty"`
	PromptCacheOptions *promptCacheOptions `json:"prompt_cache_options,omitempty"`
}

type textParam struct {
	Format *textFormatParam `json:"format,omitempty"`
}

type textFormatParam struct {
	Type   string         `json:"type"`
	Name   string         `json:"name"`
	Strict bool           `json:"strict"`
	Schema map[string]any `json:"schema"`
}

type reasoningParam struct {
	Effort string `json:"effort"`
}

type inputMessage struct {
	Role    string         `json:"role"`
	Content []inputContent `json:"content"`
}

type inputContent struct {
	Type                  string                 `json:"type"`
	Text                  string                 `json:"text,omitempty"`
	ImageURL              string                 `json:"image_url,omitempty"`
	Detail                string                 `json:"detail,omitempty"`
	PromptCacheBreakpoint *promptCacheBreakpoint `json:"prompt_cache_breakpoint,omitempty"`
}

type responsesReply struct {
	ID                string `json:"id"`
	Model             string `json:"model"`
	Status            string `json:"status"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	OutputText string `json:"output_text"`
	Output     []struct {
		Type    string `json:"type"`
		Phase   string `json:"phase,omitempty"`
		Status  string `json:"status,omitempty"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
	Usage *responsesUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}

type responsesUsage struct {
	InputTokens        int64 `json:"input_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	TotalTokens        int64 `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (c *Client) createResponse(ctx context.Context, model string, useReasoning bool, contents []inputContent) (string, *gemini.TokenUsage, error) {
	text, usage, _, err := c.createResponseWithOptions(ctx, model, useReasoning, "", []inputMessage{{
		Role:    "user",
		Content: contents,
	}}, nil, 0, "", nil)
	return text, usage, err
}

func (c *Client) createResponseWithOptions(
	ctx context.Context,
	model string,
	useReasoning bool,
	effortOverride string,
	inputMessages []inputMessage,
	textFmt *textParam,
	maxOutputTokens int32,
	promptCacheKey string,
	promptCacheOpts *promptCacheOptions,
) (string, *gemini.TokenUsage, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, 0, err
	}
	resolvedCacheKey := normalizePromptCacheKey(promptCacheKey)
	if resolvedCacheKey == "" {
		resolvedCacheKey = PromptCacheKeyFromContext(ctx)
	}
	reqBody := responsesRequest{
		Model:              model,
		Input:              inputMessages,
		Text:               textFmt,
		PromptCacheKey:     resolvedCacheKey,
		PromptCacheOptions: promptCacheOpts,
	}
	if maxOutputTokens > 0 {
		reqBody.MaxOutputTokens = maxOutputTokens
	}
	appliedEffort := ""
	if useReasoning || isReasoningModel(model) {
		effort := c.reasoningEffort
		if trimmed := strings.ToLower(strings.TrimSpace(effortOverride)); trimmed != "" {
			effort = trimmed
		}
		appliedEffort = effort
		reqBody.Reasoning = &reasoningParam{Effort: effort}
	}
	schemaName := ""
	if textFmt != nil && textFmt.Format != nil {
		schemaName = strings.TrimSpace(textFmt.Format.Name)
	}

	encoded, err := json.Marshal(reqBody)
	if err != nil {
		return "", nil, 0, fmt.Errorf("encode openai request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/responses", bytes.NewReader(encoded))
	if err != nil {
		return "", nil, 0, fmt.Errorf("build openai request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")

	startedAt := time.Now()
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", nil, 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", nil, 0, fmt.Errorf("read openai response: %w", err)
	}

	var reply responsesReply
	unmarshalErr := json.Unmarshal(body, &reply)

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		errMsg := strings.TrimSpace(string(body))
		if unmarshalErr == nil && reply.Error != nil && strings.TrimSpace(reply.Error.Message) != "" {
			errMsg = reply.Error.Message
		}
		if errMsg == "" {
			errMsg = http.StatusText(resp.StatusCode)
		}
		retryAfter, _ := parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now())
		return "", nil, 0, &gemini.RetryAfterError{
			Err:        fmt.Errorf("openai API error (%d): %s", resp.StatusCode, errMsg),
			RetryAfter: retryAfter,
			StatusCode: resp.StatusCode,
		}
	}
	if unmarshalErr != nil {
		return "", nil, 0, fmt.Errorf("decode openai response: %w", unmarshalErr)
	}

	usedModel := strings.TrimSpace(reply.Model)
	if usedModel == "" {
		usedModel = model
	}
	usage := tokenUsageFromReply(reply.Usage, usedModel)
	var cacheWriteTokens int64
	if reply.Usage != nil && reply.Usage.InputTokensDetails != nil {
		cacheWriteTokens = reply.Usage.InputTokensDetails.CacheWriteTokens
	}

	if status := strings.ToLower(strings.TrimSpace(reply.Status)); status != "" && status != "completed" {
		reason := ""
		if reply.IncompleteDetails != nil && strings.TrimSpace(reply.IncompleteDetails.Reason) != "" {
			reason = reply.IncompleteDetails.Reason
		} else if reply.Error != nil && strings.TrimSpace(reply.Error.Message) != "" {
			reason = reply.Error.Message
		}
		c.logNonCompletedResponse(&reply, usedModel, status, reason, schemaName, appliedEffort, maxOutputTokens, time.Since(startedAt))
		if reason != "" {
			return "", usage, cacheWriteTokens, fmt.Errorf("openai response not completed (status=%s, reason=%s)", status, reason)
		}
		return "", usage, cacheWriteTokens, fmt.Errorf("openai response not completed (status=%s)", status)
	}

	text := extractOutputText(&reply)
	if text == "" {
		return "", usage, cacheWriteTokens, errors.New("no content from openai response")
	}
	return text, usage, cacheWriteTokens, nil
}

func extractOutputText(reply *responsesReply) string {
	if reply == nil {
		return ""
	}
	if len(reply.Output) == 0 {
		return reply.OutputText
	}
	var (
		finalAnswer     strings.Builder
		defaultMessages strings.Builder
		hasFinalAnswer  bool
	)
	for _, item := range reply.Output {
		itemType := strings.ToLower(strings.TrimSpace(item.Type))
		if itemType != "" && itemType != "message" {
			continue
		}
		phase := strings.ToLower(strings.TrimSpace(item.Phase))
		if phase != "" && phase != "final_answer" {
			continue
		}
		for _, part := range item.Content {
			partType := strings.ToLower(strings.TrimSpace(part.Type))
			if partType != "" && partType != "output_text" && partType != "text" {
				continue
			}
			if phase == "final_answer" {
				hasFinalAnswer = true
				finalAnswer.WriteString(part.Text)
			} else {
				defaultMessages.WriteString(part.Text)
			}
		}
	}
	if hasFinalAnswer {
		return finalAnswer.String()
	}
	return defaultMessages.String()
}

func summarizeIncompleteOutput(reply *responsesReply) (partialRunes int, head, tail string, outputItems []string) {
	if reply == nil {
		return 0, "", "", nil
	}
	outputItems = make([]string, 0, len(reply.Output))
	var allItemTexts strings.Builder
	for _, item := range reply.Output {
		desc := strings.TrimSpace(item.Type)
		if phase := strings.TrimSpace(item.Phase); phase != "" {
			desc += ":" + phase
		}
		if st := strings.TrimSpace(item.Status); st != "" {
			desc += ":" + st
		}
		if desc != "" {
			outputItems = append(outputItems, desc)
		}
		for _, part := range item.Content {
			if part.Text != "" {
				if allItemTexts.Len() > 0 {
					allItemTexts.WriteByte('\n')
				}
				allItemTexts.WriteString(part.Text)
			}
		}
	}

	partial := extractOutputText(reply)
	if partial == "" && reply.OutputText != "" {
		partial = reply.OutputText
	}
	if partial == "" {
		partial = allItemTexts.String()
	}

	runes := []rune(partial)
	partialRunes = len(runes)
	if partialRunes <= incompleteLogHeadRunes {
		return partialRunes, partial, "", outputItems
	}
	head = string(runes[:incompleteLogHeadRunes]) + "..."
	if partialRunes <= incompleteLogTailRunes {
		tail = partial
	} else {
		tail = "..." + string(runes[partialRunes-incompleteLogTailRunes:])
	}
	return partialRunes, head, tail, outputItems
}

func (c *Client) logNonCompletedResponse(
	reply *responsesReply,
	model, status, reason, schemaName, reasoningEffort string,
	maxOutputTokens int32,
	elapsed time.Duration,
) {
	if c == nil || c.logger == nil || reply == nil {
		return
	}
	partialRunes, head, tail, outputItems := summarizeIncompleteOutput(reply)
	fields := []zap.Field{
		zap.String("response_id", strings.TrimSpace(reply.ID)),
		zap.String("model", model),
		zap.String("status", status),
		zap.String("reason", reason),
		zap.String("schema_name", schemaName),
		zap.String("reasoning_effort", reasoningEffort),
		zap.Int32("max_output_tokens", maxOutputTokens),
		zap.Int64("elapsed_ms", elapsed.Milliseconds()),
	}
	if reply.Usage != nil {
		var reasoningTokens int64
		if reply.Usage.OutputTokensDetails != nil {
			reasoningTokens = reply.Usage.OutputTokensDetails.ReasoningTokens
		}
		fields = append(fields,
			zap.Int64("input_tokens", reply.Usage.InputTokens),
			zap.Int64("output_tokens", reply.Usage.OutputTokens),
			zap.Int64("reasoning_tokens", reasoningTokens),
			zap.Int64("total_tokens", reply.Usage.TotalTokens),
		)
	}
	fields = append(fields,
		zap.Strings("output_items", outputItems),
		zap.Int("partial_text_runes", partialRunes),
		zap.String("output_head", head),
		zap.String("output_tail", tail),
	)
	c.logger.Warn("OpenAI response not completed", fields...)
}

// tokenUsageFromReply converts OpenAI Responses usage into gemini.TokenUsage without
// double-counting reasoning_tokens: cost.CalculateSessionCost bills CandidateTokens + ThinkingTokens,
// while OpenAI's output_tokens already includes output_tokens_details.reasoning_tokens.
func tokenUsageFromReply(raw *responsesUsage, model string) *gemini.TokenUsage {
	if raw == nil {
		return nil
	}
	input := raw.InputTokens
	total := raw.TotalTokens
	var reasoning int64
	if raw.OutputTokensDetails != nil {
		reasoning = raw.OutputTokensDetails.ReasoningTokens
	}
	visibleOutput := raw.OutputTokens - reasoning
	if visibleOutput < 0 {
		visibleOutput = 0
	}
	if total == 0 && (input > 0 || raw.OutputTokens > 0) {
		total = input + raw.OutputTokens
	}
	details := &gemini.ComparisonUsage{
		Input:  &input,
		Output: &visibleOutput,
		Total:  &total,
	}
	if reasoning > 0 {
		details.Thinking = &reasoning
	}
	if raw.InputTokensDetails != nil && raw.InputTokensDetails.CachedTokens > 0 {
		cached := raw.InputTokensDetails.CachedTokens
		details.Cached = &cached
	}
	return gemini.UsageFromComparisonWithThoughts(details, model, "")
}

func parseRetryAfterHeader(raw string, now time.Time) (time.Duration, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(trimmed, 64); err == nil {
		if secs > 0 {
			return time.Duration(secs * float64(time.Second)), true
		}
		return 0, false
	}
	if parsed, err := http.ParseTime(trimmed); err == nil {
		if delay := parsed.Sub(now); delay > 0 {
			return delay, true
		}
	}
	return 0, false
}
