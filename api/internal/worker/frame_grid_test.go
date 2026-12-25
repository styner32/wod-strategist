package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/config"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/openai"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
)

func makeSolidFrame(w, h int, c color.RGBA) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

var _ = Describe("frame_grid", func() {
	DescribeTable("formatFrameTimestamp",
		func(d time.Duration, expected string) {
			Expect(formatFrameTimestamp(d)).To(Equal(expected))
		},
		Entry("negative duration clamps to zero", -500*time.Millisecond, "00:00:00.000"),
		Entry("exact 10m24s", 10*time.Minute+24*time.Second, "00:10:24.000"),
		Entry("quarter second step", 10*time.Minute+24*time.Second+250*time.Millisecond, "00:10:24.250"),
		Entry("end of 8s window at 4 FPS", 10*time.Minute+31*time.Second+750*time.Millisecond, "00:10:31.750"),
		Entry("over 1 hour", time.Hour+2*time.Minute+3*time.Second+50*time.Millisecond, "01:02:03.050"),
	)

	DescribeTable("formatFrameSecondsTimestamp",
		func(d time.Duration, expected string) {
			Expect(formatFrameSecondsTimestamp(d)).To(Equal(expected))
		},
		Entry("negative duration clamps to zero", -500*time.Millisecond, "0.00s"),
		Entry("quarter second step", 2*time.Minute+4*time.Second+250*time.Millisecond, "124.25s"),
		Entry("exact 30s", 30*time.Second, "30.00s"),
	)

	Describe("composeFrameGridImages", func() {
		It("composes 32 frames into a single 8x4 contact sheet with burned-in timestamps", func() {
			const (
				tileW = 160
				tileH = 100
			)
			frames := make([]image.Image, 32)
			for i := range frames {
				frames[i] = makeSolidFrame(tileW, tileH, color.RGBA{R: 180, G: 180, B: 180, A: 255})
			}

			baseOffset := 10*time.Minute + 24*time.Second
			sheets, err := composeFrameGridImages(frames, baseOffset, 8*time.Second, FrameGridOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(sheets).To(HaveLen(1))

			sheet := sheets[0]
			Expect(sheet.MIMEType).To(Equal("image/jpeg"))
			Expect(sheet.FrameCount).To(Equal(32))
			Expect(sheet.Cols).To(Equal(8))
			Expect(sheet.Rows).To(Equal(4))
			Expect(sheet.Start).To(Equal(baseOffset))
			Expect(sheet.End).To(Equal(baseOffset + 8*time.Second))

			decoded, err := jpeg.Decode(bytes.NewReader(sheet.ImageBytes))
			Expect(err).NotTo(HaveOccurred())
			Expect(decoded.Bounds().Dx()).To(Equal(8*tileW + 7*defaultFrameGridBorderPx))
			Expect(decoded.Bounds().Dy()).To(Equal(4*tileH + 3*defaultFrameGridBorderPx))
		})

		It("splits intervals longer than 8 seconds (>32 frames at 4 FPS) into multiple sheets", func() {
			frames := make([]image.Image, 40) // 10 seconds at 4 FPS
			for i := range frames {
				frames[i] = makeSolidFrame(120, 80, color.RGBA{R: 120, G: 140, B: 160, A: 255})
			}

			baseOffset := 2 * time.Minute
			sheets, err := composeFrameGridImages(frames, baseOffset, 10*time.Second, FrameGridOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(sheets).To(HaveLen(2))

			Expect(sheets[0].FrameCount).To(Equal(32))
			Expect(sheets[0].Cols).To(Equal(8))
			Expect(sheets[0].Rows).To(Equal(4))
			Expect(sheets[0].Start).To(Equal(2 * time.Minute))
			Expect(sheets[0].End).To(Equal(2*time.Minute + 8*time.Second))

			Expect(sheets[1].FrameCount).To(Equal(8))
			Expect(sheets[1].Cols).To(Equal(8))
			Expect(sheets[1].Rows).To(Equal(1))
			Expect(sheets[1].Start).To(Equal(2*time.Minute + 8*time.Second))
			Expect(sheets[1].End).To(Equal(2*time.Minute + 10*time.Second))

			images := FrameGridImageBytes(sheets)
			Expect(images).To(HaveLen(2))
		})

		It("keeps reanalysis frame grids at or above the minimum FPS and refuses longer intervals", func() {
			// 12 sheets x 32 frames = 384 frames: 192s is the longest interval at 2 FPS.
			Expect(frameGridEligible(192*time.Second, FrameGridOptions{})).To(BeTrue())
			Expect(frameGridEligible(193*time.Second, FrameGridOptions{})).To(BeFalse())
			Expect(frameGridEligible(0, FrameGridOptions{})).To(BeFalse())

			w := &Worker{GeminiClient: &gemini.Client{}}
			_, sheets, usage, err := w.AnalyzeVideoIntervalWithFrameGrids(context.Background(), "unused.mp4", 0, 5*time.Minute, "prompt", gemini.ModelCarbon4, FrameGridOptions{})
			Expect(err).To(MatchError(errFrameGridIntervalTooLong))
			Expect(sheets).To(BeEmpty(), "no sheets lets callers fall back to VideoMetadata analysis")
			Expect(usage).To(BeNil())
		})

		It("adaptively reduces FPS and caps sheet count at MaxSheets for long intervals", func() {
			opts := resolveFrameGridOptionsForDuration(240*time.Second, FrameGridOptions{})
			Expect(opts.MaxSheets).To(Equal(12))
			Expect(opts.FPS).To(BeNumerically("~", 1.6, 0.001))

			frames := make([]image.Image, 100)
			for i := range frames {
				frames[i] = makeSolidFrame(80, 60, color.RGBA{R: 100, G: 100, B: 100, A: 255})
			}
			sheets, err := composeFrameGridImages(frames, 0, 50*time.Second, FrameGridOptions{
				Cols:      4,
				Rows:      4,
				MaxSheets: 2, // max 32 frames across 2 sheets
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(sheets).To(HaveLen(2))
			Expect(sheets[0].FrameCount).To(Equal(16))
			Expect(sheets[1].FrameCount).To(Equal(16))
		})

		It("keeps isolated black frames when FilterIsolatedBlackFrames is disabled by default", func() {
			bright := makeSolidFrame(64, 40, color.RGBA{R: 180, G: 180, B: 180, A: 255})
			black := makeSolidFrame(64, 40, color.RGBA{R: 0, G: 0, B: 0, A: 255})
			sheets, err := composeFrameGridImages([]image.Image{bright, black, bright}, 0, 750*time.Millisecond, FrameGridOptions{FPS: 4.0})
			Expect(err).NotTo(HaveOccurred())
			Expect(sheets).To(HaveLen(1))
			Expect(sheets[0].FrameCount).To(Equal(3))
			Expect(sheets[0].DroppedFrames).To(Equal(0))
		})

		It("drops only strictly interior isolated pure-black frames and preserves boundary frames and true timestamps", func() {
			bright := makeSolidFrame(64, 40, color.RGBA{R: 180, G: 180, B: 180, A: 255})
			black := makeSolidFrame(64, 40, color.RGBA{R: 0, G: 0, B: 0, A: 255})
			baseOffset := 10 * time.Second
			// Indices: 0=black (kept: boundary), 1=bright (10.25s), 2=black (dropped: interior), 3=bright (10.75s), 4=black (kept: boundary)
			sheets, err := composeFrameGridImages(
				[]image.Image{black, bright, black, bright, black},
				baseOffset,
				1250*time.Millisecond,
				FrameGridOptions{FPS: 4.0, FilterIsolatedBlackFrames: true},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(sheets).To(HaveLen(1))
			Expect(sheets[0].FrameCount).To(Equal(4))
			Expect(sheets[0].DroppedFrames).To(Equal(1))
			Expect(sheets[0].Start).To(Equal(baseOffset))
			Expect(sheets[0].End).To(Equal(baseOffset + 1250*time.Millisecond))

			interior, err := composeFrameGridImages(
				[]image.Image{bright, black, bright},
				baseOffset,
				750*time.Millisecond,
				FrameGridOptions{FPS: 4.0, FilterIsolatedBlackFrames: true},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(interior[0].FrameCount).To(Equal(2))
			Expect(interior[0].DroppedFrames).To(Equal(1))
			Expect(interior[0].Start).To(Equal(baseOffset))
			Expect(interior[0].End).To(Equal(baseOffset + 750*time.Millisecond))
		})

		It("preserves consecutive black frames, short (<3) inputs, and dark non-black frames when filtering is enabled", func() {
			bright := makeSolidFrame(64, 40, color.RGBA{R: 180, G: 180, B: 180, A: 255})
			black := makeSolidFrame(64, 40, color.RGBA{R: 0, G: 0, B: 0, A: 255})
			navy := makeSolidFrame(64, 40, color.RGBA{R: 0, G: 0, B: 128, A: 255})
			opts := FrameGridOptions{FPS: 4.0, FilterIsolatedBlackFrames: true}

			consecutive, err := composeFrameGridImages([]image.Image{bright, black, black, bright}, 0, time.Second, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(consecutive[0].FrameCount).To(Equal(4))
			Expect(consecutive[0].DroppedFrames).To(Equal(0))

			allBlack, err := composeFrameGridImages([]image.Image{black, black, black}, 0, 750*time.Millisecond, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(allBlack[0].FrameCount).To(Equal(3))
			Expect(allBlack[0].DroppedFrames).To(Equal(0))

			twoFrames, err := composeFrameGridImages([]image.Image{black, bright}, 0, 500*time.Millisecond, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(twoFrames[0].FrameCount).To(Equal(2))
			Expect(twoFrames[0].DroppedFrames).To(Equal(0))

			darkNavy, err := composeFrameGridImages([]image.Image{bright, navy, bright}, 0, 750*time.Millisecond, opts)
			Expect(err).NotTo(HaveOccurred())
			Expect(darkNavy[0].FrameCount).To(Equal(3))
			Expect(darkNavy[0].DroppedFrames).To(Equal(0))
		})
	})

	Describe("GenerateFrameGrids and AnalyzeVideoIntervalWithFrameGrids", func() {
		It("samples the frames at the displayed half-second boundaries after seeking", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg is required for GenerateFrameGrids")
			}
			// Flash white only at each boundary and the first frame after it.
			path := filepath.Join(GinkgoT().TempDir(), "flashes.mp4")
			output, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i",
				"color=black:s=160x120:r=30:d=2,drawbox=color=white:t=fill:enable='lte(mod(n,15),1)'",
				"-c:v", "libx264", path).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(output))

			opts := FrameGridOptions{FPS: 2, TileWidth: 160, Cols: 2}
			for _, start := range []time.Duration{0, 501 * time.Millisecond} {
				sheets, err := GenerateFrameGrids(context.Background(), path, start, start+time.Second, opts)
				Expect(err).NotTo(HaveOccurred())
				Expect(sheets).To(HaveLen(1))
				Expect(sheets[0].FrameCount).To(Equal(2))
				Expect(sheets[0].Start).To(Equal(start))
				img, err := jpeg.Decode(bytes.NewReader(sheets[0].ImageBytes))
				Expect(err).NotTo(HaveOccurred())
				for _, x := range []int{80, 240 + defaultFrameGridBorderPx} {
					pixel := color.GrayModel.Convert(img.At(x, 90)).(color.Gray)
					Expect(pixel.Y).To(BeNumerically(">", 230), "seek %s at x=%d", start, x)
				}
			}
		})

		It("excludes the end timestamp when the final source frame straddles it", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg is required for GenerateFrameGrids")
			}
			path := filepath.Join(GinkgoT().TempDir(), "fractional-fps.mp4")
			output, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i",
				"color=navy:s=160x120:r=30000/1001:d=2", "-c:v", "libx264", path).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(output))
			sheets, err := GenerateFrameGrids(context.Background(), path, 0, time.Second, FrameGridOptions{FPS: 2})
			Expect(err).NotTo(HaveOccurred())
			Expect(sheets).To(HaveLen(1))
			Expect(sheets[0].FrameCount).To(Equal(2))
		})

		It("extracts multi-sheet frame grids with ffmpeg and sends them to Gemini inline", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg is required for GenerateFrameGrids integration test")
			}

			tmpDir := GinkgoT().TempDir()
			videoPath := filepath.Join(tmpDir, "sample.mp4")
			cmd := exec.Command(
				"ffmpeg", "-v", "error",
				"-f", "lavfi", "-i", "testsrc2=size=320x200:rate=20",
				"-t", "10.5",
				"-c:v", "libx264", "-pix_fmt", "yuv420p",
				"-y", videoPath,
			)
			output, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "ffmpeg test video creation failed: %s", string(output))

			const (
				baseURL = "https://example.test"
				apiKey  = "test-api-key"
			)
			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Post("/v1beta/models/"+gemini.ModelCarbon4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{
								{"text": `{"exercise_type":"Burpee Over Bar","output":"4 reps verified from frame grid"}`},
							},
						},
					}},
					"usageMetadata": map[string]any{
						"promptTokenCount":     2240,
						"candidatesTokenCount": 90,
						"totalTokenCount":      2330,
					},
				})

			client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				Model:      gemini.ModelCarbon4,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			w := &Worker{
				GeminiClient: client,
				logger:       zap.NewNop(),
			}

			// 9.5 seconds at 4 FPS = 38 frames -> 2 sheets (32 frames + 6 frames)
			analysis, sheets, usage, err := w.AnalyzeVideoIntervalWithFrameGrids(
				context.Background(),
				videoPath,
				500*time.Millisecond,
				10*time.Second,
				"Analyze the workout interval.",
				gemini.ModelCarbon4,
				FrameGridOptions{},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(sheets).To(HaveLen(2))
			Expect(sheets[0].FrameCount).To(Equal(32))
			Expect(sheets[1].FrameCount).To(BeNumerically(">", 0))
			Expect(analysis).To(ContainSubstring("Burpee Over Bar"))
			Expect(usage).NotTo(BeNil())
			Expect(usage.TotalTokens).To(Equal(int32(2330)))
			Expect(transport.Verify()).To(Succeed())

			reqBody := string(transport.Requests()[0].Body)
			Expect(reqBody).To(ContainSubstring("00:00:00.500"))
			Expect(reqBody).To(ContainSubstring("MEDIA_RESOLUTION_HIGH"))
		})

		It("formats decimal media seconds badges and overrides thinking level when configured", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg is required for GenerateFrameGrids integration test")
			}

			tmpDir := GinkgoT().TempDir()
			videoPath := filepath.Join(tmpDir, "sample_secs.mp4")
			cmd := exec.Command(
				"ffmpeg", "-v", "error",
				"-f", "lavfi", "-i", "testsrc2=size=320x200:rate=20",
				"-t", "10.0",
				"-c:v", "libx264", "-pix_fmt", "yuv420p",
				"-y", videoPath,
			)
			output, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "ffmpeg test video creation failed: %s", string(output))

			const (
				baseURL = "https://example.test"
				apiKey  = "test-api-key"
			)
			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Post("/v1beta/models/"+gemini.ModelHydrogen4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{
								{"text": `{"version":1,"target_state":"identified","activity_state":"exercise","events":[],"unassessed":[]}`},
							},
						},
					}},
					"usageMetadata": map[string]any{
						"promptTokenCount":     1400,
						"candidatesTokenCount": 40,
						"totalTokenCount":      1440,
					},
				})

			client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
				APIKey:        apiKey,
				BaseURL:       baseURL,
				Model:         gemini.ModelCarbon4,
				ThinkingLevel: "HIGH",
				HTTPClient:    &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			w := &Worker{
				GeminiClient: client,
				logger:       zap.NewNop(),
			}

			analysis, sheets, usage, err := w.AnalyzeVideoIntervalWithFrameGrids(
				context.Background(),
				videoPath,
				2*time.Second,
				10*time.Second,
				"Review interval.",
				gemini.ModelHydrogen4,
				FrameGridOptions{
					FormatSecondsBadge: true,
					ThinkingLevel:      "MEDIUM",
				},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(sheets).To(HaveLen(1))
			Expect(analysis).To(ContainSubstring(`"target_state":"identified"`))
			Expect(usage).NotTo(BeNil())
			Expect(transport.Verify()).To(Succeed())

			reqBody := string(transport.Requests()[0].Body)
			Expect(reqBody).To(ContainSubstring("2.00s ~ 10.00s"))
			Expect(reqBody).To(ContainSubstring("absolute media seconds"))
			Expect(reqBody).To(ContainSubstring(`"thinkingLevel":"MEDIUM"`))
		})
	})

	Describe("OpenAIFrameGrid routing", func() {
		const (
			oaBase  = "https://openai.example.test/v1"
			gemBase = "https://gemini.example.test"
			gemKey  = "gem-test-key"
		)

		DescribeTable("useOpenAIFrameGridForChunk matches workout type against OpenAIFrameGridTasks",
			func(tasks map[string]bool, withClient bool, workoutType string, want bool) {
				var oaClient *openai.Client
				if withClient {
					var err error
					oaClient, err = openai.NewClient(zap.NewNop(), openai.Options{APIKey: "sk-test"})
					Expect(err).NotTo(HaveOccurred())
				}
				w := &Worker{
					OpenAIClient:         oaClient,
					OpenAIFrameGridTasks: tasks,
				}
				Expect(w.useOpenAIFrameGridForChunk(workoutType)).To(Equal(want))
			},
			Entry("disabled when tasks empty", nil, true, WorkoutTypeWarmup, false),
			Entry("disabled when OpenAIClient nil", map[string]bool{config.OpenAIFrameGridTaskChunkAnalysisWarmup: true}, false, WorkoutTypeWarmup, false),
			Entry("warmup enabled under chunk:analysis:warmup", map[string]bool{config.OpenAIFrameGridTaskChunkAnalysisWarmup: true}, true, WorkoutTypeWarmup, true),
			Entry("wod disabled under chunk:analysis:warmup", map[string]bool{config.OpenAIFrameGridTaskChunkAnalysisWarmup: true}, true, WorkoutTypeWOD, false),
			Entry("accessory disabled under chunk:analysis:warmup", map[string]bool{config.OpenAIFrameGridTaskChunkAnalysisWarmup: true}, true, WorkoutTypeAccessory, false),
			Entry("wod enabled under chunk:analysis", map[string]bool{config.OpenAIFrameGridTaskChunkAnalysis: true}, true, WorkoutTypeWOD, true),
			Entry("warmup enabled under chunk:analysis", map[string]bool{config.OpenAIFrameGridTaskChunkAnalysis: true}, true, WorkoutTypeWarmup, true),
		)

		It("routes AnalyzePreparedFrameGrids to OpenAI with high detail and strict json_schema when task is enabled", func() {
			oaTransport := testhelpers.NewMockTransport()
			oaTransport.New(oaBase).
				Post("/v1/responses").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"model":       openai.ModelGPT62Sol,
					"status":      "completed",
					"output_text": `{"target_state":"identified","activity_state":"exercise","events":[],"unassessed":[]}`,
					"usage": map[string]any{
						"input_tokens":  1200,
						"output_tokens": 45,
						"total_tokens":  1245,
					},
				})
			oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
				APIKey:     "sk-test",
				BaseURL:    oaBase,
				HTTPClient: &http.Client{Transport: oaTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			gemTransport := testhelpers.NewMockTransport()
			gemClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
				APIKey:     gemKey,
				BaseURL:    gemBase,
				Model:      gemini.ModelHydrogen4,
				HTTPClient: &http.Client{Transport: gemTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			w := &Worker{
				GeminiClient:                   gemClient,
				OpenAIClient:                   oaClient,
				OpenAIFrameGridTasks:           map[string]bool{config.OpenAIFrameGridTaskActivityReview: true},
				OpenAIFrameGridModel:           openai.ModelGPT62Sol,
				OpenAIFrameGridReasoningEffort: "low",
				logger:                         zap.NewNop(),
			}

			sheets := []FrameGridSheet{{
				ImageBytes: []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x01},
				MIMEType:   "image/jpeg",
				Start:      0,
				End:        10 * time.Second,
				FrameCount: 20,
				Cols:       5,
				Rows:       4,
			}}
			ctx := gemini.WithMaxOutputTokens(
				gemini.WithResponseSchema(context.Background(), video_analysis.BuildMovementObservationsSchema(600)),
				video_analysis.ActivityReviewMaxOutputTokens,
			)
			out, usage, err := w.AnalyzePreparedFrameGrids(ctx, sheets, "review", gemini.ModelHydrogen4, FrameGridOptions{
				Task:               config.OpenAIFrameGridTaskActivityReview,
				SchemaName:         "activity_review_observations",
				FormatSecondsBadge: true,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring(`"target_state":"identified"`))
			Expect(usage.Model).To(Equal(openai.ModelGPT62Sol))
			Expect(oaTransport.Verify()).To(Succeed())
			Expect(gemTransport.Requests()).To(BeEmpty())

			var sent map[string]any
			Expect(json.Unmarshal(oaTransport.Requests()[0].Body, &sent)).To(Succeed())
			Expect(sent["model"]).To(Equal(openai.ModelGPT62Sol))
			Expect(sent["max_output_tokens"]).To(Equal(float64(video_analysis.ActivityReviewMaxOutputTokens)))
			content := sent["input"].([]any)[0].(map[string]any)["content"].([]any)
			Expect(content).To(HaveLen(2))
			Expect(content[0].(map[string]any)["type"]).To(Equal("input_text"))
			Expect(content[1].(map[string]any)["detail"]).To(Equal("high"))
			fmtCfg := sent["text"].(map[string]any)["format"].(map[string]any)
			Expect(fmtCfg["type"]).To(Equal("json_schema"))
			Expect(fmtCfg["name"]).To(Equal("activity_review_observations"))
			Expect(fmtCfg["strict"]).To(BeTrue())
		})

		It("falls back from OpenAI to Gemini on upstream failure and reports primary usage", func() {
			oaTransport := testhelpers.NewMockTransport()
			oaTransport.New(oaBase).
				Post("/v1/responses").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"model":              openai.ModelGPT62Sol,
					"status":             "incomplete",
					"incomplete_details": map[string]any{"reason": "max_output_tokens"},
					"output_text":        "{",
					"usage": map[string]any{
						"input_tokens":  900,
						"output_tokens": 512,
						"total_tokens":  1412,
					},
				})
			oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
				APIKey:     "sk-test",
				BaseURL:    oaBase,
				HTTPClient: &http.Client{Transport: oaTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			gemTransport := testhelpers.NewMockTransport()
			gemTransport.New(gemBase).
				Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{
								{"text": `{"target_state":"identified","activity_state":"exercise","events":[],"unassessed":[]}`},
							},
						},
					}},
					"usageMetadata": map[string]any{
						"promptTokenCount":     1100,
						"candidatesTokenCount": 40,
						"totalTokenCount":      1140,
					},
				})
			gemClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
				APIKey:     gemKey,
				BaseURL:    gemBase,
				Model:      gemini.ModelCarbon4,
				HTTPClient: &http.Client{Transport: gemTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			w := &Worker{
				GeminiClient:         gemClient,
				OpenAIClient:         oaClient,
				OpenAIFrameGridTasks: map[string]bool{config.OpenAIFrameGridTaskActivityReview: true},
				logger:               zap.NewNop(),
			}
			sheets := []FrameGridSheet{{
				ImageBytes: []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x01},
				MIMEType:   "image/jpeg",
				Start:      0,
				End:        10 * time.Second,
				FrameCount: 20,
				Cols:       5,
				Rows:       4,
			}}

			var fallbackUsages []*gemini.TokenUsage
			out, usage, err := w.AnalyzePreparedFrameGrids(context.Background(), sheets, "review", gemini.ModelHydrogen4, FrameGridOptions{
				Task: config.OpenAIFrameGridTaskActivityReview,
				OnFallbackUsage: func(u *gemini.TokenUsage) {
					fallbackUsages = append(fallbackUsages, u)
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring(`"target_state":"identified"`))
			Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
			Expect(fallbackUsages).To(HaveLen(1))
			Expect(fallbackUsages[0].Model).To(Equal(openai.ModelGPT62Sol))
			Expect(fallbackUsages[0].TotalTokens).To(Equal(int32(1412)))
			Expect(oaTransport.Verify()).To(Succeed())
			Expect(gemTransport.Verify()).To(Succeed())
		})

		It("does not fall back to Gemini when context is cancelled", func() {
			oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{APIKey: "sk-test", BaseURL: oaBase})
			Expect(err).NotTo(HaveOccurred())

			gemTransport := testhelpers.NewMockTransport()
			gemClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
				APIKey:     gemKey,
				BaseURL:    gemBase,
				HTTPClient: &http.Client{Transport: gemTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			w := &Worker{
				GeminiClient:         gemClient,
				OpenAIClient:         oaClient,
				OpenAIFrameGridTasks: map[string]bool{config.OpenAIFrameGridTaskActivityReview: true},
				logger:               zap.NewNop(),
			}
			sheets := []FrameGridSheet{{
				ImageBytes: []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x01},
				MIMEType:   "image/jpeg",
				Start:      0,
				End:        5 * time.Second,
				FrameCount: 10,
				Cols:       5,
				Rows:       4,
			}}

			cancelledCtx, cancel := context.WithCancel(context.Background())
			cancel()
			_, _, err = w.AnalyzePreparedFrameGrids(cancelledCtx, sheets, "review", gemini.ModelHydrogen4, FrameGridOptions{
				Task: config.OpenAIFrameGridTaskActivityReview,
			})
			Expect(err).To(MatchError(ContainSubstring("context canceled")))
			Expect(gemTransport.Requests()).To(BeEmpty())
		})

		It("caps primary OpenAI timeout below parent deadline and falls back to Gemini cleanly", func() {
			oaCalls := 0
			oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
				APIKey:  "sk-test",
				BaseURL: oaBase,
				HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					oaCalls++
					<-req.Context().Done()
					return nil, req.Context().Err()
				})},
			})
			Expect(err).NotTo(HaveOccurred())

			gemTransport := testhelpers.NewMockTransport()
			gemTransport.New(gemBase).
				Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{
								{"text": `{"target_state":"identified","activity_state":"rest","events":[],"unassessed":[]}`},
							},
						},
					}},
					"usageMetadata": map[string]any{
						"promptTokenCount":     800,
						"candidatesTokenCount": 30,
						"totalTokenCount":      830,
					},
				})
			gemClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
				APIKey:     gemKey,
				BaseURL:    gemBase,
				HTTPClient: &http.Client{Transport: gemTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			w := &Worker{
				GeminiClient:                  gemClient,
				OpenAIClient:                  oaClient,
				OpenAIFrameGridTasks:          map[string]bool{config.OpenAIFrameGridTaskActivityReview: true},
				openAIFrameGridPrimaryTimeout: 40 * time.Millisecond,
				logger:                        zap.NewNop(),
			}
			sheets := []FrameGridSheet{{
				ImageBytes: []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x01},
				MIMEType:   "image/jpeg",
				Start:      0,
				End:        5 * time.Second,
				FrameCount: 10,
				Cols:       5,
				Rows:       4,
			}}

			parentCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Now()
			out, usage, err := w.AnalyzePreparedFrameGrids(parentCtx, sheets, "review", gemini.ModelHydrogen4, FrameGridOptions{
				Task: config.OpenAIFrameGridTaskActivityReview,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second))
			Expect(oaCalls).To(Equal(1))
			Expect(out).To(ContainSubstring(`"activity_state":"rest"`))
			Expect(usage.Model).To(Equal(gemini.ModelHydrogen4))
			Expect(gemTransport.Verify()).To(Succeed())
		})

		It("bounds openAIPrimaryCallContext to half of remaining deadline when smaller than cap", func() {
			parentCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()

			oaCtx, oaCancel := openAIPrimaryCallContext(parentCtx, true, 90*time.Second)
			defer oaCancel()
			oaDeadline, ok := oaCtx.Deadline()
			Expect(ok).To(BeTrue())
			parentDeadline, _ := parentCtx.Deadline()
			Expect(oaDeadline).To(BeTemporally("<", parentDeadline))

			noFallbackCtx, noFallbackCancel := openAIPrimaryCallContext(parentCtx, false, 40*time.Millisecond)
			defer noFallbackCancel()
			nfDeadline, _ := noFallbackCtx.Deadline()
			Expect(nfDeadline).To(Equal(parentDeadline))
		})
	})

	Describe("buildFrameGridPromptContext and buildChunkFrameGridPayload", func() {
		It("distinguishes chunk-local 0.00s badges from absolute media seconds", func() {
			sheet := []FrameGridSheet{{
				ImageBytes: []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x01},
				MIMEType:   "image/jpeg",
				Start:      0,
				End:        10 * time.Second,
				FrameCount: 20,
				Cols:       5,
				Rows:       4,
			}}
			zero := time.Duration(0)
			chunkText := buildFrameGridPromptContext(sheet, FrameGridOptions{
				FPS:                2.0,
				Cols:               5,
				Rows:               4,
				FormatSecondsBadge: true,
				TimestampOffset:    &zero,
			})
			Expect(chunkText).To(ContainSubstring("chunk-relative seconds (e.g., 0.00s, 4.50s)"))
			Expect(chunkText).NotTo(ContainSubstring("absolute media seconds"))

			reviewText := buildFrameGridPromptContext(sheet, FrameGridOptions{
				FPS:                2.0,
				Cols:               5,
				Rows:               4,
				FormatSecondsBadge: true,
			})
			Expect(reviewText).To(ContainSubstring("absolute media seconds (e.g., 124.25s)"))

			images, emptyKeyframePrompt := buildChunkFrameGridPayload(sheet, FrameGridOptions{
				FPS:                2.0,
				Cols:               5,
				Rows:               4,
				FormatSecondsBadge: true,
				TimestampOffset:    &zero,
			}, "Analyze.", nil, 5*time.Second, nil)
			Expect(images).To(HaveLen(1))
			Expect(emptyKeyframePrompt).To(ContainSubstring("set target_person.boxes to []"))
			Expect(emptyKeyframePrompt).NotTo(ContainSubstring("standalone raw frame at t="))
		})

		It("notes omitted isolated black frames and warns against assuming uniform step spacing", func() {
			unmodified := []FrameGridSheet{{Start: 0, End: 10 * time.Second, FrameCount: 40, Cols: 8, Rows: 4}}
			unmodifiedText := buildFrameGridPromptContext(unmodified, FrameGridOptions{FPS: 4.0, FormatSecondsBadge: true})
			Expect(unmodifiedText).To(ContainSubstring("250ms step"))
			Expect(unmodifiedText).NotTo(ContainSubstring("omitted"))

			filtered := []FrameGridSheet{
				{Start: 0, End: 8 * time.Second, FrameCount: 31, DroppedFrames: 2, Cols: 8, Rows: 4},
				{Start: 8 * time.Second, End: 10 * time.Second, FrameCount: 7, Cols: 8, Rows: 4},
			}
			for _, fmtSecs := range []bool{true, false} {
				text := buildFrameGridPromptContext(filtered, FrameGridOptions{FPS: 4.0, FormatSecondsBadge: fmtSecs})
				Expect(text).To(ContainSubstring("nominal 250ms step; 2 isolated black transition frame(s) omitted"))
				Expect(text).To(ContainSubstring("Do not assume uniform step spacing between adjacent tiles"))
			}
		})
	})

	DescribeTable("shouldFallbackOpenAIActivityReviewParse switches retry to Gemini once",
		func(stage string, attempt int, usedOpenAI, hasGemini, alreadyForced bool, wantSwitch bool, wantDelay time.Duration) {
			gotSwitch, gotDelay := shouldFallbackOpenAIActivityReviewParse(stage, attempt, usedOpenAI, hasGemini, alreadyForced, nil, activityReviewRetryDelay(context.Background(), stage, attempt, context.DeadlineExceeded))
			Expect(gotSwitch).To(Equal(wantSwitch))
			Expect(gotDelay).To(Equal(wantDelay))
		},
		Entry("attempt 1 OpenAI parse error switches to Gemini", "parse", 1, true, true, false, true, activityReviewParseRetryDelay),
		Entry("attempt 2 OpenAI parse error after prior AI retry still grants 1 Gemini attempt", "parse", 2, true, true, false, true, activityReviewParseRetryDelay),
		Entry("attempt 2 Gemini parse error stops retrying", "parse", 2, false, true, true, false, time.Duration(0)),
		Entry("attempt 3 OpenAI parse error respects max window attempts", "parse", 3, true, true, false, false, time.Duration(0)),
		Entry("ai_call stage does not mark parse fallback", "ai_call", 1, true, true, false, false, 5*time.Second),
		Entry("no Gemini client cannot fallback", "parse", 1, true, false, false, false, activityReviewParseRetryDelay),
	)

	DescribeTable("reanalysisModelMatches matches snapshot model IDs safely",
		func(stored, requested string, want bool) {
			Expect(reanalysisModelMatches(stored, requested)).To(Equal(want))
		},
		Entry("exact match", "gpt-6.2-sol", "gpt-6.2-sol", true),
		Entry("dated OpenAI snapshot matches base model", "gpt-6.2-sol-2026-10-01", "gpt-6.2-sol", true),
		Entry("dated Gemini snapshot matches base model", "gemini-4-hydrogen-001", "gemini-4-hydrogen", true),
		Entry("distinct OpenAI variant rejected", "gpt-6-luna", "gpt-6", false),
		Entry("distinct Gemini lite variant rejected", "gemini-3.5-flash-lite", "gemini-3.5-flash", false),
		Entry("empty stored model allowed", "", "gpt-6.2-sol", true),
		Entry("different model family rejected", "gemini-4-carbon", "gpt-6.2-sol", false),
	)

	Describe("analyzeChunkWithFrameGridOrGemini", func() {
		const (
			oaBase  = "https://openai.example.test/v1"
			gemBase = "https://gemini.example.test"
			gemKey  = "gem-test-key"
		)

		makeChunkVideo := func() string {
			tmpDir := GinkgoT().TempDir()
			videoPath := filepath.Join(tmpDir, "chunk.mp4")
			cmd := exec.Command(
				"ffmpeg", "-v", "error",
				"-f", "lavfi", "-i", "testsrc2=size=320x200:rate=20",
				"-t", "10.0",
				"-c:v", "libx264", "-pix_fmt", "yuv420p",
				"-y", videoPath,
			)
			output, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "ffmpeg chunk creation failed: %s", string(output))
			return videoPath
		}

		validChunkJSON := `{
			"has_exercise": true,
			"exercise_type": "Shoulder Pass-through",
			"coaching_feedback": "어깨가 들리지 않도록 견갑을 안정적으로 유지하세요.",
			"observed_signals": {
				"movement": "Shoulder Pass-through",
				"activity_state": "exercise",
				"set_duration_s": 8.0,
				"rep_count": 4,
				"avg_cadence_s": 2.0,
				"exertion_estimate": "low",
				"form_issues_seen": [],
				"fatigue_visually_established": false,
				"fatigue_evidence_types": [],
				"fatigue_evidence": []
			},
			"target_person": {
				"matched_cues": [],
				"ambiguous": false,
				"confidence": 0.92,
				"boxes": [{"t": 5.0, "box_2d": [100, 300, 900, 700]}],
				"frame_region": "center",
				"station": "floor"
			},
			"capture_assessment": {
				"state": "good",
				"issue": null,
				"evidence": "전신이 중앙에 선명하게 보임",
				"advice": {"ko": "", "en": ""}
			},
			"movement_observations": {
				"target_state": "identified",
				"activity_state": "exercise",
				"events": [{
					"movement": "Shoulder Pass-through",
					"unit": "reps",
					"start_secs": 1.0,
					"end_secs": 3.0,
					"complete": true,
					"evidence": "1.00s~3.00s 1회 완료"
				}],
				"unassessed": []
			}
		}`

		mockChunkGemini := func(gemTransport *testhelpers.MockTransport, responseJSON string) {
			gemTransport.New(gemBase).
				Post("/upload/v1beta/files").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", gemBase+"/upload-session").
				JSON(map[string]any{})
			gemTransport.New(gemBase).
				Post("/upload-session").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name":     "files/mock-chunk",
						"uri":      gemBase + "/files/mock-chunk",
						"mimeType": "video/mp4",
					},
				})
			gemTransport.New(gemBase).
				Get("/v1beta/files/mock-chunk").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/mock-chunk",
					"state": "ACTIVE",
				})
			gemTransport.New(gemBase).
				Post("/v1beta/models/" + gemini.ModelHelium + ":generateContent").
				MatchBodyContains(`"mediaProcessing":"STATIC"`).
				MatchBodyContains(`"thinkingLevel":"LOW"`).
				MatchBodyContains(`"videoMetadata":{"fps":2}`).
				MatchBodyContains(`"maxOutputTokens":4096`).
				MatchBodyContains(`"responseMimeType":"application/json"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": responseJSON}},
						},
					}},
					"usageMetadata": map[string]any{
						"promptTokenCount":     2200,
						"candidatesTokenCount": 140,
						"totalTokenCount":      2340,
					},
				})
			gemTransport.New(gemBase).
				Delete("/v1beta/files/mock-chunk").
				Reply(http.StatusOK).
				JSON(map[string]any{})
		}

		newChunkGeminiClient := func(gemTransport *testhelpers.MockTransport) *gemini.Client {
			return newTestGeminiClient(gemTransport, func(opts *gemini.Options) {
				opts.APIKey = gemKey
				opts.BaseURL = gemBase
				opts.ChunkFPS = 2
				opts.ThinkingLevelChunk = "LOW"
			})
		}

		It("routes warmup chunk to OpenAI with contact sheet + mid-chunk keyframe and passes ParseChunkResponseStrict", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg is required for analyzeChunkWithFrameGridOrGemini test")
			}

			videoPath := makeChunkVideo()
			oaTransport := testhelpers.NewMockTransport()
			oaTransport.New(oaBase).
				Post("/v1/responses").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"model":       openai.ModelGPT62Sol,
					"status":      "completed",
					"output_text": validChunkJSON,
					"usage": map[string]any{
						"input_tokens":  1900,
						"output_tokens": 160,
						"total_tokens":  2060,
					},
				})
			oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
				APIKey:     "sk-test",
				BaseURL:    oaBase,
				HTTPClient: &http.Client{Transport: oaTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			gemTransport := testhelpers.NewMockTransport()
			gemClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
				APIKey:       gemKey,
				BaseURL:      gemBase,
				HTTPClient:   &http.Client{Transport: gemTransport},
				PollInterval: time.Millisecond,
				Sleep:        func(time.Duration) {},
			})
			Expect(err).NotTo(HaveOccurred())

			w := &Worker{
				GeminiClient:                   gemClient,
				OpenAIClient:                   oaClient,
				ChunkFPS:                       2.0,
				OpenAIFrameGridTasks:           map[string]bool{config.OpenAIFrameGridTaskChunkAnalysisWarmup: true},
				OpenAIFrameGridModel:           openai.ModelGPT62Sol,
				OpenAIFrameGridReasoningEffort: "low",
				logger:                         zap.NewNop(),
			}

			var live liveChunkRun
			analysis, usage, err := w.analyzeChunkWithFrameGridOrGemini(
				context.Background(),
				"WARMUP-20261216-01M9TESTCHUNK00000000000",
				1,
				WorkoutTypeWarmup,
				videoPath,
				"Analyze warmup chunk.",
				nil,
				&live,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(live.durationSecs).To(BeNumerically("~", 10.0, 0.25))
			Expect(live.framePrep).To(BeNumerically(">", 0))
			Expect(live.openAI).To(BeNumerically(">", 0))
			Expect(usage.Model).To(Equal(openai.ModelGPT62Sol))
			Expect(oaTransport.Verify()).To(Succeed())
			Expect(gemTransport.Requests()).To(BeEmpty())

			parsed, err := video_analysis.ParseChunkResponseStrict(analysis, video_analysis.ParseChunkOptions{
				DurationSecs: 10.0,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(parsed.ExerciseType).To(Equal("Shoulder Pass-through"))

			var sent map[string]any
			Expect(json.Unmarshal(oaTransport.Requests()[0].Body, &sent)).To(Succeed())
			Expect(sent["max_output_tokens"]).To(Equal(float64(video_analysis.ChunkMaxOutputTokens)))
			content := sent["input"].([]any)[0].(map[string]any)["content"].([]any)
			// 1 prompt text + 1 contact sheet (20 frames at 2 FPS on 5x4 grid) + 1 mid-chunk keyframe.
			Expect(content).To(HaveLen(3))
			Expect(content[0].(map[string]any)["type"]).To(Equal("input_text"))
			Expect(content[1].(map[string]any)["detail"]).To(Equal("high"))
			Expect(content[2].(map[string]any)["detail"]).To(Equal("high"))
			promptText := content[0].(map[string]any)["text"].(string)
			Expect(promptText).To(ContainSubstring("standalone raw frame"))
			Expect(promptText).To(ContainSubstring("box_2d"))
		})

		It("keeps WOD chunk on Gemini when only chunk:analysis:warmup is enabled", func() {
			tmpDir := GinkgoT().TempDir()
			videoPath := filepath.Join(tmpDir, "wod_chunk.mp4")
			Expect(os.WriteFile(videoPath, []byte("mock-mp4"), 0o644)).To(Succeed())

			oaTransport := testhelpers.NewMockTransport()
			oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
				APIKey:     "sk-test",
				BaseURL:    oaBase,
				HTTPClient: &http.Client{Transport: oaTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			gemTransport := testhelpers.NewMockTransport()
			mockChunkGemini(gemTransport, validChunkJSON)
			gemClient := newChunkGeminiClient(gemTransport)

			w := &Worker{
				GeminiClient:         gemClient,
				OpenAIClient:         oaClient,
				OpenAIFrameGridTasks: map[string]bool{config.OpenAIFrameGridTaskChunkAnalysisWarmup: true},
				logger:               zap.NewNop(),
			}

			analysis, usage, err := w.analyzeChunkWithFrameGridOrGemini(
				context.Background(),
				"WOD-20261216-01M9TESTCHUNK00000000000000",
				1,
				WorkoutTypeWOD,
				videoPath,
				"Analyze wod chunk.",
				nil,
				nil,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(usage.Model).To(Equal(gemini.ModelHelium))
			Expect(analysis).To(ContainSubstring("Shoulder Pass-through"))
			Expect(oaTransport.Requests()).To(BeEmpty())
			Expect(gemTransport.Verify()).To(Succeed())
		})

		Context("OpenAI primary and Gemini fallback", Ordered, ContinueOnFailure, func() {
			var (
				w                         *Worker
				videoPath                 string
				oaTransport, gemTransport *testhelpers.MockTransport
				budget                    time.Duration
			)

			BeforeAll(func() {
				if !hasFfmpeg() {
					Skip("ffmpeg is required for chunk fallback tests")
				}
				videoPath = makeChunkVideo()
				oaTransport = testhelpers.NewMockTransport()
				gemTransport = testhelpers.NewMockTransport()
				oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
					APIKey:  "sk-test",
					BaseURL: oaBase,
					HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						deadline, ok := req.Context().Deadline()
						Expect(ok).To(BeTrue())
						budget = time.Until(deadline)
						if w.openAIFrameGridPrimaryTimeout > 0 {
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
						return oaTransport.RoundTrip(req)
					})},
				})
				Expect(err).NotTo(HaveOccurred())
				w = &Worker{
					GeminiClient:         newChunkGeminiClient(gemTransport),
					OpenAIClient:         oaClient,
					OpenAIFrameGridTasks: map[string]bool{config.OpenAIFrameGridTaskChunkAnalysisWarmup: true},
					logger:               zap.NewNop(),
				}
			})

			BeforeEach(func() {
				budget = 0
				w.openAIFrameGridPrimaryTimeout = 0
				oaTransport.Reset()
				gemTransport.Reset()
				mockChunkGemini(gemTransport, validChunkJSON)
			})

			expectFallback := func(live *liveChunkRun) {
				parent, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
				defer cancel()
				analysis, usage, err := w.analyzeChunkWithFrameGridOrGemini(
					parent, "WARMUP-20261216-01M9TESTFALLBACK00000000", 1,
					WorkoutTypeWarmup, videoPath, "Analyze warmup chunk.", nil, live,
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(parent.Err()).NotTo(HaveOccurred())
				Expect(usage.Model).To(Equal(gemini.ModelHelium))
				Expect(analysis).To(ContainSubstring("Shoulder Pass-through"))
				Expect(oaTransport.Verify()).To(Succeed())
				Expect(gemTransport.Verify()).To(Succeed())
			}

			It("uses a 20 second primary budget for live chunks and discards incomplete output", func() {
				oaTransport.New(oaBase).Post("/v1/responses").Reply(http.StatusOK).
					JSON(map[string]any{
						"status":             "incomplete",
						"incomplete_details": map[string]any{"reason": "max_output_tokens"},
						"output_text":        "truncated",
					})
				expectFallback(&liveChunkRun{})
				Expect(budget).To(BeNumerically("~", 20*time.Second, time.Second))
			})

			It("reserves the normal primary budget for server split chunks before fallback", func() {
				oaTransport.New(oaBase).Post("/v1/responses").Reply(http.StatusInternalServerError).
					JSON(map[string]any{"error": map[string]any{"message": "openai temporary failure"}})
				expectFallback(nil)
				Expect(budget).To(BeNumerically("~", 90*time.Second, time.Second))
			})

			It("runs Gemini on the live parent after the OpenAI child deadline expires", func() {
				w.openAIFrameGridPrimaryTimeout = 40 * time.Millisecond
				expectFallback(&liveChunkRun{})
				Expect(budget).To(BeNumerically(">", 0))
				Expect(budget).To(BeNumerically("<=", 40*time.Millisecond))
			})
		})

		It("attaches session-scoped prompt_cache_key on OpenAI chunk frame-grid requests", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg is required for analyzeChunkWithFrameGridOrGemini test")
			}

			videoPath := makeChunkVideo()
			oaTransport := testhelpers.NewMockTransport()
			oaTransport.New(oaBase).
				Post("/v1/responses").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"model":       openai.ModelGPT62Sol,
					"status":      "completed",
					"output_text": validChunkJSON,
					"usage": map[string]any{
						"input_tokens":  1900,
						"output_tokens": 160,
						"total_tokens":  2060,
					},
				})
			oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
				APIKey:     "sk-test",
				BaseURL:    oaBase,
				HTTPClient: &http.Client{Transport: oaTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			w := &Worker{
				OpenAIClient:         oaClient,
				ChunkFPS:             2.0,
				OpenAIFrameGridTasks: map[string]bool{config.OpenAIFrameGridTaskChunkAnalysisWarmup: true},
				OpenAIFrameGridModel: openai.ModelGPT62Sol,
				logger:               zap.NewNop(),
			}

			sessionID := "WARMUP-20261217-01MA1CACHETEST000000000"
			_, _, err = w.analyzeChunkWithFrameGridOrGemini(
				context.Background(),
				sessionID,
				1,
				WorkoutTypeWarmup,
				videoPath,
				"Analyze warmup chunk.",
				nil,
				nil,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(oaTransport.Verify()).To(Succeed())

			var sent map[string]any
			Expect(json.Unmarshal(oaTransport.Requests()[0].Body, &sent)).To(Succeed())
			Expect(sent["prompt_cache_key"]).To(Equal("chunk:" + sessionID))
		})

		It("forwards PromptCacheKey on AnalyzePreparedFrameGrids requests", func() {
			oaTransport := testhelpers.NewMockTransport()
			oaTransport.New(oaBase).
				Post("/v1/responses").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"model":       openai.ModelGPT62Sol,
					"status":      "completed",
					"output_text": `{"target_state":"identified","activity_state":"exercise","events":[],"unassessed":[]}`,
					"usage": map[string]any{
						"input_tokens":  1200,
						"output_tokens": 45,
						"total_tokens":  1245,
					},
				})
			oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
				APIKey:     "sk-test",
				BaseURL:    oaBase,
				HTTPClient: &http.Client{Transport: oaTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			w := &Worker{
				OpenAIClient:         oaClient,
				OpenAIFrameGridTasks: map[string]bool{config.OpenAIFrameGridTaskActivityReview: true},
				OpenAIFrameGridModel: openai.ModelGPT62Sol,
				logger:               zap.NewNop(),
			}

			sheets := []FrameGridSheet{{
				ImageBytes: []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x01},
				MIMEType:   "image/jpeg",
				Start:      0,
				End:        10 * time.Second,
				FrameCount: 20,
				Cols:       5,
				Rows:       4,
			}}
			_, _, err = w.AnalyzePreparedFrameGrids(context.Background(), sheets, "review", gemini.ModelHydrogen4, FrameGridOptions{
				Task:           config.OpenAIFrameGridTaskActivityReview,
				SchemaName:     "activity_review_observations",
				PromptCacheKey: "review:WOD-20261217-TESTKEY",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(oaTransport.Verify()).To(Succeed())

			var sent map[string]any
			Expect(json.Unmarshal(oaTransport.Requests()[0].Body, &sent)).To(Succeed())
			Expect(sent["prompt_cache_key"]).To(Equal("review:WOD-20261217-TESTKEY"))
		})

		It("splits DeveloperPrompt into explicit developer cache block for OpenAI and preserves full prompt on Gemini fallback", func() {
			oaTransport := testhelpers.NewMockTransport()
			oaTransport.New(oaBase).
				Post("/v1/responses").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"model":       openai.ModelGPT62Sol,
					"status":      "completed",
					"output_text": `{"target_state":"identified","activity_state":"exercise","events":[],"unassessed":[]}`,
					"usage": map[string]any{
						"input_tokens":  2000,
						"output_tokens": 45,
						"total_tokens":  2045,
						"input_tokens_details": map[string]any{
							"cached_tokens":      1200,
							"cache_write_tokens": 1300,
						},
					},
				})
			oaTransport.New(oaBase).
				Post("/v1/responses").
				Reply(http.StatusInternalServerError).
				JSON(map[string]any{"error": map[string]any{"message": "upstream failure"}})

			oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
				APIKey:     "sk-test",
				BaseURL:    oaBase,
				HTTPClient: &http.Client{Transport: oaTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			gemTransport := testhelpers.NewMockTransport()
			gemTransport.New(gemBase).
				Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []any{map[string]any{
						"content": map[string]any{"parts": []any{map[string]string{"text": `{"target_state":"identified","activity_state":"rest","events":[],"unassessed":[]}`}}},
					}},
					"usageMetadata": map[string]any{"promptTokenCount": 500, "candidatesTokenCount": 20, "totalTokenCount": 520},
				})
			gemClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
				APIKey:     gemKey,
				BaseURL:    gemBase,
				HTTPClient: &http.Client{Transport: gemTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			w := &Worker{
				GeminiClient:         gemClient,
				OpenAIClient:         oaClient,
				OpenAIFrameGridTasks: map[string]bool{config.OpenAIFrameGridTaskActivityReview: true},
				OpenAIFrameGridModel: openai.ModelGPT62Sol,
				logger:               zap.NewNop(),
			}

			sheets := []FrameGridSheet{{
				ImageBytes: []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x01},
				MIMEType:   "image/jpeg",
				Start:      0,
				End:        10 * time.Second,
				FrameCount: 20,
				Cols:       5,
				Rows:       4,
			}}
			staticPrefix := "## Static Activity Rules"
			dynamicWindow := "\n\n## Review Window\n0-10s"

			_, usage, err := w.AnalyzePreparedFrameGrids(context.Background(), sheets, staticPrefix+dynamicWindow, gemini.ModelHydrogen4, FrameGridOptions{
				Task:            config.OpenAIFrameGridTaskActivityReview,
				SchemaName:      "activity_review_observations",
				PromptCacheKey:  "review:WOD-SPLIT",
				DeveloperPrompt: staticPrefix,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(*usage.Details.Cached).To(Equal(int64(1200)))

			var sent map[string]any
			Expect(json.Unmarshal(oaTransport.Requests()[0].Body, &sent)).To(Succeed())
			Expect(sent["prompt_cache_options"]).To(Equal(map[string]any{"mode": "explicit"}))
			inputArr := sent["input"].([]any)
			Expect(inputArr).To(HaveLen(2))
			devMsg := inputArr[0].(map[string]any)
			Expect(devMsg["role"]).To(Equal("developer"))
			Expect(devMsg["content"].([]any)[0].(map[string]any)["text"]).To(Equal(staticPrefix))
			Expect(devMsg["content"].([]any)[0].(map[string]any)["prompt_cache_breakpoint"]).To(Equal(map[string]any{"mode": "explicit"}))
			userMsg := inputArr[1].(map[string]any)
			Expect(userMsg["role"]).To(Equal("user"))
			userText := userMsg["content"].([]any)[0].(map[string]any)["text"].(string)
			Expect(userText).To(ContainSubstring("## Review Window"))
			Expect(userText).NotTo(ContainSubstring("## Static Activity Rules"))

			// Second request fails OpenAI and must forward full combined prompt to Gemini fallback.
			_, gemUsage, err := w.AnalyzePreparedFrameGrids(context.Background(), sheets, staticPrefix+dynamicWindow, gemini.ModelHydrogen4, FrameGridOptions{
				Task:            config.OpenAIFrameGridTaskActivityReview,
				DeveloperPrompt: staticPrefix,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(gemUsage.Model).To(Equal(gemini.ModelHydrogen4))
			Expect(gemTransport.Requests()).To(HaveLen(1))
			gemBody := string(gemTransport.Requests()[0].Body)
			Expect(gemBody).To(ContainSubstring("## Static Activity Rules"))
			Expect(gemBody).To(ContainSubstring("## Review Window"))
			Expect(oaTransport.Verify()).To(Succeed())
			Expect(gemTransport.Verify()).To(Succeed())
		})

		It("splits static and dynamic chunk prompts in analyzeChunkWithFrameGridOrGeminiSplit", func() {
			if !hasFfmpeg() {
				Skip("ffmpeg is required for analyzeChunkWithFrameGridOrGemini test")
			}

			videoPath := makeChunkVideo()
			oaTransport := testhelpers.NewMockTransport()
			oaTransport.New(oaBase).
				Post("/v1/responses").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"model":       openai.ModelGPT62Sol,
					"status":      "completed",
					"output_text": validChunkJSON,
					"usage": map[string]any{
						"input_tokens":  3900,
						"output_tokens": 160,
						"total_tokens":  4060,
					},
				})
			oaClient, err := openai.NewClient(zap.NewNop(), openai.Options{
				APIKey:     "sk-test",
				BaseURL:    oaBase,
				HTTPClient: &http.Client{Transport: oaTransport},
			})
			Expect(err).NotTo(HaveOccurred())

			w := &Worker{
				OpenAIClient:         oaClient,
				ChunkFPS:             2.0,
				OpenAIFrameGridTasks: map[string]bool{config.OpenAIFrameGridTaskChunkAnalysisWarmup: true},
				OpenAIFrameGridModel: openai.ModelGPT62Sol,
				logger:               zap.NewNop(),
			}

			staticPrefix := "## Static Chunk Session Instructions"
			dynamicSuffix := "\n\n## Chunk Heart Rate Reference\n- Received HR: 155 bpm" +
				video_analysis.TrackingOutputPrompt + "\n- Prior reference: green shirt"
			sessionID := "WARMUP-20261218-01MA3SPLITCACHE0000000"
			_, _, err = w.analyzeChunkWithFrameGridOrGeminiSplit(
				context.Background(),
				sessionID,
				1,
				WorkoutTypeWarmup,
				videoPath,
				staticPrefix,
				staticPrefix+dynamicSuffix,
				nil,
				&liveChunkRun{},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(oaTransport.Verify()).To(Succeed())

			var sent map[string]any
			Expect(json.Unmarshal(oaTransport.Requests()[0].Body, &sent)).To(Succeed())
			Expect(sent["prompt_cache_key"]).To(Equal("chunk:" + sessionID))
			Expect(sent["prompt_cache_options"]).To(Equal(map[string]any{"mode": "explicit"}))
			inputArr := sent["input"].([]any)
			Expect(inputArr).To(HaveLen(2))
			Expect(inputArr[0].(map[string]any)["role"]).To(Equal("developer"))
			devText := inputArr[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
			Expect(devText).To(HavePrefix(staticPrefix))
			Expect(devText).To(ContainSubstring("at most one box"))
			Expect(devText).NotTo(ContainSubstring("green shirt"))
			userText := inputArr[1].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
			Expect(userText).To(ContainSubstring("Received HR: 155 bpm"))
			Expect(userText).To(ContainSubstring("Prior reference: green shirt"))
			Expect(userText).NotTo(ContainSubstring("1-3 bounding boxes"))
			Expect(userText).NotTo(ContainSubstring("## Static Chunk Session Instructions"))
		})
	})
})
