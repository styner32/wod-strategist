package gemini

import (
	"context"
	"google.golang.org/genai"
)

const (
	HighlightAgenticThinkingLevel         = "MEDIUM"
	HighlightAgenticMaxOutputTokens int32 = 12288
)

// AnalyzeHighlightAgentic fixes the highlight-observation settings independently
// of the production segment client. MEDIUM thinking and an explicit output cap
// prevent distant/ambiguous clips from looping into runaway thinking spikes.
// Raw response/request bytes remain private.
func (c *Client) AnalyzeHighlightAgentic(ctx context.Context, fileURI, mimeType, prompt, model string) StreamComparisonResult {
	clone := *c
	clone.model = model
	clone.thinkingLevel = HighlightAgenticThinkingLevel
	return clone.compareVideoModeStream(ctx, fileURI, mimeType, prompt, genai.MediaProcessingAgentic, StreamComparisonOptions{
		MediaResolution: genai.MediaResolutionLow,
		MaxOutputTokens: HighlightAgenticMaxOutputTokens,
	})
}
