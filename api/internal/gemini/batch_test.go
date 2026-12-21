package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"google.golang.org/genai"
)

var _ = Describe("SubmitSegmentsBatch", Ordered, ContinueOnFailure, func() {
	const baseURL = "https://batch.test"
	const createPath = "/v1beta/models/" + ModelCarbon4 + ":batchGenerateContent"
	ctx := context.Background()
	requests := []BatchSegmentRequest{{
		FileURI:  "https://generativelanguage.googleapis.com/v1beta/files/vid1",
		MIMEType: "video/mp4",
		Start:    1250 * time.Millisecond,
		End:      47500 * time.Millisecond,
		FPS:      2,
		Prompt:   "Analyze segment",
	}}
	var transport *testhelpers.MockTransport
	var client *Client

	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
		var err error
		client, err = NewClientWithOptions(ctx, zap.NewNop(), Options{
			APIKey:     "test-key",
			Model:      ModelCarbon4,
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
			Sleep:      func(time.Duration) { Fail("submit must not wait for completion") },
		})
		Expect(err).NotTo(HaveOccurred())
	})
	BeforeEach(func() { transport.Reset() })
	AfterEach(func() { Expect(transport.Verify()).To(Succeed()) })

	It("returns a running job with exact segment boundaries for a later poll", func() {
		transport.New(baseURL).Post(createPath).Reply(http.StatusOK).
			BodyString(`{"name":"batches/segments","metadata":{"state":"JOB_STATE_RUNNING"}}`)
		submitted, err := client.SubmitSegmentsBatch(ctx, "", requests)
		Expect(err).NotTo(HaveOccurred())
		Expect(submitted.JobName).To(Equal("batches/segments"))
		Expect(submitted.Done).To(BeFalse())
		sent := transport.Requests()
		Expect(sent).To(HaveLen(1))
		Expect(string(sent[0].Body)).To(ContainSubstring(`"startOffset":"1.250s"`))
		Expect(string(sent[0].Body)).To(ContainSubstring(`"endOffset":"47.500s"`))

		transport.New(baseURL).Get("/v1beta/batches/segments").Reply(http.StatusOK).
			BodyString(`{"name":"batches/segments","metadata":{
				"state":"JOB_STATE_SUCCEEDED",
				"output":{"inlinedResponses":{"inlinedResponses":[{"response":{
					"candidates":[{"content":{"parts":[{"text":"clean reps"}]},"finishReason":"STOP"}],
					"usageMetadata":{"promptTokenCount":90,"candidatesTokenCount":10}
				}}]}}
			}}`)
		polled, err := client.PollBatchJob(ctx, "", submitted.JobName, len(requests))
		Expect(err).NotTo(HaveOccurred())
		Expect(polled.Done).To(BeTrue())
		Expect(polled.Err).NotTo(HaveOccurred())
		Expect(polled.Results).To(HaveLen(1))
		Expect(polled.Results[0].Analysis).To(Equal("clean reps"))
		Expect(polled.Results[0].Usage.Model).To(Equal(ModelCarbon4))
	})

	It("returns a terminal job error separately from a create error", func() {
		transport.New(baseURL).Post(createPath).Reply(http.StatusOK).
			BodyString(`{"name":"batches/segments","metadata":{"state":"JOB_STATE_FAILED"}}`)
		status, err := client.SubmitSegmentsBatch(ctx, ModelCarbon4, requests)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Done).To(BeTrue())
		Expect(status.Err).To(HaveOccurred())
		Expect(transport.Requests()).To(HaveLen(1))
	})

	DescribeTable("avoids another create when acceptance is uncertain",
		func(code int, body string, expectedErrorCode int) {
			transport.New(baseURL).Post(createPath).Reply(code).BodyString(body)
			status, err := client.SubmitSegmentsBatch(ctx, ModelCarbon4, requests)
			Expect(status).To(BeNil())
			Expect(err).To(HaveOccurred())
			gotCode, _ := HTTPStatusCode(err)
			Expect(gotCode).To(Equal(expectedErrorCode))
			Expect(transport.Requests()).To(HaveLen(1))
		},
		Entry("truncated response", http.StatusOK, `{"name":`, 0),
		Entry("missing job name", http.StatusOK, `{"metadata":{"state":"JOB_STATE_RUNNING"}}`, 0),
		Entry("service unavailable", http.StatusServiceUnavailable, `{"error":{"code":503,"status":"UNAVAILABLE"}}`, 503),
	)
})

var _ = Describe("Gemini Batch API", func() {
	const baseURL = "https://batch.test"
	var (
		transport *testhelpers.MockTransport
		client    *Client
	)

	BeforeEach(func() {
		transport = testhelpers.NewMockTransport()
		var err error
		client, err = NewClientWithOptions(context.Background(), zap.NewNop(), Options{
			APIKey:          "test-key",
			Model:           ModelCarbon4,
			BaseURL:         baseURL,
			IncludeThoughts: true,
			HTTPClient:      &http.Client{Transport: transport},
			PollInterval:    time.Millisecond,
			Sleep:           func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())
	})

	It("submits AnalyzeSegmentsBatch with exact fractional offsets, per-item FPS, tracking images, polling, usage, and MAX_TOKENS handling", func() {
		var mu sync.Mutex
		var createBodies []string
		observerRT := frontierRequestObserver(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/v1beta/models/"+ModelCarbon4+":batchGenerateContent" && req.Body != nil {
				raw, _ := io.ReadAll(req.Body)
				req.Body = io.NopCloser(bytes.NewReader(raw))
				mu.Lock()
				createBodies = append(createBodies, string(raw))
				mu.Unlock()
			}
			return transport.RoundTrip(req)
		})
		obsClient, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
			APIKey:          "test-key",
			Model:           ModelCarbon4,
			BaseURL:         baseURL,
			IncludeThoughts: true,
			HTTPClient:      &http.Client{Transport: observerRT},
			PollInterval:    time.Millisecond,
			Sleep:           func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())

		transport.New(baseURL).
			Post("/v1beta/models/"+ModelCarbon4+":batchGenerateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/seg-job-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_RUNNING",
				},
			})

		transport.New(baseURL).
			Get("/v1beta/batches/seg-job-1").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/seg-job-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_RUNNING",
				},
			})

		transport.New(baseURL).
			Get("/v1beta/batches/seg-job-1").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/seg-job-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_SUCCEEDED",
					"output": map[string]any{
						"inlinedResponses": map[string]any{
							"inlinedResponses": []any{
								map[string]any{
									"response": map[string]any{
										"candidates": []any{
											map[string]any{
												"finishReason": "STOP",
												"content": map[string]any{
													"parts": []any{
														map[string]any{"text": "step 1 thought\n", "thought": true},
														map[string]any{"text": "Segment 1 clean reps"},
													},
												},
											},
										},
										"usageMetadata": map[string]any{
											"promptTokenCount":     120,
											"candidatesTokenCount": 45,
											"thoughtsTokenCount":   15,
											"totalTokenCount":      180,
										},
									},
								},
								map[string]any{
									"response": map[string]any{
										"candidates": []any{
											map[string]any{
												"finishReason": "MAX_TOKENS",
												"content": map[string]any{
													"parts": []any{
														map[string]any{"text": "truncated segment 2"},
													},
												},
											},
										},
										"usageMetadata": map[string]any{
											"promptTokenCount":     90,
											"candidatesTokenCount": 32768,
											"totalTokenCount":      32858,
										},
									},
								},
							},
						},
					},
				},
			})

		jpegBytes := []byte{0xff, 0xd8, 0xff, 0xd9}
		results, err := obsClient.AnalyzeSegmentsBatch(context.Background(), ModelCarbon4, []BatchSegmentRequest{
			{
				FileURI:  "https://generativelanguage.googleapis.com/v1beta/files/vid1",
				MIMEType: "video/mp4",
				Start:    0,
				End:      47500 * time.Millisecond,
				FPS:      5.0,
				Prompt:   "Analyze snatch",
				Images:   [][]byte{jpegBytes},
			},
			{
				FileURI:  "https://generativelanguage.googleapis.com/v1beta/files/vid1",
				MIMEType: "video/mp4",
				Start:    47500 * time.Millisecond,
				End:      90 * time.Second,
				FPS:      2.0,
				Prompt:   "Analyze warmup",
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(results).To(HaveLen(2))
		Expect(results[0].Err).NotTo(HaveOccurred())
		Expect(results[0].Analysis).To(Equal("Segment 1 clean reps"))
		Expect(results[0].Usage).NotTo(BeNil())
		Expect(results[0].Usage.Model).To(Equal(ModelCarbon4))
		Expect(results[0].Usage.PromptTokens).To(Equal(int32(120)))
		Expect(results[0].Usage.CandidateTokens).To(Equal(int32(45)))
		Expect(results[0].Usage.Details).NotTo(BeNil())
		Expect(results[0].Usage.Details.Thinking).NotTo(BeNil())
		Expect(*results[0].Usage.Details.Thinking).To(Equal(int64(15)))
		Expect(results[0].Usage.ThoughtSummary).To(ContainSubstring("step 1 thought"))

		Expect(results[1].Err).To(HaveOccurred())
		Expect(results[1].Err.Error()).To(ContainSubstring("MAX_TOKENS"))
		Expect(results[1].Usage).NotTo(BeNil())
		Expect(results[1].Usage.PromptTokens).To(Equal(int32(90)))

		Expect(transport.Verify()).To(Succeed())

		mu.Lock()
		Expect(createBodies).To(HaveLen(1))
		body := createBodies[0]
		mu.Unlock()
		Expect(strings.Count(body, `"mediaProcessing":"STATIC"`)).To(Equal(2))
		Expect(body).To(ContainSubstring(`"startOffset":"0s"`))
		Expect(body).To(ContainSubstring(`"endOffset":"47.500s"`))
		Expect(body).To(ContainSubstring(`"startOffset":"47.500s"`))
		Expect(body).To(ContainSubstring(`"endOffset":"90s"`))
		Expect(body).To(ContainSubstring(`"fps":5`))
		Expect(body).To(ContainSubstring(`"fps":2`))
		Expect(body).To(ContainSubstring(`"mediaResolution":"MEDIA_RESOLUTION_MEDIUM"`))
		Expect(body).To(ContainSubstring(`"mimeType":"image/jpeg"`))
		Expect(body).To(ContainSubstring(`"maxOutputTokens":32768`))
		Expect(body).NotTo(ContainSubstring("thinkingBudget"))
	})

	It("cancels the remote batch job when context is cancelled while polling", func() {
		ctx, cancel := context.WithCancel(context.Background())

		transport.New(baseURL).
			Post("/v1beta/models/"+ModelHydrogen4+":batchGenerateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/cancel-job-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_RUNNING",
				},
			})

		cancelOnSleepClient, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
			APIKey:       "test-key",
			Model:        ModelHydrogen4,
			BaseURL:      baseURL,
			HTTPClient:   &http.Client{Transport: transport},
			PollInterval: time.Millisecond,
			Sleep: func(time.Duration) {
				cancel()
			},
		})
		Expect(err).NotTo(HaveOccurred())

		transport.New(baseURL).
			Post("/v1beta/batches/cancel-job-1:cancel").
			Reply(http.StatusOK).
			JSON(map[string]any{})

		_, err = cancelOnSleepClient.AnalyzeSegmentsBatch(ctx, ModelHydrogen4, []BatchSegmentRequest{{
			FileURI:  "https://generativelanguage.googleapis.com/v1beta/files/vid1",
			MIMEType: "video/mp4",
			Start:    0,
			End:      10 * time.Second,
			Prompt:   "Analyze segment",
		}})
		Expect(err).To(MatchError(context.Canceled))
		Expect(transport.Verify()).To(Succeed())
	})

	It("sends Helium frame-grid batches with LOW thinking and no video processing", func() {
		transport.New(baseURL).
			Post("/v1beta/models/gemini-helium:batchGenerateContent").
			Reply(http.StatusOK).
			BodyString(`{
				"name": "batches/helium-grid",
				"metadata": {"state": "JOB_STATE_RUNNING"}
			}`)

		_, err := client.SubmitFrameGridsBatch(context.Background(), ModelHelium, []BatchFrameGridRequest{{
			Images:          [][]byte{encodeJPEG(makeTestImage(64, 32))},
			MIMEType:        "image/jpeg",
			Prompt:          "Count reps",
			ThinkingLevel:   "LOW",
			MaxOutputTokens: 8192,
		}})
		Expect(err).NotTo(HaveOccurred())
		Expect(transport.Verify()).To(Succeed())
		body := string(transport.Requests()[0].Body)
		Expect(body).To(ContainSubstring(`"thinkingLevel":"LOW"`))
		Expect(body).To(ContainSubstring(`"includeThoughts":true`))
		Expect(body).To(ContainSubstring(`"maxOutputTokens":8192`))
		Expect(body).NotTo(ContainSubstring("thinkingBudget"))
		Expect(body).NotTo(ContainSubstring("mediaProcessing"))
	})

	It("submits AnalyzeFrameGridsBatch with high media resolution, per-item thinking levels, and inline images", func() {
		var captured map[string]any
		observerRT := frontierRequestObserver(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/v1beta/models/"+ModelHydrogen4+":batchGenerateContent" && req.Body != nil {
				raw, _ := io.ReadAll(req.Body)
				req.Body = io.NopCloser(bytes.NewReader(raw))
				Expect(json.Unmarshal(raw, &captured)).To(Succeed())
			}
			return transport.RoundTrip(req)
		})
		fgClient, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
			APIKey:       "test-key",
			Model:        ModelHydrogen4,
			BaseURL:      baseURL,
			HTTPClient:   &http.Client{Transport: observerRT},
			PollInterval: time.Millisecond,
			Sleep:        func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())

		transport.New(baseURL).
			Post("/v1beta/models/"+ModelHydrogen4+":batchGenerateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/grid-job-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_SUCCEEDED",
					"output": map[string]any{
						"inlinedResponses": map[string]any{
							"inlinedResponses": []any{
								map[string]any{
									"response": map[string]any{
										"candidates": []any{
											map[string]any{
												"finishReason": "STOP",
												"content": map[string]any{
													"parts": []any{
														map[string]any{"text": `{"version":1,"events":[{"movement":"Air Squat","unit":"reps","complete":true}]}`},
													},
												},
											},
										},
										"usageMetadata": map[string]any{
											"promptTokenCount":     200,
											"candidatesTokenCount": 30,
											"totalTokenCount":      230,
										},
									},
								},
								map[string]any{
									"error": map[string]any{
										"code":    500,
										"message": "internal item error",
									},
								},
							},
						},
					},
				},
			})

		img := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
		results, err := fgClient.AnalyzeFrameGridsBatch(context.Background(), ModelHydrogen4, []BatchFrameGridRequest{
			{
				Images:        [][]byte{img},
				MIMEType:      "image/jpeg",
				Prompt:        "Count air squats",
				ThinkingLevel: "LOW",
			},
			{
				Images:        [][]byte{img},
				MIMEType:      "image/jpeg",
				Prompt:        "Count wallballs",
				ThinkingLevel: "MEDIUM",
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(results).To(HaveLen(2))
		Expect(results[0].Err).NotTo(HaveOccurred())
		Expect(results[0].Analysis).To(ContainSubstring("Air Squat"))
		Expect(results[0].Usage).NotTo(BeNil())
		Expect(results[0].Usage.PromptTokens).To(Equal(int32(200)))
		Expect(results[1].Err).To(HaveOccurred())
		Expect(results[1].Err.Error()).To(ContainSubstring("internal item error"))

		Expect(transport.Verify()).To(Succeed())

		rawCaptured, err := json.Marshal(captured)
		Expect(err).NotTo(HaveOccurred())
		bodyStr := string(rawCaptured)
		Expect(bodyStr).To(ContainSubstring(string(genai.MediaResolutionHigh)))
		Expect(bodyStr).To(ContainSubstring(`"thinkingLevel":"LOW"`))
		Expect(bodyStr).To(ContainSubstring(`"thinkingLevel":"MEDIUM"`))
		Expect(client).NotTo(BeNil())
	})

	It("supports non-blocking SubmitFrameGridsBatch, PollBatchJob, and CancelBatchJob", func() {
		fgClient, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
			APIKey:       "test-key",
			Model:        ModelHydrogen4,
			BaseURL:      baseURL,
			HTTPClient:   &http.Client{Transport: transport},
			PollInterval: time.Millisecond,
			Sleep:        func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())

		transport.New(baseURL).
			Post("/v1beta/models/"+ModelHydrogen4+":batchGenerateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/nonblock-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_RUNNING",
				},
			})

		img := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
		submitted, err := fgClient.SubmitFrameGridsBatch(context.Background(), ModelHydrogen4, []BatchFrameGridRequest{{
			Images:        [][]byte{img},
			MIMEType:      "image/jpeg",
			Prompt:        "Count air squats",
			ThinkingLevel: "LOW",
		}})
		Expect(err).NotTo(HaveOccurred())
		Expect(submitted.JobName).To(Equal("batches/nonblock-1"))
		Expect(submitted.Done).To(BeFalse())

		transport.New(baseURL).
			Get("/v1beta/batches/nonblock-1").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/nonblock-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_RUNNING",
				},
			})
		poll1, err := fgClient.PollBatchJob(context.Background(), ModelHydrogen4, "batches/nonblock-1", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(poll1.Done).To(BeFalse())
		Expect(poll1.State).To(Equal(genai.JobStateRunning))

		transport.New(baseURL).
			Get("/v1beta/batches/nonblock-1").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/nonblock-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_SUCCEEDED",
					"output": map[string]any{
						"inlinedResponses": map[string]any{
							"inlinedResponses": []any{
								map[string]any{
									"response": map[string]any{
										"candidates": []any{
											map[string]any{
												"finishReason": "STOP",
												"content": map[string]any{
													"parts": []any{map[string]any{"text": "async rep output"}},
												},
											},
										},
										"usageMetadata": map[string]any{
											"promptTokenCount":     150,
											"candidatesTokenCount": 25,
											"totalTokenCount":      175,
										},
									},
								},
							},
						},
					},
				},
			})
		poll2, err := fgClient.PollBatchJob(context.Background(), ModelHydrogen4, "batches/nonblock-1", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(poll2.Done).To(BeTrue())
		Expect(poll2.Err).NotTo(HaveOccurred())
		Expect(poll2.Results).To(HaveLen(1))
		Expect(poll2.Results[0].Analysis).To(Equal("async rep output"))
		Expect(poll2.Results[0].Usage).NotTo(BeNil())
		Expect(poll2.Results[0].Usage.PromptTokens).To(Equal(int32(150)))

		transport.New(baseURL).
			Get("/v1beta/batches/nonblock-failed").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/nonblock-failed",
				"metadata": map[string]any{
					"state": "JOB_STATE_FAILED",
				},
			})
		pollFailed, err := fgClient.PollBatchJob(context.Background(), ModelHydrogen4, "batches/nonblock-failed", 1)
		Expect(err).NotTo(HaveOccurred())
		Expect(pollFailed.Done).To(BeTrue())
		Expect(pollFailed.Err).To(HaveOccurred())
		Expect(pollFailed.State).To(Equal(genai.JobStateFailed))

		transport.New(baseURL).
			Post("/v1beta/batches/nonblock-cancel:cancel").
			Reply(http.StatusOK).
			JSON(map[string]any{})
		Expect(fgClient.CancelBatchJob(context.Background(), "batches/nonblock-cancel")).To(Succeed())
		Expect(fgClient.CancelBatchJob(context.Background(), "")).To(Succeed())
		Expect(transport.Verify()).To(Succeed())
	})

	It("cancels the remote batch job on terminal Batches.Get poll failure even when ctx is still active", func() {
		transport.New(baseURL).
			Post("/v1beta/models/"+ModelCarbon4+":batchGenerateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/poll-fail-cancel-503",
				"metadata": map[string]any{
					"state": "JOB_STATE_RUNNING",
				},
			})

		transport.New(baseURL).
			Get("/v1beta/batches/poll-fail-cancel-503").
			Reply(http.StatusBadRequest).
			JSON(map[string]any{"error": map[string]any{"code": 400, "message": "invalid job poll"}})

		transport.New(baseURL).
			Post("/v1beta/batches/poll-fail-cancel-503:cancel").
			Reply(http.StatusOK).
			JSON(map[string]any{})

		_, err := client.AnalyzeSegmentsBatch(context.Background(), ModelCarbon4, []BatchSegmentRequest{{
			FileURI:  "https://generativelanguage.googleapis.com/v1beta/files/vid1",
			MIMEType: "video/mp4",
			Start:    0,
			End:      10 * time.Second,
			Prompt:   "Analyze segment",
		}})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("poll batch job batches/poll-fail-cancel-503"))
		Expect(transport.Requests()).To(HaveLen(3))
		Expect(transport.Verify()).To(Succeed())
	})

	It("classifies per-item BatchItemError gRPC and HTTP codes via HTTPStatusCode", func() {
		code8 := int32(8)   // RESOURCE_EXHAUSTED -> 429
		code14 := int32(14) // UNAVAILABLE -> 503
		code4 := int32(4)   // DEADLINE_EXCEEDED -> 504
		code503 := int32(503)
		code3 := int32(3)   // INVALID_ARGUMENT -> 400
		code12 := int32(12) // UNIMPLEMENTED -> 501

		cases := []struct {
			code         int32
			expectedHTTP int
		}{
			{code8, 429},
			{code14, 503},
			{code4, 504},
			{code503, 503},
			{code3, 400},
			{code12, 501},
		}
		for i, tc := range cases {
			c := tc.code
			res := parseBatchInlinedResponse(i, ModelHydrogen4, &genai.InlinedResponse{
				Error: &genai.JobError{Code: &c, Message: "item error"},
			})
			Expect(res.Err).To(HaveOccurred())
			var itemErr *BatchItemError
			Expect(res.Err).To(BeAssignableToTypeOf(itemErr))
			gotCode, ok := HTTPStatusCode(res.Err)
			Expect(ok).To(BeTrue(), "code=%d", tc.code)
			Expect(gotCode).To(Equal(tc.expectedHTTP), "code=%d", tc.code)
		}
	})

	It("uses default 10s -> 15s -> 30s batch polling backoff when PollInterval and BatchPollInterval are unset", func() {
		var sleepCalls []time.Duration
		backoffClient, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
			APIKey:     "test-key",
			Model:      ModelCarbon4,
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
			Sleep: func(d time.Duration) {
				sleepCalls = append(sleepCalls, d)
			},
		})
		Expect(err).NotTo(HaveOccurred())

		transport.New(baseURL).
			Post("/v1beta/models/"+ModelCarbon4+":batchGenerateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name":     "batches/backoff-1",
				"metadata": map[string]any{"state": "JOB_STATE_PENDING"},
			})

		for _, state := range []string{"JOB_STATE_PENDING", "JOB_STATE_RUNNING", "JOB_STATE_RUNNING"} {
			transport.New(baseURL).
				Get("/v1beta/batches/backoff-1").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":     "batches/backoff-1",
					"metadata": map[string]any{"state": state},
				})
		}

		transport.New(baseURL).
			Get("/v1beta/batches/backoff-1").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/backoff-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_SUCCEEDED",
					"output": map[string]any{
						"inlinedResponses": map[string]any{
							"inlinedResponses": []any{
								map[string]any{
									"response": map[string]any{
										"candidates": []any{
											map[string]any{
												"finishReason": "STOP",
												"content":      map[string]any{"parts": []any{map[string]any{"text": "backoff done"}}},
											},
										},
									},
								},
							},
						},
					},
				},
			})

		results, err := backoffClient.AnalyzeSegmentsBatch(context.Background(), ModelCarbon4, []BatchSegmentRequest{{
			FileURI:  "https://generativelanguage.googleapis.com/v1beta/files/vid1",
			MIMEType: "video/mp4",
			Start:    0,
			End:      10 * time.Second,
			Prompt:   "Analyze segment",
		}})
		Expect(err).NotTo(HaveOccurred())
		Expect(results).To(HaveLen(1))
		Expect(results[0].Analysis).To(Equal("backoff done"))
		Expect(sleepCalls).To(Equal([]time.Duration{
			10 * time.Second,
			15 * time.Second,
			30 * time.Second,
			30 * time.Second,
		}))
		Expect(transport.Verify()).To(Succeed())
	})

	It("aborts promptly on context cancellation during real batch poll sleep and cancels remote job", func() {
		realSleepClient, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
			APIKey:     "test-key",
			Model:      ModelCarbon4,
			BaseURL:    baseURL,
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).NotTo(HaveOccurred())

		transport.New(baseURL).
			Post("/v1beta/models/"+ModelCarbon4+":batchGenerateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name":     "batches/cancel-sleep-1",
				"metadata": map[string]any{"state": "JOB_STATE_RUNNING"},
			})

		transport.New(baseURL).
			Post("/v1beta/batches/cancel-sleep-1:cancel").
			Reply(http.StatusOK).
			JSON(map[string]any{})

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		started := time.Now()
		_, err = realSleepClient.AnalyzeSegmentsBatch(ctx, ModelCarbon4, []BatchSegmentRequest{{
			FileURI:  "https://generativelanguage.googleapis.com/v1beta/files/vid1",
			MIMEType: "video/mp4",
			Start:    0,
			End:      10 * time.Second,
			Prompt:   "Analyze segment",
		}})
		Expect(err).To(MatchError(context.DeadlineExceeded))
		Expect(time.Since(started)).To(BeNumerically("<", time.Second))
		Expect(transport.Verify()).To(Succeed())
	})

	It("treats JOB_STATE_PARTIALLY_SUCCEEDED as terminal and decodes succeeded items and per-item errors", func() {
		transport.New(baseURL).
			Get("/v1beta/batches/partial-1").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/partial-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_PARTIALLY_SUCCEEDED",
					"output": map[string]any{
						"inlinedResponses": map[string]any{
							"inlinedResponses": []any{
								map[string]any{
									"response": map[string]any{
										"candidates": []any{
											map[string]any{
												"finishReason": "STOP",
												"content":      map[string]any{"parts": []any{map[string]any{"text": "item 0 ok"}}},
											},
										},
										"usageMetadata": map[string]any{
											"promptTokenCount":     110,
											"candidatesTokenCount": 30,
											"totalTokenCount":      140,
										},
									},
								},
								map[string]any{
									"error": map[string]any{
										"code":    14,
										"message": "temporary backend unavailable",
									},
								},
							},
						},
					},
				},
			})

		status, err := client.PollBatchJob(context.Background(), ModelHydrogen4, "batches/partial-1", 2)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Done).To(BeTrue())
		Expect(status.State).To(Equal(genai.JobStatePartiallySucceeded))
		Expect(status.Err).NotTo(HaveOccurred())
		Expect(status.Results).To(HaveLen(2))
		Expect(status.Results[0].Err).NotTo(HaveOccurred())
		Expect(status.Results[0].Analysis).To(Equal("item 0 ok"))
		Expect(status.Results[0].Usage).NotTo(BeNil())
		Expect(status.Results[0].Usage.PromptTokens).To(Equal(int32(110)))

		var itemErr *BatchItemError
		Expect(status.Results[1].Err).To(BeAssignableToTypeOf(itemErr))
		code, ok := HTTPStatusCode(status.Results[1].Err)
		Expect(ok).To(BeTrue())
		Expect(code).To(Equal(503))
		Expect(transport.Verify()).To(Succeed())
	})

	It("serializes responseSchema and maxOutputTokens for frame-grid batches with per-request precedence and rejects MAX_TOKENS on ModelHydrogen4", func() {
		var captured struct {
			Batch struct {
				InputConfig struct {
					Requests struct {
						Requests []struct {
							Request struct {
								GenerationConfig struct {
									ResponseMIMEType string `json:"responseMimeType"`
									MaxOutputTokens  int32  `json:"maxOutputTokens"`
									ResponseSchema   struct {
										Type       string   `json:"type"`
										Required   []string `json:"required"`
										Properties map[string]struct {
											Type string `json:"type"`
										} `json:"properties"`
									} `json:"responseSchema"`
								} `json:"generationConfig"`
							} `json:"request"`
						} `json:"requests"`
					} `json:"requests"`
				} `json:"inputConfig"`
			} `json:"batch"`
		}
		observerRT := frontierRequestObserver(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/v1beta/models/"+ModelHydrogen4+":batchGenerateContent" && req.Body != nil {
				raw, _ := io.ReadAll(req.Body)
				req.Body = io.NopCloser(bytes.NewReader(raw))
				Expect(json.Unmarshal(raw, &captured)).To(Succeed())
			}
			return transport.RoundTrip(req)
		})
		fgClient, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
			APIKey:       "test-key",
			Model:        ModelHydrogen4,
			BaseURL:      baseURL,
			HTTPClient:   &http.Client{Transport: observerRT},
			PollInterval: time.Millisecond,
			Sleep:        func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())

		transport.New(baseURL).
			Post("/v1beta/models/"+ModelHydrogen4+":batchGenerateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/schema-job-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_RUNNING",
				},
			})

		ctxSchema := &genai.Schema{
			Type:     genai.TypeObject,
			Required: []string{"ctx_field"},
			Properties: map[string]*genai.Schema{
				"ctx_field": {Type: genai.TypeString},
			},
		}
		reqSchema := &genai.Schema{
			Type:     genai.TypeObject,
			Required: []string{"req_field"},
			Properties: map[string]*genai.Schema{
				"req_field": {Type: genai.TypeBoolean},
			},
		}
		ctx := WithMaxOutputTokens(WithResponseSchema(context.Background(), ctxSchema), 4096)
		img := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}

		submitted, err := fgClient.SubmitFrameGridsBatch(ctx, ModelHydrogen4, []BatchFrameGridRequest{
			{
				Images:          [][]byte{img},
				MIMEType:        "image/jpeg",
				Prompt:          "req override",
				ThinkingLevel:   "LOW",
				ResponseSchema:  reqSchema,
				MaxOutputTokens: 8192,
			},
			{
				Images:        [][]byte{img},
				MIMEType:      "image/jpeg",
				Prompt:        "ctx fallback",
				ThinkingLevel: "LOW",
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(submitted.JobName).To(Equal("batches/schema-job-1"))
		Expect(submitted.Done).To(BeFalse())

		reqs := captured.Batch.InputConfig.Requests.Requests
		Expect(reqs).To(HaveLen(2))
		Expect(reqs[0].Request.GenerationConfig.ResponseMIMEType).To(Equal("application/json"))
		Expect(reqs[0].Request.GenerationConfig.MaxOutputTokens).To(Equal(int32(8192)))
		Expect(reqs[0].Request.GenerationConfig.ResponseSchema.Required).To(Equal([]string{"req_field"}))
		Expect(reqs[0].Request.GenerationConfig.ResponseSchema.Properties).To(HaveKey("req_field"))

		Expect(reqs[1].Request.GenerationConfig.ResponseMIMEType).To(Equal("application/json"))
		Expect(reqs[1].Request.GenerationConfig.MaxOutputTokens).To(Equal(int32(4096)))
		Expect(reqs[1].Request.GenerationConfig.ResponseSchema.Required).To(Equal([]string{"ctx_field"}))
		Expect(reqs[1].Request.GenerationConfig.ResponseSchema.Properties).To(HaveKey("ctx_field"))

		transport.New(baseURL).
			Get("/v1beta/batches/schema-job-1").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/schema-job-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_SUCCEEDED",
					"output": map[string]any{
						"inlinedResponses": map[string]any{
							"inlinedResponses": []any{
								map[string]any{
									"response": map[string]any{
										"candidates": []any{
											map[string]any{
												"finishReason": "MAX_TOKENS",
												"content":      map[string]any{"parts": []any{map[string]any{"text": `{"req_field":true`}}},
											},
										},
										"usageMetadata": map[string]any{
											"promptTokenCount":     210,
											"candidatesTokenCount": 8192,
											"totalTokenCount":      8402,
										},
									},
								},
								map[string]any{
									"response": map[string]any{
										"candidates": []any{
											map[string]any{
												"finishReason": "STOP",
												"content":      map[string]any{"parts": []any{map[string]any{"text": `{"ctx_field":"ok"}`}}},
											},
										},
										"usageMetadata": map[string]any{
											"promptTokenCount":     180,
											"candidatesTokenCount": 12,
											"totalTokenCount":      192,
										},
									},
								},
							},
						},
					},
				},
			})

		polled, err := fgClient.PollBatchJob(context.Background(), ModelHydrogen4, "batches/schema-job-1", 2)
		Expect(err).NotTo(HaveOccurred())
		Expect(polled.Done).To(BeTrue())
		Expect(polled.Err).NotTo(HaveOccurred())
		Expect(polled.Results).To(HaveLen(2))
		Expect(polled.Results[0].Err).To(HaveOccurred())
		Expect(polled.Results[0].Err.Error()).To(ContainSubstring("MAX_TOKENS"))
		Expect(polled.Results[0].Usage).NotTo(BeNil())
		Expect(polled.Results[0].Usage.PromptTokens).To(Equal(int32(210)))
		Expect(polled.Results[1].Err).NotTo(HaveOccurred())
		Expect(polled.Results[1].Analysis).To(Equal(`{"ctx_field":"ok"}`))
		Expect(transport.Verify()).To(Succeed())
	})

	It("serializes MEDIUM thinkingConfig with includeThoughts on ModelCarbon4 segment batches and preserves present vs omitted thoughtsTokenCount", func() {
		var captured struct {
			Batch struct {
				InputConfig struct {
					Requests struct {
						Requests []struct {
							Request struct {
								GenerationConfig struct {
									ThinkingConfig struct {
										ThinkingLevel   string `json:"thinkingLevel"`
										IncludeThoughts bool   `json:"includeThoughts"`
										ThinkingBudget  *int32 `json:"thinkingBudget"`
									} `json:"thinkingConfig"`
								} `json:"generationConfig"`
							} `json:"request"`
						} `json:"requests"`
					} `json:"requests"`
				} `json:"inputConfig"`
			} `json:"batch"`
		}
		observerRT := frontierRequestObserver(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/v1beta/models/"+ModelCarbon4+":batchGenerateContent" && req.Body != nil {
				raw, _ := io.ReadAll(req.Body)
				req.Body = io.NopCloser(bytes.NewReader(raw))
				Expect(json.Unmarshal(raw, &captured)).To(Succeed())
			}
			return transport.RoundTrip(req)
		})
		carbonClient, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
			APIKey:          "test-key",
			Model:           ModelCarbon4,
			ThinkingLevel:   "MEDIUM",
			IncludeThoughts: true,
			BaseURL:         baseURL,
			HTTPClient:      &http.Client{Transport: observerRT},
			PollInterval:    time.Millisecond,
			Sleep:           func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())

		transport.New(baseURL).
			Post("/v1beta/models/" + ModelCarbon4 + ":batchGenerateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/carbon-thinking-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_RUNNING",
				},
			})

		transport.New(baseURL).
			Get("/v1beta/batches/carbon-thinking-1").
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name": "batches/carbon-thinking-1",
				"metadata": map[string]any{
					"state": "JOB_STATE_SUCCEEDED",
					"output": map[string]any{
						"inlinedResponses": map[string]any{
							"inlinedResponses": []any{
								map[string]any{
									"response": map[string]any{
										"candidates": []any{
											map[string]any{
												"finishReason": "STOP",
												"content": map[string]any{
													"parts": []any{
														map[string]any{"text": "step-by-step carbon reasoning", "thought": true},
														map[string]any{"text": "Segment 1 clean reps"},
													},
												},
											},
										},
										"usageMetadata": map[string]any{
											"promptTokenCount":     69809,
											"candidatesTokenCount": 8854,
											"thoughtsTokenCount":   6596,
											"totalTokenCount":      85259,
										},
									},
								},
								map[string]any{
									"response": map[string]any{
										"candidates": []any{
											map[string]any{
												"finishReason": "STOP",
												"content": map[string]any{
													"parts": []any{
														map[string]any{"text": "Segment 2 clean reps"},
													},
												},
											},
										},
										"usageMetadata": map[string]any{
											"promptTokenCount":        71910,
											"candidatesTokenCount":    8442,
											"cachedContentTokenCount": 17209,
											"totalTokenCount":         80352,
										},
									},
								},
							},
						},
					},
				},
			})

		results, err := carbonClient.AnalyzeSegmentsBatch(context.Background(), ModelCarbon4, []BatchSegmentRequest{
			{
				FileURI:  "https://generativelanguage.googleapis.com/v1beta/files/vid1",
				MIMEType: "video/mp4",
				Start:    0,
				End:      30 * time.Second,
				FPS:      5.0,
				Prompt:   "Analyze segment 1",
			},
			{
				FileURI:  "https://generativelanguage.googleapis.com/v1beta/files/vid1",
				MIMEType: "video/mp4",
				Start:    30 * time.Second,
				End:      60 * time.Second,
				FPS:      5.0,
				Prompt:   "Analyze segment 2",
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(results).To(HaveLen(2))

		reqs := captured.Batch.InputConfig.Requests.Requests
		Expect(reqs).To(HaveLen(2))
		for _, r := range reqs {
			tc := r.Request.GenerationConfig.ThinkingConfig
			Expect(tc.ThinkingLevel).To(Equal("MEDIUM"))
			Expect(tc.IncludeThoughts).To(BeTrue())
			Expect(tc.ThinkingBudget).To(BeNil())
		}

		Expect(results[0].Err).NotTo(HaveOccurred())
		Expect(results[0].Usage).NotTo(BeNil())
		Expect(results[0].Usage.PromptTokens).To(Equal(int32(69809)))
		Expect(results[0].Usage.CandidateTokens).To(Equal(int32(8854)))
		Expect(results[0].Usage.TotalTokens).To(Equal(int32(85259)))
		Expect(results[0].Usage.Details).NotTo(BeNil())
		Expect(results[0].Usage.Details.Thinking).NotTo(BeNil())
		Expect(*results[0].Usage.Details.Thinking).To(Equal(int64(6596)))
		Expect(results[0].Usage.ThoughtSummary).To(Equal("step-by-step carbon reasoning"))

		Expect(results[1].Err).NotTo(HaveOccurred())
		Expect(results[1].Usage).NotTo(BeNil())
		Expect(results[1].Usage.PromptTokens).To(Equal(int32(71910)))
		Expect(results[1].Usage.CandidateTokens).To(Equal(int32(8442)))
		Expect(results[1].Usage.TotalTokens).To(Equal(int32(80352)))
		Expect(results[1].Usage.Details).NotTo(BeNil())
		Expect(results[1].Usage.Details.Thinking).To(BeNil())
		Expect(results[1].Usage.Details.Cached).NotTo(BeNil())
		Expect(*results[1].Usage.Details.Cached).To(Equal(int64(17209)))
		Expect(results[1].Usage.ThoughtSummary).To(BeEmpty())

		Expect(transport.Verify()).To(Succeed())
	})
})
