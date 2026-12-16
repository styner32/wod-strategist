package openai

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"google.golang.org/genai"
)

// ConvertGenAISchemaToOpenAI converts a Gemini *genai.Schema into a strict
// OpenAI Responses API JSON Schema map (`strict: true`).
// Gemini-only or strict-unsupported keywords (propertyOrdering, minimum,
// maximum, nullable) are omitted; nullable nodes are represented via anyOf
// with {"type": "null"}, and every object sets additionalProperties: false
// with required listing all property keys deterministically.
func ConvertGenAISchemaToOpenAI(s *genai.Schema) (map[string]any, error) {
	if s == nil {
		return nil, errors.New("schema is required")
	}
	if s.Type != genai.TypeObject {
		return nil, fmt.Errorf("root schema must be an object, got %q", s.Type)
	}
	if s.Nullable != nil && *s.Nullable {
		return nil, errors.New("root schema cannot be nullable for OpenAI strict JSON Schema")
	}
	return convertSchemaNode(s)
}

func convertSchemaNode(s *genai.Schema) (map[string]any, error) {
	if s == nil {
		return nil, errors.New("schema node is nil")
	}

	var node map[string]any
	switch {
	case len(s.AnyOf) > 0 && s.Type == "":
		branches := make([]any, 0, len(s.AnyOf)+1)
		for i, sub := range s.AnyOf {
			conv, err := convertSchemaNode(sub)
			if err != nil {
				return nil, fmt.Errorf("anyOf[%d]: %w", i, err)
			}
			branches = append(branches, conv)
		}
		if s.Nullable != nil && *s.Nullable {
			branches = append(branches, map[string]any{"type": "null"})
		}
		node = map[string]any{"anyOf": branches}
		if desc := strings.TrimSpace(s.Description); desc != "" {
			node["description"] = desc
		}
		return node, nil

	case s.Type == genai.TypeObject:
		if len(s.Properties) == 0 {
			return nil, errors.New("object schema must declare at least one property for strict OpenAI JSON Schema")
		}
		keys := make([]string, 0, len(s.Properties))
		for k := range s.Properties {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		props := make(map[string]any, len(keys))
		for _, k := range keys {
			conv, err := convertSchemaNode(s.Properties[k])
			if err != nil {
				return nil, fmt.Errorf("property %q: %w", k, err)
			}
			props[k] = conv
		}
		node = map[string]any{
			"type":                 "object",
			"properties":           props,
			"required":             keys,
			"additionalProperties": false,
		}

	case s.Type == genai.TypeArray:
		if s.Items == nil {
			return nil, errors.New("array schema requires items")
		}
		itemNode, err := convertSchemaNode(s.Items)
		if err != nil {
			return nil, fmt.Errorf("items: %w", err)
		}
		node = map[string]any{
			"type":  "array",
			"items": itemNode,
		}

	case s.Type == genai.TypeString:
		node = map[string]any{"type": "string"}
	case s.Type == genai.TypeInteger:
		node = map[string]any{"type": "integer"}
	case s.Type == genai.TypeNumber:
		node = map[string]any{"type": "number"}
	case s.Type == genai.TypeBoolean:
		node = map[string]any{"type": "boolean"}
	default:
		return nil, fmt.Errorf("unsupported schema type %q", s.Type)
	}

	if len(s.Enum) > 0 {
		enumValues := make([]string, len(s.Enum))
		copy(enumValues, s.Enum)
		node["enum"] = enumValues
	}
	if desc := strings.TrimSpace(s.Description); desc != "" {
		node["description"] = desc
	}

	if s.Nullable != nil && *s.Nullable {
		return map[string]any{
			"anyOf": []any{
				node,
				map[string]any{"type": "null"},
			},
		}, nil
	}
	return node, nil
}
