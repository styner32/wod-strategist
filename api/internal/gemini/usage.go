package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"google.golang.org/genai"
)

const (
	frontier4MaxOutputTokens = int32(32768)
	frontier4RequestTimeout  = 20 * time.Minute
)

// generateContent retains only usage metadata for accounting, including empty or
// rejected responses. The recorder is per request; headers and keys never persist.
func (c *Client) generateContent(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, *TokenUsage, error) {
	frontier4 := isGemini4FrontierModel(model)
	gemini4 := isGemini4Model(model)
	if frontier4 {
		// v1.71 does not support long-decode continuation. Bound one request and
		// reject truncated output rather than passing it to downstream parsers.
		bounded := genai.GenerateContentConfig{}
		if config != nil {
			bounded = *config
		}
		bounded.MaxOutputTokens = frontier4MaxOutputTokens
		if bounded.ThinkingConfig == nil {
			bounded.ThinkingConfig = c.thinkingConfigForModel(model)
		} else {
			thinking := *bounded.ThinkingConfig
			thinking.ThinkingBudget = nil
			if c != nil && c.includeThoughts {
				thinking.IncludeThoughts = true
			}
			bounded.ThinkingConfig = &thinking
		}
		config = &bounded
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, frontier4RequestTimeout)
		defer cancel()
	} else {
		needStripBudget := gemini4 && config != nil && config.ThinkingConfig != nil && config.ThinkingConfig.ThinkingBudget != nil
		needThoughts := c != nil && c.includeThoughts && supportsThinking(model) && (config == nil || config.ThinkingConfig == nil || !config.ThinkingConfig.IncludeThoughts)
		if needStripBudget || needThoughts {
			cfgCopy := genai.GenerateContentConfig{}
			if config != nil {
				cfgCopy = *config
			}
			var thinking genai.ThinkingConfig
			if cfgCopy.ThinkingConfig != nil {
				thinking = *cfgCopy.ThinkingConfig
			}
			if gemini4 {
				thinking.ThinkingBudget = nil
			}
			if c != nil && c.includeThoughts && supportsThinking(model) {
				thinking.IncludeThoughts = true
			}
			if thinking.ThinkingLevel == "" && thinking.ThinkingBudget == nil && !thinking.IncludeThoughts {
				cfgCopy.ThinkingConfig = nil
			} else {
				cfgCopy.ThinkingConfig = &thinking
			}
			config = &cfgCopy
		}
	}
	schema := ResponseSchemaFromContext(ctx)
	maxTokens := MaxOutputTokensFromContext(ctx)
	if schema != nil || maxTokens > 0 {
		cfgCopy := genai.GenerateContentConfig{}
		if config != nil {
			cfgCopy = *config
		}
		if schema != nil {
			cfgCopy.ResponseMIMEType = "application/json"
			cfgCopy.ResponseSchema = schema
		}
		if maxTokens > 0 {
			cfgCopy.MaxOutputTokens = maxTokens
		}
		config = &cfgCopy
	}
	captured := &VideoModeResult{}
	retryCapture := &retryAfterCapture{}
	reqCtx := context.WithValue(context.WithValue(ctx, comparisonKey{}, captured), retryAfterContextKey{}, retryCapture)
	resp, err := c.client.Models.GenerateContent(reqCtx, model, contents, config)
	if err != nil && (retryCapture.retryAfter > 0 || retryCapture.statusCode > 0) {
		err = &RetryAfterError{
			Err:        err,
			RetryAfter: retryCapture.retryAfter,
			StatusCode: retryCapture.statusCode,
		}
	}
	var envelope struct {
		Usage             *ComparisonUsage `json:"usageMetadata"`
		ContinuationToken string           `json:"continuationToken"`
		Candidates        []struct {
			Content struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	_ = json.Unmarshal(captured.Response, &envelope)
	var thoughts strings.Builder
	if len(envelope.Candidates) > 0 {
		for _, p := range envelope.Candidates[0].Content.Parts {
			if p.Thought {
				thoughts.WriteString(p.Text)
			}
		}
	}
	usage := UsageFromComparisonWithThoughts(envelope.Usage, model, thoughts.String())
	if err == nil {
		if frontier4 && envelope.ContinuationToken != "" {
			return nil, usage, fmt.Errorf("%s output is incomplete: continuation is required", model)
		}
		if (frontier4 || schema != nil || maxTokens > 0) && resp != nil {
			for _, candidate := range resp.Candidates {
				if candidate != nil && candidate.FinishReason == genai.FinishReasonMaxTokens {
					return nil, usage, fmt.Errorf("%s output is incomplete: MAX_TOKENS", model)
				}
			}
		}
	}
	return resp, usage, err
}

// UsageFromComparisonWithThoughts attaches an optional thought summary (`json:"-"`)
// alongside token usage metadata without exposing thought text in JSON payloads.
// Preserves missing counters rather than inventing zeros.
func UsageFromComparisonWithThoughts(details *ComparisonUsage, model, thoughtSummary string) *TokenUsage {
	usage := &TokenUsage{Model: model, Details: details, ThoughtSummary: thoughtSummary}
	if details != nil {
		if details.Input != nil {
			usage.PromptTokens = int32(*details.Input)
		}
		if details.Output != nil {
			usage.CandidateTokens = int32(*details.Output)
		}
		if details.Total != nil {
			usage.TotalTokens = int32(*details.Total)
		}
	}
	return usage
}
