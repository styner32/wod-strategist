package gemini

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wod-strategist/api/internal/workfence"
	"google.golang.org/genai"
)

const (
	batchCancelTimeout     = 5 * time.Second
	maxBatchErrorPollDelay = 60 * time.Second
)

var defaultBatchPollSchedule = []time.Duration{
	10 * time.Second,
	15 * time.Second,
	30 * time.Second,
}

// BatchSegmentRequest describes a single video segment analysis item in a Gemini Batch API job.
type BatchSegmentRequest struct {
	FileURI  string
	MIMEType string
	Start    time.Duration
	End      time.Duration
	FPS      float64
	Prompt   string
	Images   [][]byte
	Metadata map[string]string
}

// BatchFrameGridRequest describes a single frame-grid image analysis item in a Gemini Batch API job.
type BatchFrameGridRequest struct {
	Images          [][]byte
	MIMEType        string
	Prompt          string
	ThinkingLevel   string
	ResponseSchema  *genai.Schema
	MaxOutputTokens int32
	Metadata        map[string]string
}

// BatchSegmentResult holds the output and token usage for one item in a Gemini Batch API job.
type BatchSegmentResult struct {
	Analysis string
	Usage    *TokenUsage
	Err      error
}

// BatchJobStatus represents the state and decoded results of a Gemini Batch API job.
type BatchJobStatus struct {
	JobName string
	State   genai.JobState
	Done    bool
	Results []BatchSegmentResult
	Err     error
}

// BatchItemError preserves the structured code and message of an individual failed batch item.
type BatchItemError struct {
	Index   int
	Code    int32
	Message string
}

func (e *BatchItemError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("batch item %d failed (%d): %s", e.Index, e.Code, e.Message)
}

// HTTPStatusCode maps either an HTTP status code or a canonical google.rpc.Code integer
// into an HTTP status code so downstream retry policies classify transient batch errors accurately.
func (e *BatchItemError) HTTPStatusCode() (int, bool) {
	if e == nil {
		return 0, false
	}
	if e.Code >= 100 && e.Code <= 599 {
		return int(e.Code), true
	}
	switch e.Code {
	case 1: // CANCELLED
		return 499, true
	case 2: // UNKNOWN
		return 500, true
	case 3: // INVALID_ARGUMENT
		return 400, true
	case 4: // DEADLINE_EXCEEDED
		return 504, true
	case 5: // NOT_FOUND
		return 404, true
	case 6: // ALREADY_EXISTS
		return 409, true
	case 7: // PERMISSION_DENIED
		return 403, true
	case 8: // RESOURCE_EXHAUSTED
		return 429, true
	case 9: // FAILED_PRECONDITION
		return 400, true
	case 10: // ABORTED
		return 409, true
	case 11: // OUT_OF_RANGE
		return 400, true
	case 12: // UNIMPLEMENTED
		return 501, true
	case 13: // INTERNAL
		return 500, true
	case 14: // UNAVAILABLE
		return 503, true
	case 15: // DATA_LOSS
		return 500, true
	case 16: // UNAUTHENTICATED
		return 401, true
	default:
		return 0, false
	}
}

// AnalyzeSegmentsBatch submits multiple video segment requests in a single Gemini Batch API job
// (InlinedRequests) for a 50% token cost discount and polls until completion.
func (c *Client) AnalyzeSegmentsBatch(ctx context.Context, model string, requests []BatchSegmentRequest) ([]BatchSegmentResult, error) {
	status, err := c.SubmitSegmentsBatch(ctx, model, requests)
	if err != nil {
		return nil, err
	}
	return c.waitInlineBatchJob(ctx, model, len(requests), status)
}

// SubmitSegmentsBatch returns the initial job state after one create request.
// Persist JobName before scheduling PollBatchJob. A lost response can hide an
// accepted job, so callers must not blindly retry creation on transport errors.
func (c *Client) SubmitSegmentsBatch(ctx context.Context, model string, requests []BatchSegmentRequest) (*BatchJobStatus, error) {
	if len(requests) == 0 {
		return &BatchJobStatus{Done: true}, nil
	}
	if c == nil || c.client == nil {
		return nil, errors.New("gemini client is not initialized")
	}
	if strings.TrimSpace(model) == "" {
		model = c.model
	}

	baseConfig := c.batchGenerateConfig(
		model,
		c.SegmentThinkingLevel(ctx),
		genai.MediaResolutionMedium,
		ResponseSchemaFromContext(ctx),
		MaxOutputTokensFromContext(ctx),
	)

	inlined := make([]*genai.InlinedRequest, 0, len(requests))
	offsets := make([]exactSegmentOffsets, 0, len(requests))
	for i, req := range requests {
		if req.Start < 0 || req.End <= req.Start {
			return nil, fmt.Errorf("invalid batch segment interval at index %d: start=%s end=%s", i, req.Start, req.End)
		}
		fps := req.FPS
		if fps <= 0 {
			fps = 5.0
		}
		parts := make([]*genai.Part, 0, len(req.Images)+2)
		videoPart := staticVideoPart(req.FileURI, req.MIMEType)
		videoPart.VideoMetadata = &genai.VideoMetadata{
			StartOffset: req.Start,
			EndOffset:   req.End,
			FPS:         &fps,
		}
		parts = append(parts, videoPart)
		for _, img := range req.Images {
			if len(img) == 0 {
				continue
			}
			imgMIME := DetectImageMIME(img)
			if imgMIME == "" {
				imgMIME = "image/jpeg"
			}
			parts = append(parts, &genai.Part{InlineData: &genai.Blob{MIMEType: imgMIME, Data: img}})
		}
		parts = append(parts, genai.NewPartFromText(req.Prompt))
		cfgCopy := *baseConfig
		inlined = append(inlined, &genai.InlinedRequest{
			Model: model,
			Contents: []*genai.Content{{
				Role:  genai.RoleUser,
				Parts: parts,
			}},
			Config:   &cfgCopy,
			Metadata: req.Metadata,
		})
		offsets = append(offsets, exactSegmentOffsets{start: req.Start, end: req.End})
	}

	batchCtx := context.WithValue(ctx, exactBatchSegmentOffsetsContextKey{}, offsets)
	return c.submitInlineBatchJob(batchCtx, model, inlined)
}

// AnalyzeFrameGridsBatch submits multiple frame-grid image requests in a single Gemini Batch API job
// (InlinedRequests) for a 50% token cost discount and polls until completion.
func (c *Client) AnalyzeFrameGridsBatch(ctx context.Context, model string, requests []BatchFrameGridRequest) ([]BatchSegmentResult, error) {
	status, err := c.SubmitFrameGridsBatch(ctx, model, requests)
	if err != nil {
		return nil, err
	}
	return c.waitInlineBatchJob(ctx, model, len(requests), status)
}

// SubmitFrameGridsBatch submits frame-grid requests as a Gemini Batch API job and returns immediately
// after creation without waiting for remote completion unless the job finishes synchronously.
func (c *Client) SubmitFrameGridsBatch(ctx context.Context, model string, requests []BatchFrameGridRequest) (*BatchJobStatus, error) {
	resolvedModel, inlined, err := c.buildFrameGridInlinedRequests(ctx, model, requests)
	if err != nil {
		return nil, err
	}
	if len(inlined) == 0 {
		return &BatchJobStatus{Done: true}, nil
	}
	return c.submitInlineBatchJob(ctx, resolvedModel, inlined)
}

func (c *Client) submitInlineBatchJob(ctx context.Context, model string, inlined []*genai.InlinedRequest) (*BatchJobStatus, error) {
	job, err := c.client.Batches.Create(ctx, model, &genai.BatchJobSource{
		InlinedRequests: inlined,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("create batch job: %w", err)
	}
	if job == nil || strings.TrimSpace(job.Name) == "" {
		return nil, errors.New("batch job returned empty job name")
	}
	return evaluateBatchJobStatus(model, job, len(inlined)), nil
}

// PollBatchJob queries a single Gemini Batch API job once and decodes terminal state/results.
func (c *Client) PollBatchJob(ctx context.Context, model, jobName string, expectedCount int) (*BatchJobStatus, error) {
	if c == nil || c.client == nil {
		return nil, errors.New("gemini client is not initialized")
	}
	if strings.TrimSpace(jobName) == "" {
		return nil, errors.New("batch job name is required")
	}
	if strings.TrimSpace(model) == "" {
		model = c.model
	}
	job, err := c.client.Batches.Get(ctx, jobName, nil)
	if err != nil {
		return nil, fmt.Errorf("poll batch job %s: %w", jobName, err)
	}
	return evaluateBatchJobStatus(model, job, expectedCount), nil
}

// CancelBatchJob requests cancellation of a Gemini Batch API job. Empty job names are a no-op.
func (c *Client) CancelBatchJob(ctx context.Context, jobName string) error {
	if c == nil || c.client == nil || strings.TrimSpace(jobName) == "" {
		return nil
	}
	cleanupCtx := workfence.AllowCleanup(ctx)
	if workfence.HasGuard(ctx) {
		var cancel context.CancelFunc
		cleanupCtx, cancel = context.WithTimeout(context.WithoutCancel(cleanupCtx), 10*time.Second)
		defer cancel()
	}
	return c.client.Batches.Cancel(cleanupCtx, jobName, nil)
}

func (c *Client) buildFrameGridInlinedRequests(ctx context.Context, model string, requests []BatchFrameGridRequest) (string, []*genai.InlinedRequest, error) {
	if len(requests) == 0 {
		return "", nil, nil
	}
	if c == nil || c.client == nil {
		return "", nil, errors.New("gemini client is not initialized")
	}
	if strings.TrimSpace(model) == "" {
		model = c.model
	}

	defaultLevel := thinkingLevelFromContext(ctx, c.thinkingLevel)
	ctxSchema := ResponseSchemaFromContext(ctx)
	ctxMaxTokens := MaxOutputTokensFromContext(ctx)
	inlined := make([]*genai.InlinedRequest, 0, len(requests))
	for reqIdx, req := range requests {
		if len(req.Images) == 0 {
			return "", nil, fmt.Errorf("batch frame grid request at index %d requires at least one image", reqIdx)
		}
		parts := make([]*genai.Part, 0, len(req.Images)+1)
		for imgIdx, imgBytes := range req.Images {
			if len(imgBytes) == 0 {
				return "", nil, fmt.Errorf("batch frame grid request %d image %d is empty", reqIdx, imgIdx)
			}
			partMIME := strings.TrimSpace(req.MIMEType)
			if partMIME == "" {
				partMIME = DetectImageMIME(imgBytes)
			}
			if partMIME == "" {
				partMIME = "image/jpeg"
			}
			parts = append(parts, &genai.Part{
				InlineData: &genai.Blob{
					MIMEType: partMIME,
					Data:     imgBytes,
				},
			})
		}
		parts = append(parts, genai.NewPartFromText(req.Prompt))

		level := strings.TrimSpace(req.ThinkingLevel)
		if level == "" {
			level = defaultLevel
		}
		reqSchema := req.ResponseSchema
		if reqSchema == nil {
			reqSchema = ctxSchema
		}
		reqMaxTokens := req.MaxOutputTokens
		if reqMaxTokens <= 0 {
			reqMaxTokens = ctxMaxTokens
		}
		cfg := c.batchGenerateConfig(model, level, genai.MediaResolutionHigh, reqSchema, reqMaxTokens)
		inlined = append(inlined, &genai.InlinedRequest{
			Model: model,
			Contents: []*genai.Content{{
				Role:  genai.RoleUser,
				Parts: parts,
			}},
			Config:   cfg,
			Metadata: req.Metadata,
		})
	}
	return model, inlined, nil
}

func (c *Client) batchGenerateConfig(model, thinkingLevel string, resolution genai.MediaResolution, schema *genai.Schema, maxOutputTokens int32) *genai.GenerateContentConfig {
	genConfig := &genai.GenerateContentConfig{
		MediaResolution: resolution,
	}
	if tc := c.thinkingConfigForModelAndLevel(model, thinkingLevel); tc != nil {
		genConfig.ThinkingConfig = tc
	}
	if isGemini4FrontierModel(model) {
		genConfig.MaxOutputTokens = frontier4MaxOutputTokens
		if genConfig.ThinkingConfig != nil {
			thinking := *genConfig.ThinkingConfig
			thinking.ThinkingBudget = nil
			genConfig.ThinkingConfig = &thinking
		}
	} else if supportsThinkingLevel(model) && genConfig.ThinkingConfig != nil && genConfig.ThinkingConfig.ThinkingBudget != nil {
		thinking := *genConfig.ThinkingConfig
		thinking.ThinkingBudget = nil
		genConfig.ThinkingConfig = &thinking
	}
	if schema != nil {
		genConfig.ResponseMIMEType = "application/json"
		genConfig.ResponseSchema = schema
	}
	if maxOutputTokens > 0 {
		genConfig.MaxOutputTokens = maxOutputTokens
	}
	return genConfig
}

func (c *Client) batchPollDelay(pollAttempt int) time.Duration {
	if c.batchPollInterval > 0 {
		return c.batchPollInterval
	}
	if c.customPollInterval {
		return c.pollInterval
	}
	idx := pollAttempt - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(defaultBatchPollSchedule) {
		idx = len(defaultBatchPollSchedule) - 1
	}
	return defaultBatchPollSchedule[idx]
}

func (c *Client) sleepWithContext(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	if c.customSleep {
		c.sleep(d)
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) waitInlineBatchJob(ctx context.Context, model string, expectedCount int, status *BatchJobStatus) ([]BatchSegmentResult, error) {
	jobName := status.JobName
	pollAttempt := 0
	consecutiveErrors := 0
	for !status.Done {
		pollAttempt++
		if sleepErr := c.sleepWithContext(ctx, c.batchPollDelay(pollAttempt)); sleepErr != nil {
			c.cancelBatchJobBestEffort(ctx, jobName)
			return nil, sleepErr
		}
		polled, getErr := c.PollBatchJob(ctx, model, jobName, expectedCount)
		if getErr != nil {
			// Check the SDK error alone. The job name in PollBatchJob's
			// wrapper may contain digits such as "503" that match retry hints.
			if isRetryableFileGetError(errors.Unwrap(getErr)) && consecutiveErrors < maxConsecutiveFileGetErrors {
				consecutiveErrors++
				errDelay := c.batchPollDelay(pollAttempt) * time.Duration(consecutiveErrors)
				if !c.customPollInterval && c.batchPollInterval == 0 && errDelay > maxBatchErrorPollDelay {
					errDelay = maxBatchErrorPollDelay
				}
				if sleepErr := c.sleepWithContext(ctx, errDelay); sleepErr != nil {
					c.cancelBatchJobBestEffort(ctx, jobName)
					return nil, sleepErr
				}
				continue
			}
			c.cancelBatchJobBestEffort(ctx, jobName)
			return nil, getErr
		}
		consecutiveErrors = 0
		status = polled
	}
	return status.Results, status.Err
}

func evaluateBatchJobStatus(model string, job *genai.BatchJob, expectedCount int) *BatchJobStatus {
	if job == nil {
		return &BatchJobStatus{
			Done: true,
			Err:  errors.New("nil batch job"),
		}
	}
	status := &BatchJobStatus{
		JobName: job.Name,
		State:   job.State,
	}
	if job.State == genai.JobStateSucceeded || job.State == genai.JobStatePartiallySucceeded {
		status.Done = true
		if job.Dest == nil || len(job.Dest.InlinedResponses) != expectedCount {
			got := 0
			if job.Dest != nil {
				got = len(job.Dest.InlinedResponses)
			}
			status.Err = fmt.Errorf("batch job %s returned %d responses for %d requests", job.Name, got, expectedCount)
			return status
		}
		results := make([]BatchSegmentResult, expectedCount)
		for i, item := range job.Dest.InlinedResponses {
			results[i] = parseBatchInlinedResponse(i, model, item)
		}
		status.Results = results
		return status
	}
	if job.State == genai.JobStateFailed || job.State == genai.JobStateCancelled || job.State == genai.JobStateExpired {
		status.Done = true
		if job.Error != nil && job.Error.Message != "" {
			status.Err = fmt.Errorf("batch job %s ended with %s: %s", job.Name, job.State, job.Error.Message)
		} else {
			status.Err = fmt.Errorf("batch job %s ended with state %s", job.Name, job.State)
		}
		return status
	}
	return status
}

func (c *Client) cancelBatchJobBestEffort(ctx context.Context, jobName string) {
	if c == nil || c.client == nil || strings.TrimSpace(jobName) == "" {
		return
	}
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(workfence.AllowCleanup(ctx)), batchCancelTimeout)
	defer cancel()
	_ = c.client.Batches.Cancel(cancelCtx, jobName, nil)
}

func parseBatchInlinedResponse(index int, model string, item *genai.InlinedResponse) BatchSegmentResult {
	if item == nil {
		return BatchSegmentResult{Err: errors.New("nil batch inlined response")}
	}
	if item.Error != nil && ((item.Error.Code != nil && *item.Error.Code != 0) || item.Error.Message != "") {
		code := int32(0)
		if item.Error.Code != nil {
			code = *item.Error.Code
		}
		return BatchSegmentResult{
			Err: &BatchItemError{
				Index:   index,
				Code:    code,
				Message: item.Error.Message,
			},
		}
	}
	resp := item.Response
	thoughts := extractCandidateThoughts(resp)
	usage := tokenUsageFromGenerateResponse(model, resp, thoughts)
	if resp == nil || len(resp.Candidates) == 0 || resp.Candidates[0] == nil || resp.Candidates[0].Content == nil || len(resp.Candidates[0].Content.Parts) == 0 {
		return BatchSegmentResult{Usage: usage, Err: errors.New("no content from batch analysis")}
	}
	if resp.Candidates[0].FinishReason == genai.FinishReasonMaxTokens {
		return BatchSegmentResult{Usage: usage, Err: fmt.Errorf("%s output is incomplete: MAX_TOKENS", model)}
	}
	return BatchSegmentResult{
		Analysis: extractCandidateText(resp),
		Usage:    usage,
	}
}

func tokenUsageFromGenerateResponse(model string, resp *genai.GenerateContentResponse, thoughts string) *TokenUsage {
	if resp != nil && resp.UsageMetadata != nil {
		input := int64(resp.UsageMetadata.PromptTokenCount)
		output := int64(resp.UsageMetadata.CandidatesTokenCount)
		total := int64(resp.UsageMetadata.TotalTokenCount)
		details := &ComparisonUsage{
			Input:  &input,
			Output: &output,
			Total:  &total,
		}
		if resp.UsageMetadata.ThoughtsTokenCount > 0 {
			tCount := int64(resp.UsageMetadata.ThoughtsTokenCount)
			details.Thinking = &tCount
		}
		if resp.UsageMetadata.CachedContentTokenCount > 0 {
			cached := int64(resp.UsageMetadata.CachedContentTokenCount)
			details.Cached = &cached
		}
		if resp.UsageMetadata.ToolUsePromptTokenCount > 0 {
			toolUse := int64(resp.UsageMetadata.ToolUsePromptTokenCount)
			details.ToolUse = &toolUse
		}
		return UsageFromComparisonWithThoughts(details, model, thoughts)
	}
	if thoughts != "" {
		return UsageFromComparisonWithThoughts(nil, model, thoughts)
	}
	return nil
}
