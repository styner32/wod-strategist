package openai

import (
	"context"

	"github.com/wod-strategist/api/internal/gemini"
	"go.uber.org/zap"
)

// TextParser matches controllers.TextParser for synchronous text generation.
type TextParser interface {
	ParseText(ctx context.Context, prompt string) (string, *gemini.TokenUsage, error)
}

// ImageParser matches controllers.ImageParser for synchronous inline image analysis.
type ImageParser interface {
	ParseImage(ctx context.Context, imageBytes []byte, mimeType string, prompt string) (string, *gemini.TokenUsage, error)
}

type routedTextParser struct {
	openai       *Client
	useReasoning bool
	gemini       TextParser
	preferOpenAI bool
	logger       *zap.Logger
}

// NewRoutedTextParser routes ParseText calls to OpenAI first when preferOpenAI is
// true and openaiClient is non-nil (Astra when useReasoning is true, Luna otherwise),
// or to Gemini first otherwise, automatically falling back to the alternate provider
// on non-cancelled errors. Returns nil if both clients are nil.
func NewRoutedTextParser(openaiClient *Client, useReasoning bool, geminiClient TextParser, preferOpenAI bool, logger *zap.Logger) TextParser {
	if openaiClient == nil && geminiClient == nil {
		return nil
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &routedTextParser{
		openai:       openaiClient,
		useReasoning: useReasoning,
		gemini:       geminiClient,
		preferOpenAI: preferOpenAI,
		logger:       logger,
	}
}

func (p *routedTextParser) callOpenAI(ctx context.Context, prompt string) (string, *gemini.TokenUsage, error) {
	if p.useReasoning {
		return p.openai.ParseTextReasoning(ctx, prompt)
	}
	return p.openai.ParseText(ctx, prompt)
}

func (p *routedTextParser) ParseText(ctx context.Context, prompt string) (string, *gemini.TokenUsage, error) {
	if p.preferOpenAI && p.openai != nil || p.gemini == nil {
		text, usage, err := p.callOpenAI(ctx, prompt)
		if err == nil || ctx.Err() != nil || p.gemini == nil {
			return text, usage, err
		}
		p.logger.Warn("OpenAI text parsing failed, falling back to Gemini", zap.Error(err))
		return p.gemini.ParseText(ctx, prompt)
	}

	text, usage, err := p.gemini.ParseText(ctx, prompt)
	if err == nil || ctx.Err() != nil || p.openai == nil {
		return text, usage, err
	}
	p.logger.Warn("Gemini text parsing failed, falling back to OpenAI", zap.Error(err))
	return p.callOpenAI(ctx, prompt)
}

type routedImageParser struct {
	openai       *Client
	gemini       ImageParser
	preferOpenAI bool
	logger       *zap.Logger
}

// NewRoutedImageParser routes ParseImage calls to OpenAI (gpt-6-luna) first when
// preferOpenAI is true and openaiClient is non-nil, or to Gemini first otherwise,
// automatically falling back on non-cancelled errors. Returns nil if both clients are nil.
func NewRoutedImageParser(openaiClient *Client, geminiClient ImageParser, preferOpenAI bool, logger *zap.Logger) ImageParser {
	if openaiClient == nil && geminiClient == nil {
		return nil
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	return &routedImageParser{
		openai:       openaiClient,
		gemini:       geminiClient,
		preferOpenAI: preferOpenAI,
		logger:       logger,
	}
}

func (p *routedImageParser) ParseImage(ctx context.Context, imageBytes []byte, mimeType string, prompt string) (string, *gemini.TokenUsage, error) {
	if p.preferOpenAI && p.openai != nil || p.gemini == nil {
		text, usage, err := p.openai.ParseImage(ctx, imageBytes, mimeType, prompt)
		if err == nil || ctx.Err() != nil || p.gemini == nil {
			return text, usage, err
		}
		p.logger.Warn("OpenAI image parsing failed, falling back to Gemini", zap.Error(err))
		return p.gemini.ParseImage(ctx, imageBytes, mimeType, prompt)
	}

	text, usage, err := p.gemini.ParseImage(ctx, imageBytes, mimeType, prompt)
	if err == nil || ctx.Err() != nil || p.openai == nil {
		return text, usage, err
	}
	p.logger.Warn("Gemini image parsing failed, falling back to OpenAI", zap.Error(err))
	return p.openai.ParseImage(ctx, imageBytes, mimeType, prompt)
}
