package gemini

import (
	"context"

	"google.golang.org/genai"
)

type responseSchemaContextKey struct{}
type maxOutputTokensContextKey struct{}

func WithResponseSchema(ctx context.Context, schema *genai.Schema) context.Context {
	if schema == nil {
		return ctx
	}
	return context.WithValue(ctx, responseSchemaContextKey{}, schema)
}

func ResponseSchemaFromContext(ctx context.Context) *genai.Schema {
	if ctx == nil {
		return nil
	}

	if schema, ok := ctx.Value(responseSchemaContextKey{}).(*genai.Schema); ok {
		return schema
	}
	return nil
}

// WithMaxOutputTokens overrides MaxOutputTokens for a single GenerateContent call.
// Non-positive limits are ignored so an existing positive cap is preserved.
func WithMaxOutputTokens(ctx context.Context, maxTokens int32) context.Context {
	if maxTokens <= 0 {
		return ctx
	}
	return context.WithValue(ctx, maxOutputTokensContextKey{}, maxTokens)
}

// MaxOutputTokensFromContext returns the per-call MaxOutputTokens override, or 0 when unset.
func MaxOutputTokensFromContext(ctx context.Context) int32 {
	if ctx == nil {
		return 0
	}

	if maxTokens, ok := ctx.Value(maxOutputTokensContextKey{}).(int32); ok && maxTokens > 0 {
		return maxTokens
	}
	return 0
}
