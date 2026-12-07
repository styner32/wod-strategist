package gemini

import (
	"context"

	"google.golang.org/genai"
)

type responseSchemaContextKey struct{}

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
