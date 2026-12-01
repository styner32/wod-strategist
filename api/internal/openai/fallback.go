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

type fallbackTextParser struct {
	primary      *Client
	useReasoning bool
	fallback     TextParser
	logger       *zap.Logger
}

// NewFallbackTextParser routes ParseText calls to OpenAI first (Astra when useReasoning is true,
// Luna otherwise) and transparently falls back to fallback on non-cancelled errors.
func NewFallbackTextParser(primary *Client, useReasoning bool, fallback TextParser, logger *zap.Logger) TextParser {
	if logger == nil {
		logger = zap.NewNop()
	}
	if primary == nil {
		return fallback
	}
	return &fallbackTextParser{
		primary:      primary,
		useReasoning: useReasoning,
		fallback:     fallback,
		logger:       logger,
	}
}

func (p *fallbackTextParser) ParseText(ctx context.Context, prompt string) (string, *gemini.TokenUsage, error) {
	var (
		text  string
		usage *gemini.TokenUsage
		err   error
	)
	if p.useReasoning {
		text, usage, err = p.primary.ParseTextReasoning(ctx, prompt)
	} else {
		text, usage, err = p.primary.ParseText(ctx, prompt)
	}
	if err == nil {
		return text, usage, nil
	}
	if ctx.Err() != nil || p.fallback == nil {
		return text, usage, err
	}
	p.logger.Warn("OpenAI text parsing failed, falling back to Gemini", zap.Error(err))
	return p.fallback.ParseText(ctx, prompt)
}

type fallbackImageParser struct {
	primary  *Client
	fallback ImageParser
	logger   *zap.Logger
}

// NewFallbackImageParser routes ParseImage calls to OpenAI first (gpt-6-luna)
// and transparently falls back to fallback on non-cancelled errors.
func NewFallbackImageParser(primary *Client, fallback ImageParser, logger *zap.Logger) ImageParser {
	if logger == nil {
		logger = zap.NewNop()
	}
	if primary == nil {
		return fallback
	}
	return &fallbackImageParser{
		primary:  primary,
		fallback: fallback,
		logger:   logger,
	}
}

func (p *fallbackImageParser) ParseImage(ctx context.Context, imageBytes []byte, mimeType string, prompt string) (string, *gemini.TokenUsage, error) {
	text, usage, err := p.primary.ParseImage(ctx, imageBytes, mimeType, prompt)
	if err == nil {
		return text, usage, nil
	}
	if ctx.Err() != nil || p.fallback == nil {
		return text, usage, err
	}
	p.logger.Warn("OpenAI image parsing failed, falling back to Gemini", zap.Error(err))
	return p.fallback.ParseImage(ctx, imageBytes, mimeType, prompt)
}
