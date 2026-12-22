package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/workfence"
	"go.uber.org/zap"
	"google.golang.org/genai"
)

var _ = Describe("Gemini client", func() {
	Describe("NewClientWithOptions", func() {
		It("returns an error when API key is empty", func() {
			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{APIKey: ""})
			Expect(err).To(HaveOccurred())
			Expect(client).To(BeNil())
			Expect(err.Error()).To(ContainSubstring("GEMINI_API_KEY is not set"))
		})

		It("exposes the configured segment-analysis model", func() {
			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey: "test-api-key",
				Model:  ModelHydrogen4,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(client.Model()).To(Equal(ModelHydrogen4))
			Expect((*Client)(nil).Model()).To(BeEmpty())
		})

		It("configures thinking level for Gemini 4 models without thinkingBudget", func() {
			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:        "test-api-key",
				Model:         ModelHydrogen4,
				ThinkingLevel: "HIGH",
			})
			Expect(err).NotTo(HaveOccurred())

			for _, model := range []string{ModelHydrogen4, ModelHelium, ModelCarbon4, ModelNeon4} {
				tc := client.thinkingConfigForModel(model)
				Expect(tc).NotTo(BeNil())
				Expect(string(tc.ThinkingLevel)).To(Equal("HIGH"))
				Expect(tc.ThinkingBudget).To(BeNil())
			}
		})

		It("configures distinct thinking level for chunk analysis and falls back when unset", func() {
			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:             "test-api-key",
				Model:              ModelHydrogen4,
				ThinkingLevel:      "HIGH",
				ThinkingLevelChunk: "LOW",
			})
			Expect(err).NotTo(HaveOccurred())

			tcFull := client.thinkingConfigForModel(ModelHydrogen4)
			Expect(tcFull).NotTo(BeNil())
			Expect(string(tcFull.ThinkingLevel)).To(Equal("HIGH"))

			tcChunk := client.thinkingConfigForModelAndLevel(ModelHydrogen4, client.thinkingLevelChunk)
			Expect(tcChunk).NotTo(BeNil())
			Expect(string(tcChunk.ThinkingLevel)).To(Equal("LOW"))

			// Fallback behavior when ThinkingLevelChunk is empty
			clientFallback, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:        "test-api-key",
				Model:         ModelHydrogen4,
				ThinkingLevel: "MEDIUM",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(clientFallback.thinkingLevelChunk).To(Equal("MEDIUM"))
		})
	})

	Describe("AnalyzeVideo", func() {
		const (
			baseURL = "https://example.test"
			apiKey  = "test-api-key"
		)

		var (
			transport *testhelpers.MockTransport
			client    *Client
			videoPath string
			videoData []byte
			mimeType  string
		)

		BeforeEach(func() {
			transport = testhelpers.NewMockTransport()
			videoData = []byte{
				0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2',
				0x00, 0x00, 0x00, 0x00, 'm', 'p', '4', '2', 'i', 's', 'o', 'm',
			}
			mimeType = http.DetectContentType(videoData)

			tmpDir := GinkgoT().TempDir()
			videoPath = filepath.Join(tmpDir, "video.mp4")
			Expect(os.WriteFile(videoPath, videoData, 0o644)).To(Succeed())

			var err error
			client, err = NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:       apiKey,
				BaseURL:      baseURL,
				HTTPClient:   &http.Client{Transport: transport},
				PollInterval: time.Millisecond,
				Sleep:        func(time.Duration) {},
			})
			Expect(err).NotTo(HaveOccurred())

			DeferCleanup(func() {
				Expect(transport.Verify()).To(Succeed())
			})
		})

		It("uploads, polls until active, and generates content", func() {
			transport.New(baseURL).
				Post("/upload/v1beta/files").
				MatchHeader("X-Goog-Upload-Protocol", "resumable").
				MatchHeader("X-Goog-Upload-Command", "start").
				MatchHeader("X-Goog-Upload-Header-Content-Type", mimeType).
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})

			transport.New(baseURL).
				Post("/upload-session").
				MatchHeader("X-Goog-Upload-Command", "upload, finalize").
				MatchHeader("X-Goog-Upload-Offset", "0").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name":     "files/mock-file",
						"uri":      "https://example.test/files/mock-file",
						"mimeType": mimeType,
					},
				})

			transport.New(baseURL).
				Get("/v1beta/files/mock-file").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/mock-file",
					"state": "PROCESSING",
				})

			transport.New(baseURL).
				Get("/v1beta/files/mock-file").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/mock-file",
					"state": "ACTIVE",
				})

			transport.New(baseURL).
				Post("/v1beta/models/"+ModelCarbon4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{
						{
							"content": map[string]any{
								"parts": []map[string]any{
									{"text": "first "},
									{"text": "second"},
								},
							},
						},
					},
				})

			result, geminiFile, _, err := client.AnalyzeVideo(context.Background(), videoPath, "analyze this")
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("first second"))
			Expect(geminiFile).To(Equal("files/mock-file"))
			Expect(transport.Requests()).To(HaveLen(5))
		})

		It("uploads, polls until active, and generates content using configured model with AnalyzeVideo", func() {
			transport.New(baseURL).
				Post("/upload/v1beta/files").
				MatchHeader("X-Goog-Upload-Protocol", "resumable").
				MatchHeader("X-Goog-Upload-Command", "start").
				MatchHeader("X-Goog-Upload-Header-Content-Type", mimeType).
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})

			transport.New(baseURL).
				Post("/upload-session").
				MatchHeader("X-Goog-Upload-Command", "upload, finalize").
				MatchHeader("X-Goog-Upload-Offset", "0").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name":     "files/mock-file",
						"uri":      "https://example.test/files/mock-file",
						"mimeType": mimeType,
					},
				})

			transport.New(baseURL).
				Get("/v1beta/files/mock-file").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/mock-file",
					"state": "PROCESSING",
				})

			transport.New(baseURL).
				Get("/v1beta/files/mock-file").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/mock-file",
					"state": "ACTIVE",
				})

			transport.New(baseURL).
				Post("/v1beta/models/"+ModelHydrogen4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{
						{
							"content": map[string]any{
								"parts": []map[string]any{
									{"text": "flash "},
									{"text": "3.5 response"},
								},
							},
						},
					},
				})

			hydrogenClient, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:       apiKey,
				BaseURL:      baseURL,
				Model:        ModelHydrogen4,
				HTTPClient:   &http.Client{Transport: transport},
				PollInterval: time.Millisecond,
				Sleep:        func(time.Duration) {},
			})
			Expect(err).NotTo(HaveOccurred())

			result, geminiFile, _, err := hydrogenClient.AnalyzeVideo(context.Background(), videoPath, "analyze this")
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("flash 3.5 response"))
			Expect(geminiFile).To(Equal("files/mock-file"))
			Expect(transport.Requests()).To(HaveLen(5))
		})

		It("uploads, polls until active, and generates content with AnalyzeChunkVideo", func() {
			transport.New(baseURL).
				Post("/upload/v1beta/files").
				MatchHeader("X-Goog-Upload-Protocol", "resumable").
				MatchHeader("X-Goog-Upload-Command", "start").
				MatchHeader("X-Goog-Upload-Header-Content-Type", mimeType).
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})

			transport.New(baseURL).
				Post("/upload-session").
				MatchHeader("X-Goog-Upload-Command", "upload, finalize").
				MatchHeader("X-Goog-Upload-Offset", "0").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name":     "files/mock-chunk",
						"uri":      "https://example.test/files/mock-chunk",
						"mimeType": mimeType,
					},
				})

			transport.New(baseURL).
				Get("/v1beta/files/mock-chunk").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/mock-chunk",
					"state": "ACTIVE",
				})

			transport.New(baseURL).
				Post("/v1beta/models/"+ModelHydrogen4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{
						{
							"content": map[string]any{
								"parts": []map[string]any{
									{"text": "chunk response"},
								},
							},
						},
					},
				})

			result, geminiFile, _, err := client.AnalyzeChunkVideo(context.Background(), videoPath, "analyze chunk", ModelHydrogen4, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("chunk response"))
			Expect(geminiFile).To(Equal("files/mock-chunk"))
			Expect(transport.Requests()).To(HaveLen(4))
		})

		It("places video part before reference images and prompt in AnalyzeChunkVideo", func() {
			transport.New(baseURL).
				Post("/upload/v1beta/files").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})

			transport.New(baseURL).
				Post("/upload-session").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name":     "files/mock-chunk-img",
						"uri":      "https://example.test/files/mock-chunk-img",
						"mimeType": mimeType,
					},
				})

			transport.New(baseURL).
				Get("/v1beta/files/mock-chunk-img").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/mock-chunk-img",
					"state": "ACTIVE",
				})

			transport.New(baseURL).
				Post("/v1beta/models/" + ModelHydrogen4 + ":generateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": "[EXERCISE: Deadlift]"}},
						},
					}},
				})

			ref := encodeJPEG(makeTestImage(32, 32))
			result, geminiFile, _, err := client.AnalyzeChunkVideo(
				context.Background(), videoPath, "analyze chunk with ref", ModelHydrogen4, [][]byte{ref},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("[EXERCISE: Deadlift]"))
			Expect(geminiFile).To(Equal("files/mock-chunk-img"))

			genBody := string(transport.Requests()[3].Body)
			videoIdx := strings.Index(genBody, `"fileUri":"https://example.test/files/mock-chunk-img"`)
			imgIdx := strings.Index(genBody, `"mimeType":"image/jpeg"`)
			promptIdx := strings.Index(genBody, `"text":"analyze chunk with ref"`)
			Expect(videoIdx).To(BeNumerically(">", 0))
			Expect(imgIdx).To(BeNumerically(">", videoIdx), "reference image must follow video part")
			Expect(promptIdx).To(BeNumerically(">", imgIdx), "prompt text must follow reference image")
		})

		It("attaches configured ChunkFPS only to chunk video calls and omits it from AnalyzeVideo", func() {
			chunkClient, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:       apiKey,
				BaseURL:      baseURL,
				Model:        ModelHydrogen4,
				HTTPClient:   &http.Client{Transport: transport},
				PollInterval: time.Millisecond,
				Sleep:        func(time.Duration) {},
				ChunkFPS:     2.0,
			})
			Expect(err).NotTo(HaveOccurred())

			mockUploadAndGenerate := func(fileName string, text string) {
				transport.New(baseURL).
					Post("/upload/v1beta/files").
					Reply(http.StatusOK).
					Header("X-Goog-Upload-Url", baseURL+"/upload-session").
					JSON(map[string]any{})
				transport.New(baseURL).
					Post("/upload-session").
					Reply(http.StatusOK).
					Header("X-Goog-Upload-Status", "final").
					JSON(map[string]any{
						"file": map[string]any{
							"name":     "files/" + fileName,
							"uri":      "https://example.test/files/" + fileName,
							"mimeType": mimeType,
						},
					})
				transport.New(baseURL).
					Get("/v1beta/files/" + fileName).
					Reply(http.StatusOK).
					JSON(map[string]any{
						"name":  "files/" + fileName,
						"state": "ACTIVE",
					})
				transport.New(baseURL).
					Post("/v1beta/models/" + ModelHydrogen4 + ":generateContent").
					Reply(http.StatusOK).
					JSON(map[string]any{
						"candidates": []map[string]any{{
							"content": map[string]any{
								"parts": []map[string]any{{"text": text}},
							},
						}},
					})
			}

			mockUploadAndGenerate("fps-chunk", "[EXERCISE: Box Step-up]")
			_, _, _, err = chunkClient.AnalyzeChunkVideo(context.Background(), videoPath, "chunk prompt", ModelHydrogen4, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(transport.Requests()[3].Body)).To(ContainSubstring(`"mediaProcessing":"STATIC"`))
			Expect(string(transport.Requests()[3].Body)).To(ContainSubstring(`"videoMetadata":{"fps":2}`))

			mockUploadAndGenerate("fps-chunk-img", "[EXERCISE: Power Snatch]")
			ref := encodeJPEG(makeTestImage(16, 16))
			_, _, _, err = chunkClient.AnalyzeChunkVideo(context.Background(), videoPath, "chunk img prompt", ModelHydrogen4, [][]byte{ref})
			Expect(err).NotTo(HaveOccurred())
			Expect(string(transport.Requests()[7].Body)).To(ContainSubstring(`"videoMetadata":{"fps":2}`))

			mockUploadAndGenerate("full-video", "full video response")
			_, _, _, err = chunkClient.AnalyzeVideo(context.Background(), videoPath, "full prompt")
			Expect(err).NotTo(HaveOccurred())
			Expect(string(transport.Requests()[11].Body)).NotTo(ContainSubstring("videoMetadata"))
		})

		It("omits videoMetadata from AnalyzeChunkVideo when ChunkFPS is 0", func() {
			zeroFPSClient, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:       apiKey,
				BaseURL:      baseURL,
				Model:        ModelHydrogen4,
				HTTPClient:   &http.Client{Transport: transport},
				PollInterval: time.Millisecond,
				Sleep:        func(time.Duration) {},
				ChunkFPS:     0,
			})
			Expect(err).NotTo(HaveOccurred())

			transport.New(baseURL).
				Post("/upload/v1beta/files").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})
			transport.New(baseURL).
				Post("/upload-session").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name":     "files/zero-fps-chunk",
						"uri":      "https://example.test/files/zero-fps-chunk",
						"mimeType": mimeType,
					},
				})
			transport.New(baseURL).
				Get("/v1beta/files/zero-fps-chunk").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/zero-fps-chunk",
					"state": "ACTIVE",
				})
			transport.New(baseURL).
				Post("/v1beta/models/" + ModelHydrogen4 + ":generateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": "[EXERCISE: Dead Hang]"}},
						},
					}},
				})

			_, _, _, err = zeroFPSClient.AnalyzeChunkVideo(context.Background(), videoPath, "chunk prompt", ModelHydrogen4, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(transport.Requests()[3].Body)).NotTo(ContainSubstring("videoMetadata"))
		})

		It("returns an error when the local file does not exist", func() {
			result, geminiFile, _, err := client.AnalyzeVideo(context.Background(), filepath.Join(GinkgoT().TempDir(), "missing.mp4"), "prompt")
			Expect(err).To(HaveOccurred())
			Expect(result).To(BeEmpty())
			Expect(geminiFile).To(BeEmpty())
			Expect(transport.Requests()).To(BeEmpty())
		})

		It("returns an error when upload fails", func() {
			transport.New(baseURL).
				Post("/upload/v1beta/files").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})

			transport.New(baseURL).
				Post("/upload-session").
				Reply(http.StatusInternalServerError).
				JSON(map[string]any{
					"error": map[string]any{
						"message": "upload failed",
					},
				})

			result, geminiFile, _, err := client.AnalyzeVideo(context.Background(), videoPath, "prompt")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to upload file"))
			Expect(result).To(BeEmpty())
			Expect(geminiFile).To(BeEmpty())
		})

		It("returns an error when polling file state repeatedly fails with 500", func() {
			transport.New(baseURL).
				Post("/upload/v1beta/files").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})

			transport.New(baseURL).
				Post("/upload-session").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name": "files/mock-file",
						"uri":  "https://example.test/files/mock-file",
					},
				})

			for i := 0; i <= maxConsecutiveFileGetErrors; i++ {
				transport.New(baseURL).
					Get("/v1beta/files/mock-file").
					Reply(http.StatusInternalServerError).
					JSON(map[string]any{
						"error": map[string]any{
							"code":    500,
							"status":  "INTERNAL",
							"message": "poll failed",
						},
					})
			}

			result, geminiFile, _, err := client.AnalyzeVideo(context.Background(), videoPath, "prompt")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get file info"))
			Expect(result).To(BeEmpty())
			Expect(geminiFile).To(Equal("files/mock-file"))
		})

		It("retries transient 500 error while polling and succeeds when active", func() {
			transport.New(baseURL).
				Post("/upload/v1beta/files").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})

			transport.New(baseURL).
				Post("/upload-session").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name": "files/mock-retry-file",
						"uri":  "https://example.test/files/mock-retry-file",
					},
				})

			// First poll: transient 500 error
			transport.New(baseURL).
				Get("/v1beta/files/mock-retry-file").
				Reply(http.StatusInternalServerError).
				JSON(map[string]any{
					"error": map[string]any{
						"message": "internal server error",
					},
				})

			// Second poll: recovers and reports ACTIVE
			transport.New(baseURL).
				Get("/v1beta/files/mock-retry-file").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/mock-retry-file",
					"state": "ACTIVE",
				})

			transport.New(baseURL).
				Post("/v1beta/models/" + defaultModel + ":generateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{
						{
							"content": map[string]any{
								"parts": []map[string]any{
									{"text": "recovered response"},
								},
							},
						},
					},
				})

			result, geminiFile, _, err := client.AnalyzeVideo(context.Background(), videoPath, "prompt")
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("recovered response"))
			Expect(geminiFile).To(Equal("files/mock-retry-file"))
		})

		It("returns an error when Gemini marks the file as failed", func() {
			transport.New(baseURL).
				Post("/upload/v1beta/files").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})

			transport.New(baseURL).
				Post("/upload-session").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name": "files/mock-file",
						"uri":  "https://example.test/files/mock-file",
					},
				})

			transport.New(baseURL).
				Get("/v1beta/files/mock-file").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/mock-file",
					"state": "FAILED",
				})

			result, geminiFile, _, err := client.AnalyzeVideo(context.Background(), videoPath, "prompt")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("file processing failed"))
			Expect(result).To(BeEmpty())
			Expect(geminiFile).To(Equal("files/mock-file"))
		})

		It("returns an error when generate content fails", func() {
			transport.New(baseURL).
				Post("/upload/v1beta/files").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})

			transport.New(baseURL).
				Post("/upload-session").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name": "files/mock-file",
						"uri":  "https://example.test/files/mock-file",
					},
				})

			transport.New(baseURL).
				Get("/v1beta/files/mock-file").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/mock-file",
					"state": "ACTIVE",
				})

			transport.New(baseURL).
				Post("/v1beta/models/" + ModelCarbon4 + ":generateContent").
				Reply(http.StatusInternalServerError).
				JSON(map[string]any{
					"error": map[string]any{
						"message": "generation failed",
					},
				})

			result, geminiFile, _, err := client.AnalyzeVideo(context.Background(), videoPath, "prompt")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to generate content"))
			Expect(result).To(BeEmpty())
			Expect(geminiFile).To(Equal("files/mock-file"))
		})

		It("returns an error when no content is generated", func() {
			transport.New(baseURL).
				Post("/upload/v1beta/files").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})

			transport.New(baseURL).
				Post("/upload-session").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name": "files/mock-file",
						"uri":  "https://example.test/files/mock-file",
					},
				})

			transport.New(baseURL).
				Get("/v1beta/files/mock-file").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/mock-file",
					"state": "ACTIVE",
				})

			transport.New(baseURL).
				Post("/v1beta/models/" + ModelCarbon4 + ":generateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{},
				})

			result, geminiFile, _, err := client.AnalyzeVideo(context.Background(), videoPath, "prompt")
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, ErrEmptyResponse)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("no content generated"))
			Expect(result).To(BeEmpty())
			Expect(geminiFile).To(Equal("files/mock-file"))
		})

		DescribeTable("classifies empty vs blocked generateContent responses",
			func(body map[string]any, wantText string, wantErr error) {
				transport.New(baseURL).
					Post("/v1beta/models/" + ModelCarbon4 + ":generateContent").
					Reply(http.StatusOK).
					JSON(body)
				transport.New(baseURL).
					Post("/upload/v1beta/files").
					Reply(http.StatusOK).
					Header("X-Goog-Upload-Url", baseURL+"/upload-session").
					JSON(map[string]any{})
				transport.New(baseURL).
					Post("/upload-session").
					Reply(http.StatusOK).
					Header("X-Goog-Upload-Status", "final").
					JSON(map[string]any{
						"file": map[string]any{
							"name": "files/mock-file",
							"uri":  "https://example.test/files/mock-file",
						},
					})
				transport.New(baseURL).
					Get("/v1beta/files/mock-file").
					Reply(http.StatusOK).
					JSON(map[string]any{
						"name":  "files/mock-file",
						"state": "ACTIVE",
					})

				text, file, _, err := client.AnalyzeVideo(context.Background(), videoPath, "prompt")
				Expect(file).To(Equal("files/mock-file"))
				Expect(text).To(Equal(wantText))
				if wantErr == nil {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(err).To(MatchError(wantErr))
				Expect(err.Error()).To(ContainSubstring("no content generated"))
			},
			Entry("missing parts", map[string]any{
				"candidates": []map[string]any{{"finishReason": "STOP", "content": map[string]any{"parts": []any{}}}},
			}, "", ErrEmptyResponse),
			Entry("prompt blocked for safety", map[string]any{
				"promptFeedback": map[string]any{"blockReason": "SAFETY"},
			}, "", ErrResponseBlocked),
			Entry("candidate blocked for safety", map[string]any{
				"candidates": []map[string]any{{"finishReason": "SAFETY"}},
			}, "", ErrResponseBlocked),
			Entry("candidate prohibited content", map[string]any{
				"candidates": []map[string]any{{"finishReason": "PROHIBITED_CONTENT"}},
			}, "", ErrResponseBlocked),
			Entry("blocked candidate with whitespace", map[string]any{
				"candidates": []map[string]any{{
					"finishReason": "SAFETY",
					"content":      map[string]any{"parts": []map[string]any{{"text": "   "}}},
				}},
			}, "", ErrResponseBlocked),
			Entry("blocked candidate with only a thought", map[string]any{
				"candidates": []map[string]any{{
					"finishReason": "SAFETY",
					"content":      map[string]any{"parts": []map[string]any{{"thought": true, "text": "thinking"}}},
				}},
			}, "", ErrResponseBlocked),
			Entry("blocked candidate with partial JSON", map[string]any{
				"candidates": []map[string]any{{
					"finishReason": "PROHIBITED_CONTENT",
					"content":      map[string]any{"parts": []map[string]any{{"text": `{"exercise":`}}},
				}},
			}, "", ErrResponseBlocked),
			Entry("blocked prompt with a candidate", map[string]any{
				"promptFeedback": map[string]any{"blockReason": "SAFETY"},
				"candidates": []map[string]any{{
					"finishReason": "STOP",
					"content":      map[string]any{"parts": []map[string]any{{"text": "partial"}}},
				}},
			}, "", ErrResponseBlocked),
			Entry("preserves whitespace when unblocked", map[string]any{
				"candidates": []map[string]any{{
					"finishReason": "STOP",
					"content":      map[string]any{"parts": []map[string]any{{"text": "   "}}},
				}},
			}, "   ", nil),
		)
	})

	Describe("DeleteFile", func() {
		const (
			baseURL = "https://example.test"
			apiKey  = "test-api-key"
		)

		DescribeTable("bounds remote file deletion", func(timeout time.Duration, canceledSession bool) {
			ctx := context.Background()
			if timeout != 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			if canceledSession {
				sessionCtx, cancel := context.WithCancel(ctx)
				cancel()
				ctx = workfence.WithGuard(sessionCtx, func(context.Context) error { return context.Canceled })
			}

			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Delete("/v1beta/files/mock-file").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{})

			var deadline time.Time
			observer := frontierRequestObserver(func(req *http.Request) (*http.Response, error) {
				deadline, _ = req.Context().Deadline()
				return transport.RoundTrip(req)
			})
			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: observer},
			})
			Expect(err).NotTo(HaveOccurred())

			start := time.Now()
			Expect(client.DeleteFile(ctx, "files/mock-file")).To(Succeed())
			Expect(transport.Verify()).To(Succeed())
			if timeout > 0 && timeout < time.Minute {
				callerDeadline, _ := ctx.Deadline()
				Expect(deadline).To(BeTemporally("==", callerDeadline))
			} else {
				Expect(deadline).To(BeTemporally(">=", start.Add(time.Minute)))
				Expect(deadline).To(BeTemporally("<=", time.Now().Add(time.Minute)))
			}
		},
			Entry("limits background cleanup to one minute", time.Duration(0), false),
			Entry("caps a longer caller timeout", 5*time.Minute, false),
			Entry("honors a shorter caller timeout", 10*time.Second, false),
			Entry("allows cleanup after session cancellation", time.Duration(0), true),
			Entry("allows bounded cleanup after the session deadline passes", -time.Second, true),
			Entry("keeps a shorter deadline after session cancellation", 10*time.Second, true),
		)

		It("returns an error when delete fails", func() {
			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Delete("/v1beta/files/mock-file").
				Reply(http.StatusInternalServerError).
				JSON(map[string]any{
					"error": map[string]any{
						"message": "delete failed",
					},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			err = client.DeleteFile(context.Background(), "files/mock-file")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to delete file"))
			Expect(transport.Verify()).To(Succeed())
		})
	})

	Describe("IndexVideo", func() {
		const (
			baseURL = "https://example.test"
			apiKey  = "test-api-key"
		)

		It("returns the raw model output from Helium", func() {
			transport := testhelpers.NewMockTransport()

			transport.New(baseURL).
				Post("/v1beta/models/"+ModelHelium+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				MatchBodyContains(`"mediaProcessing":"STATIC"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": `[{"start":"0:30","end":"1:00","type":"Snatch"}]`}},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			result, _, err := client.IndexVideo(context.Background(), "https://example.test/files/mock-file", "video/mp4", "Index this video")
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(ContainSubstring("Snatch"))
			Expect(transport.Verify()).To(Succeed())
		})

		It("returns an error on failure", func() {
			transport := testhelpers.NewMockTransport()

			transport.New(baseURL).
				Post("/v1beta/models/" + ModelHelium + ":generateContent").
				Reply(http.StatusInternalServerError).
				JSON(map[string]any{
					"error": map[string]any{"message": "indexing failed"},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			result, _, err := client.IndexVideo(context.Background(), "https://example.test/files/mock-file", "video/mp4", "Index this")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to index video"))
			Expect(result).To(BeEmpty())
			Expect(transport.Verify()).To(Succeed())
		})
	})

	Describe("AnalyzeUploadedVideo", func() {
		const (
			baseURL = "https://example.test"
			apiKey  = "test-api-key"
		)

		It("generates content on ModelCarbon4 using fileUri without videoMetadata", func() {
			transport := testhelpers.NewMockTransport()

			transport.New(baseURL).
				Post("/v1beta/models/"+ModelCarbon4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				MatchBodyContains(`"mediaProcessing":"STATIC"`).
				MatchBodyContains(`"fileUri":"https://example.test/files/mock-file"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": "full video injury analysis"}},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			result, _, err := client.AnalyzeUploadedVideo(
				context.Background(),
				"https://example.test/files/mock-file", "video/mp4",
				"Analyze full video",
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("full video injury analysis"))
			Expect(transport.Verify()).To(Succeed())
			Expect(transport.Requests()).To(HaveLen(1))
			Expect(string(transport.Requests()[0].Body)).NotTo(ContainSubstring("videoMetadata"))
		})
	})

	Describe("AnalyzeSegment", func() {
		const (
			baseURL = "https://example.test"
			apiKey  = "test-api-key"
		)

		It("generates content with VideoMetadata for a specific segment", func() {
			transport := testhelpers.NewMockTransport()

			transport.New(baseURL).
				Post("/v1beta/models/"+ModelCarbon4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": "deep biomechanical analysis"}},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			result, _, err := client.AnalyzeSegment(
				context.Background(),
				"https://example.test/files/mock-file", "video/mp4",
				30*time.Second+250*time.Millisecond, 60*time.Second+750*time.Millisecond,
				"Analyze this segment",
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("deep biomechanical analysis"))
			Expect(transport.Verify()).To(Succeed())
			Expect(transport.Requests()).To(HaveLen(1))
			Expect(string(transport.Requests()[0].Body)).To(ContainSubstring(`"startOffset":"30.250s"`))
			Expect(string(transport.Requests()[0].Body)).To(ContainSubstring(`"endOffset":"60.750s"`))
		})

		It("rejects an invalid interval before sending a request", func() {
			transport := testhelpers.NewMockTransport()
			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			_, _, err = client.AnalyzeSegment(
				context.Background(),
				"https://example.test/files/mock-file", "video/mp4",
				10*time.Second, 10*time.Second,
				"Analyze",
			)
			Expect(err).To(MatchError(ContainSubstring("invalid segment interval")))
			Expect(transport.Requests()).To(BeEmpty())
		})

		It("returns an error on failure", func() {
			transport := testhelpers.NewMockTransport()

			transport.New(baseURL).
				Post("/v1beta/models/" + ModelCarbon4 + ":generateContent").
				Reply(http.StatusInternalServerError).
				JSON(map[string]any{
					"error": map[string]any{"message": "analysis failed"},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			result, _, err := client.AnalyzeSegment(
				context.Background(),
				"https://example.test/files/mock-file", "video/mp4",
				30*time.Second, 60*time.Second,
				"Analyze",
			)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to analyze segment"))
			Expect(result).To(BeEmpty())
			Expect(transport.Verify()).To(Succeed())
		})
	})

	Describe("Model option", func() {
		It("defaults to "+ModelCarbon4, func() {
			transport := testhelpers.NewMockTransport()
			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     "test-key",
				BaseURL:    "https://example.test",
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(client.model).To(Equal(ModelCarbon4))
		})

		It("uses the configured model", func() {
			transport := testhelpers.NewMockTransport()
			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     "test-key",
				BaseURL:    "https://example.test",
				Model:      ModelNeon4,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(client.model).To(Equal(ModelNeon4))
		})
	})

	Describe("AnalyzeFrameGridsWithModel", func() {
		const (
			baseURL = "https://example.test"
			apiKey  = "test-api-key"
		)

		It("sends multiple inline frame-grid images with HIGH media resolution and thinking config", func() {
			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Post("/v1beta/models/"+ModelCarbon4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{
								{"text": "internal reasoning", "thought": true},
								{"text": "Burpee Over Bar 4 reps observed"},
							},
						},
					}},
					"usageMetadata": map[string]any{
						"promptTokenCount":     2240,
						"candidatesTokenCount": 120,
						"totalTokenCount":      2360,
					},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:        apiKey,
				BaseURL:       baseURL,
				Model:         ModelCarbon4,
				ThinkingLevel: "HIGH",
				HTTPClient:    &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			sheet1 := encodeJPEG(makeTestImage(64, 32))
			sheet2 := encodeJPEG(makeTestImage(64, 16))

			result, usage, err := client.AnalyzeFrameGridsWithModel(
				context.Background(),
				[][]byte{sheet1, sheet2},
				"image/jpeg",
				"Analyze these frame grids",
				"",
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("Burpee Over Bar 4 reps observed"))
			Expect(usage).NotTo(BeNil())
			Expect(usage.PromptTokens).To(Equal(int32(2240)))
			Expect(usage.CandidateTokens).To(Equal(int32(120)))
			Expect(usage.TotalTokens).To(Equal(int32(2360)))
			Expect(transport.Verify()).To(Succeed())

			body := string(transport.Requests()[0].Body)
			Expect(body).To(ContainSubstring(`"mediaResolution":"MEDIA_RESOLUTION_HIGH"`))
			Expect(body).To(ContainSubstring(`"thinkingLevel":"HIGH"`))
			Expect(body).To(ContainSubstring(`"mimeType":"image/jpeg"`))
			Expect(body).To(ContainSubstring(`"text":"Analyze these frame grids"`))
		})

		It("returns validation errors when images slice is empty or contains empty image data", func() {
			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey: apiKey,
			})
			Expect(err).NotTo(HaveOccurred())

			_, _, err = client.AnalyzeFrameGridsWithModel(context.Background(), nil, "image/jpeg", "prompt", ModelCarbon4)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("at least one frame grid image is required"))

			_, _, err = client.AnalyzeFrameGridsWithModel(context.Background(), [][]byte{nil}, "image/jpeg", "prompt", ModelHydrogen4)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("frame grid image at index 0 is empty"))
		})

		DescribeTable("honors per-call WithThinkingLevel override on AnalyzeFrameGridsWithModel", func(model string) {
			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Post("/v1beta/models/"+model+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{
								{"text": "ok"},
							},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:          apiKey,
				BaseURL:         baseURL,
				Model:           ModelCarbon4,
				ThinkingLevel:   "HIGH",
				IncludeThoughts: true,
				HTTPClient:      &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			sheet := encodeJPEG(makeTestImage(64, 32))
			ctx := WithThinkingLevel(context.Background(), "MEDIUM")
			result, usage, err := client.AnalyzeFrameGridsWithModel(ctx, [][]byte{sheet}, "image/jpeg", "prompt", model)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("ok"))
			Expect(transport.Verify()).To(Succeed())

			body := string(transport.Requests()[0].Body)
			Expect(body).To(ContainSubstring(`"thinkingLevel":"MEDIUM"`))
			Expect(usage.Model).To(Equal(model))
			Expect(body).To(ContainSubstring(`"includeThoughts":true`))
			Expect(body).NotTo(ContainSubstring("maxOutputTokens"))
			Expect(body).NotTo(ContainSubstring("mediaProcessing"))
		},
			Entry("Hydrogen", ModelHydrogen4),
			Entry("Helium", ModelHelium),
		)

		DescribeTable("honors per-call WithThinkingLevel override on AnalyzeSegmentWithModelAndImages", func(model string) {
			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Post("/v1beta/models/"+model+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{
								{"text": "segment ok"},
							},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:          apiKey,
				BaseURL:         baseURL,
				Model:           ModelCarbon4,
				ThinkingLevel:   "HIGH",
				IncludeThoughts: true,
				HTTPClient:      &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			ref := encodeJPEG(makeTestImage(32, 32))
			ctx := WithThinkingLevel(context.Background(), "MEDIUM")
			result, usage, err := client.AnalyzeSegmentWithModelAndImages(
				ctx, "https://example.test/files/vid1", "video/mp4", 10*time.Second, 20*time.Second, "prompt", model, [][]byte{ref},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("segment ok"))
			Expect(transport.Verify()).To(Succeed())

			body := string(transport.Requests()[0].Body)
			Expect(body).To(ContainSubstring(`"thinkingLevel":"MEDIUM"`))
			Expect(usage.Model).To(Equal(model))
			Expect(body).To(ContainSubstring(`"includeThoughts":true`))
			Expect(body).NotTo(ContainSubstring("maxOutputTokens"))
			Expect(strings.Count(body, `"mediaProcessing":"STATIC"`)).To(Equal(1))
			videoIdx := strings.Index(body, `"fileUri":"https://example.test/files/vid1"`)
			imgIdx := strings.Index(body, `"mimeType":"image/jpeg"`)
			promptIdx := strings.Index(body, `"text":"prompt"`)
			Expect(videoIdx).To(BeNumerically(">", 0))
			Expect(imgIdx).To(BeNumerically(">", videoIdx), "reference image must follow video segment")
			Expect(promptIdx).To(BeNumerically(">", imgIdx), "prompt text must follow reference image")
		},
			Entry("Hydrogen", ModelHydrogen4),
			Entry("Helium", ModelHelium),
		)
	})

	Describe("WithSegmentFPS", func() {
		const (
			baseURL = "https://example.test"
			apiKey  = "test-api-key"
		)

		It("overrides VideoMetadata.FPS in AnalyzeSegmentWithModelAndImages when set in context", func() {
			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Post("/v1beta/models/"+ModelHydrogen4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": "warmup analyzed"}},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			ctx := WithSegmentFPS(context.Background(), 2.0)
			result, _, err := client.AnalyzeSegmentWithModelAndImages(
				ctx, "https://example.test/files/warmup", "video/mp4",
				10*time.Second, 40*time.Second, "Analyze warmup", ModelHydrogen4, nil,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("warmup analyzed"))
			Expect(transport.Verify()).To(Succeed())

			var body struct {
				Contents []struct {
					Parts []struct {
						VideoMetadata *struct {
							StartOffset string   `json:"startOffset"`
							EndOffset   string   `json:"endOffset"`
							FPS         *float64 `json:"fps"`
						} `json:"videoMetadata"`
					} `json:"parts"`
				} `json:"contents"`
			}
			Expect(json.Unmarshal(transport.Requests()[0].Body, &body)).To(Succeed())
			Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
			Expect(body.Contents[0].Parts[0].VideoMetadata.StartOffset).To(Equal("10s"))
			Expect(body.Contents[0].Parts[0].VideoMetadata.EndOffset).To(Equal("40s"))
			Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())
			Expect(*body.Contents[0].Parts[0].VideoMetadata.FPS).To(Equal(2.0))
		})

		It("keeps the default 5 FPS when context does not override segment FPS", func() {
			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Post("/v1beta/models/"+ModelCarbon4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": "wod analyzed"}},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			result, _, err := client.AnalyzeSegmentWithModelAndImages(
				context.Background(), "https://example.test/files/wod", "video/mp4",
				10*time.Second, 40*time.Second, "Analyze wod", ModelCarbon4, nil,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("wod analyzed"))
			Expect(transport.Verify()).To(Succeed())

			var body struct {
				Contents []struct {
					Parts []struct {
						VideoMetadata *struct {
							FPS *float64 `json:"fps"`
						} `json:"videoMetadata"`
					} `json:"parts"`
				} `json:"contents"`
			}
			Expect(json.Unmarshal(transport.Requests()[0].Body, &body)).To(Succeed())
			Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
			Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())
			Expect(*body.Contents[0].Parts[0].VideoMetadata.FPS).To(Equal(5.0))
		})
	})

	Describe("QueryVideoFlash", func() {
		const (
			baseURL = "https://example.test"
			apiKey  = "test-api-key"
		)

		It("applies WithVideoInterval, WithMediaResolution, WithSegmentFPS, and WithThinkingLevel to the wire payload", func() {
			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Post("/v1beta/models/"+ModelHelium+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				MatchBodyContains(`"mediaProcessing":"STATIC"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": `{"seconds":489}`}},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			ctx := WithThinkingLevel(
				WithSegmentFPS(
					WithMediaResolution(
						WithVideoInterval(
							context.Background(),
							455*time.Second+500*time.Millisecond,
							515*time.Second+250*time.Millisecond,
						),
						genai.MediaResolutionLow,
					),
					1.0,
				),
				"LOW",
			)
			result, _, err := client.QueryVideoFlash(ctx, "https://example.test/files/wod-start", "video/mp4", "Locate onset")
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(`{"seconds":489}`))
			Expect(transport.Verify()).To(Succeed())

			var body struct {
				Contents []struct {
					Parts []struct {
						VideoMetadata *struct {
							StartOffset string   `json:"startOffset"`
							EndOffset   string   `json:"endOffset"`
							FPS         *float64 `json:"fps"`
						} `json:"videoMetadata"`
					} `json:"parts"`
				} `json:"contents"`
				GenerationConfig struct {
					MediaResolution string `json:"mediaResolution"`
					ThinkingConfig  struct {
						ThinkingLevel string `json:"thinkingLevel"`
					} `json:"thinkingConfig"`
				} `json:"generationConfig"`
			}
			Expect(json.Unmarshal(transport.Requests()[0].Body, &body)).To(Succeed())
			Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
			Expect(body.Contents[0].Parts[0].VideoMetadata.StartOffset).To(Equal("455.500s"))
			Expect(body.Contents[0].Parts[0].VideoMetadata.EndOffset).To(Equal("515.250s"))
			Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())
			Expect(*body.Contents[0].Parts[0].VideoMetadata.FPS).To(Equal(1.0))
			Expect(body.GenerationConfig.MediaResolution).To(Equal("MEDIA_RESOLUTION_LOW"))
			Expect(body.GenerationConfig.ThinkingConfig.ThinkingLevel).To(Equal("LOW"))
		})

		It("preserves default HIGH media resolution and omits videoMetadata when context options are unset", func() {
			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Post("/v1beta/models/"+ModelHelium+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				MatchBodyContains(`"mediaProcessing":"STATIC"`).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": "verified"}},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			result, _, err := client.QueryVideoFlash(context.Background(), "https://example.test/files/verify", "video/mp4", "Verify")
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal("verified"))
			Expect(transport.Verify()).To(Succeed())

			var body struct {
				Contents []struct {
					Parts []struct {
						VideoMetadata any `json:"videoMetadata"`
					} `json:"parts"`
				} `json:"contents"`
				GenerationConfig struct {
					MediaResolution string `json:"mediaResolution"`
				} `json:"generationConfig"`
			}
			Expect(json.Unmarshal(transport.Requests()[0].Body, &body)).To(Succeed())
			Expect(body.Contents[0].Parts[0].VideoMetadata).To(BeNil())
			Expect(body.GenerationConfig.MediaResolution).To(Equal("MEDIA_RESOLUTION_HIGH"))
		})
	})

	Describe("WithResponseSchema", func() {
		const (
			baseURL = "https://example.test"
			apiKey  = "test-api-key"
		)

		It("round-trips a schema through context and ignores nil schemas", func() {
			Expect(ResponseSchemaFromContext(context.Background())).To(BeNil())
			Expect(ResponseSchemaFromContext(nil)).To(BeNil())
			Expect(ResponseSchemaFromContext(WithResponseSchema(context.Background(), nil))).To(BeNil())

			schema := &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"has_exercise": {Type: genai.TypeBoolean},
				},
				Required: []string{"has_exercise"},
			}
			Expect(ResponseSchemaFromContext(WithResponseSchema(context.Background(), schema))).To(Equal(schema))
			Expect(ResponseSchemaFromContext(WithResponseSchema(WithResponseSchema(context.Background(), schema), nil))).To(Equal(schema))
		})

		It("sets responseMimeType and responseSchema on AnalyzeChunkVideo while preserving ThinkingConfig and ChunkFPS", func() {
			transport := testhelpers.NewMockTransport()
			videoPath := filepath.Join(GinkgoT().TempDir(), "chunk.mp4")
			Expect(os.WriteFile(videoPath, []byte("fake-mp4"), 0o644)).To(Succeed())

			transport.New(baseURL).
				Post("/upload/v1beta/files").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})
			transport.New(baseURL).
				Post("/upload-session").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name":     "files/schema-chunk",
						"uri":      "https://example.test/files/schema-chunk",
						"mimeType": "video/mp4",
					},
				})
			transport.New(baseURL).
				Get("/v1beta/files/schema-chunk").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/schema-chunk",
					"state": "ACTIVE",
				})
			transport.New(baseURL).
				Post("/v1beta/models/"+ModelHydrogen4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{
								{"text": `{"has_exercise":true,"exercise_type":"Deadlift","coaching_feedback":"좋습니다."}`},
							},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:             apiKey,
				BaseURL:            baseURL,
				Model:              ModelHydrogen4,
				ThinkingLevelChunk: "LOW",
				ChunkFPS:           2.0,
				HTTPClient:         &http.Client{Transport: transport},
				PollInterval:       time.Millisecond,
				Sleep:              func(time.Duration) {},
			})
			Expect(err).NotTo(HaveOccurred())

			schema := &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"has_exercise":  {Type: genai.TypeBoolean},
					"exercise_type": {Type: genai.TypeString},
				},
				Required: []string{"has_exercise", "exercise_type"},
			}
			ctx := WithResponseSchema(context.Background(), schema)
			result, _, _, err := client.AnalyzeChunkVideo(ctx, videoPath, "analyze chunk", ModelHydrogen4, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(ContainSubstring(`"exercise_type":"Deadlift"`))
			Expect(transport.Verify()).To(Succeed())

			var body struct {
				Contents []struct {
					Parts []struct {
						VideoMetadata *struct {
							FPS *float64 `json:"fps"`
						} `json:"videoMetadata"`
					} `json:"parts"`
				} `json:"contents"`
				GenerationConfig struct {
					ResponseMIMEType string `json:"responseMimeType"`
					ResponseSchema   *struct {
						Type       string         `json:"type"`
						Required   []string       `json:"required"`
						Properties map[string]any `json:"properties"`
					} `json:"responseSchema"`
					ThinkingConfig struct {
						ThinkingLevel string `json:"thinkingLevel"`
					} `json:"thinkingConfig"`
				} `json:"generationConfig"`
			}
			Expect(json.Unmarshal(transport.Requests()[3].Body, &body)).To(Succeed())
			Expect(body.GenerationConfig.ResponseMIMEType).To(Equal("application/json"))
			Expect(body.GenerationConfig.ResponseSchema).NotTo(BeNil())
			Expect(body.GenerationConfig.ResponseSchema.Type).To(Equal("OBJECT"))
			Expect(body.GenerationConfig.ResponseSchema.Required).To(ConsistOf("has_exercise", "exercise_type"))
			Expect(body.GenerationConfig.ResponseSchema.Properties).To(HaveKey("has_exercise"))
			Expect(body.GenerationConfig.ResponseSchema.Properties).To(HaveKey("exercise_type"))
			Expect(body.GenerationConfig.ThinkingConfig.ThinkingLevel).To(Equal("LOW"))
			Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
			Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())
			Expect(*body.Contents[0].Parts[0].VideoMetadata.FPS).To(Equal(2.0))
		})

		It("applies WithResponseSchema to AnalyzeChunkVideo with images and AnalyzeSegmentWithModel, and omits it when unset", func() {
			transport := testhelpers.NewMockTransport()
			videoPath := filepath.Join(GinkgoT().TempDir(), "chunk.mp4")
			Expect(os.WriteFile(videoPath, []byte("fake-mp4"), 0o644)).To(Succeed())

			transport.New(baseURL).
				Post("/upload/v1beta/files").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})
			transport.New(baseURL).
				Post("/upload-session").
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name":     "files/schema-chunk-img",
						"uri":      "https://example.test/files/schema-chunk-img",
						"mimeType": "video/mp4",
					},
				})
			transport.New(baseURL).
				Get("/v1beta/files/schema-chunk-img").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"name":  "files/schema-chunk-img",
					"state": "ACTIVE",
				})
			transport.New(baseURL).
				Post("/v1beta/models/" + ModelHydrogen4 + ":generateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": `{"has_exercise":true}`}},
						},
					}},
				})
			transport.New(baseURL).
				Post("/v1beta/models/" + ModelCarbon4 + ":generateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": `{"has_exercise":true}`}},
						},
					}},
				})
			transport.New(baseURL).
				Post("/v1beta/models/" + ModelCarbon4 + ":generateContent").
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": "plain segment"}},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:       apiKey,
				BaseURL:      baseURL,
				Model:        ModelHydrogen4,
				HTTPClient:   &http.Client{Transport: transport},
				PollInterval: time.Millisecond,
				Sleep:        func(time.Duration) {},
			})
			Expect(err).NotTo(HaveOccurred())

			schema := &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"has_exercise": {Type: genai.TypeBoolean},
				},
				Required: []string{"has_exercise"},
			}
			ctx := WithResponseSchema(context.Background(), schema)
			ref := encodeJPEG(makeTestImage(16, 16))
			_, _, _, err = client.AnalyzeChunkVideo(ctx, videoPath, "chunk img prompt", ModelHydrogen4, [][]byte{ref})
			Expect(err).NotTo(HaveOccurred())

			_, _, err = client.AnalyzeSegmentWithModel(
				ctx, "https://example.test/files/segment", "video/mp4",
				10*time.Second, 20*time.Second, "segment json", ModelCarbon4,
			)
			Expect(err).NotTo(HaveOccurred())

			_, _, err = client.AnalyzeSegmentWithModel(
				context.Background(), "https://example.test/files/segment", "video/mp4",
				10*time.Second, 20*time.Second, "segment plain", ModelCarbon4,
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(transport.Verify()).To(Succeed())

			imgGenBody := string(transport.Requests()[3].Body)
			videoIdx := strings.Index(imgGenBody, `"fileUri":"https://example.test/files/schema-chunk-img"`)
			imgIdx := strings.Index(imgGenBody, `"mimeType":"image/jpeg"`)
			promptIdx := strings.Index(imgGenBody, `"text":"chunk img prompt"`)
			Expect(videoIdx).To(BeNumerically(">", 0))
			Expect(imgIdx).To(BeNumerically(">", videoIdx))
			Expect(promptIdx).To(BeNumerically(">", imgIdx))
			Expect(imgGenBody).To(ContainSubstring(`"responseMimeType":"application/json"`))
			Expect(imgGenBody).To(ContainSubstring(`"responseSchema"`))

			segSchemaBody := string(transport.Requests()[4].Body)
			Expect(segSchemaBody).To(ContainSubstring(`"responseMimeType":"application/json"`))
			Expect(segSchemaBody).To(ContainSubstring(`"responseSchema"`))
			Expect(segSchemaBody).To(ContainSubstring(`"videoMetadata"`))

			segPlainBody := string(transport.Requests()[5].Body)
			Expect(segPlainBody).NotTo(ContainSubstring(`"responseMimeType"`))
			Expect(segPlainBody).NotTo(ContainSubstring(`"responseSchema"`))
		})

		It("applies WithResponseSchema to AnalyzeFrameGridsWithModel without mutating the schema type", func() {
			transport := testhelpers.NewMockTransport()
			transport.New(baseURL).
				Post("/v1beta/models/"+ModelHydrogen4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": `["Squat"]`}},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			arraySchema := &genai.Schema{
				Type:  genai.TypeArray,
				Items: &genai.Schema{Type: genai.TypeString},
			}
			ctx := WithResponseSchema(context.Background(), arraySchema)
			gridImg := encodeJPEG(makeTestImage(16, 16))
			result, _, err := client.AnalyzeFrameGridsWithModel(ctx, [][]byte{gridImg}, "image/jpeg", "list movements", ModelHydrogen4)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(`["Squat"]`))
			Expect(transport.Verify()).To(Succeed())
			Expect(arraySchema.Type).To(Equal(genai.TypeArray))

			var body struct {
				GenerationConfig struct {
					ResponseMIMEType string `json:"responseMimeType"`
					ResponseSchema   *struct {
						Type string `json:"type"`
					} `json:"responseSchema"`
				} `json:"generationConfig"`
			}
			Expect(json.Unmarshal(transport.Requests()[0].Body, &body)).To(Succeed())
			Expect(body.GenerationConfig.ResponseMIMEType).To(Equal("application/json"))
			Expect(body.GenerationConfig.ResponseSchema).NotTo(BeNil())
			Expect(body.GenerationConfig.ResponseSchema.Type).To(Equal("ARRAY"))
		})
	})

	Describe("WithMaxOutputTokens", func() {
		const (
			baseURL = "https://example.test"
			apiKey  = "test-api-key"
		)

		It("round-trips positive token caps through context and ignores non-positive values", func() {
			Expect(MaxOutputTokensFromContext(nil)).To(Equal(int32(0)))
			Expect(MaxOutputTokensFromContext(context.Background())).To(Equal(int32(0)))
			Expect(MaxOutputTokensFromContext(WithMaxOutputTokens(context.Background(), 0))).To(Equal(int32(0)))
			Expect(MaxOutputTokensFromContext(WithMaxOutputTokens(context.Background(), -10))).To(Equal(int32(0)))

			ctx := WithMaxOutputTokens(context.Background(), 4096)
			Expect(MaxOutputTokensFromContext(ctx)).To(Equal(int32(4096)))
			Expect(MaxOutputTokensFromContext(WithMaxOutputTokens(ctx, 0))).To(Equal(int32(4096)))
		})

		It("applies maxOutputTokens to AnalyzeChunkVideo on ModelHydrogen4", func() {
			transport := testhelpers.NewMockTransport()
			videoPath := filepath.Join(GinkgoT().TempDir(), "chunk.mp4")
			Expect(os.WriteFile(videoPath, []byte("fake-mp4"), 0o644)).To(Succeed())

			transport.New(baseURL).
				Post("/upload/v1beta/files").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Url", baseURL+"/upload-session").
				JSON(map[string]any{})
			transport.New(baseURL).
				Post("/upload-session").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				Header("X-Goog-Upload-Status", "final").
				JSON(map[string]any{
					"file": map[string]any{
						"name":     "files/cap-chunk",
						"uri":      "https://example.test/files/cap-chunk",
						"mimeType": "video/mp4",
					},
				})
			transport.New(baseURL).
				Get("/v1beta/files/cap-chunk").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{"name": "files/cap-chunk", "state": "ACTIVE"})
			transport.New(baseURL).
				Post("/v1beta/models/"+ModelHydrogen4+":generateContent").
				MatchHeader("X-Goog-Api-Key", apiKey).
				Reply(http.StatusOK).
				JSON(map[string]any{
					"candidates": []map[string]any{{
						"content": map[string]any{
							"parts": []map[string]any{{"text": `{"has_exercise":true}`}},
						},
					}},
				})

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:             apiKey,
				BaseURL:            baseURL,
				Model:              ModelHydrogen4,
				ThinkingLevelChunk: "LOW",
				HTTPClient:         &http.Client{Transport: transport},
				PollInterval:       time.Millisecond,
				Sleep:              func(time.Duration) {},
			})
			Expect(err).NotTo(HaveOccurred())

			ctx := WithMaxOutputTokens(context.Background(), 4096)
			_, _, _, err = client.AnalyzeChunkVideo(ctx, videoPath, "analyze chunk", ModelHydrogen4, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(transport.Verify()).To(Succeed())

			var body struct {
				GenerationConfig struct {
					MaxOutputTokens int32 `json:"maxOutputTokens"`
				} `json:"generationConfig"`
			}
			Expect(json.Unmarshal(transport.Requests()[3].Body, &body)).To(Succeed())
			Expect(body.GenerationConfig.MaxOutputTokens).To(Equal(int32(4096)))
		})

		It("preserves 32768 on ModelCarbon4 when unset and overrides it when WithMaxOutputTokens is set", func() {
			transport := testhelpers.NewMockTransport()
			for range 2 {
				transport.New(baseURL).
					Post("/v1beta/models/"+ModelCarbon4+":generateContent").
					MatchHeader("X-Goog-Api-Key", apiKey).
					Reply(http.StatusOK).
					JSON(map[string]any{
						"candidates": []map[string]any{{
							"content": map[string]any{
								"parts": []map[string]any{{"text": "ok"}},
							},
						}},
					})
			}

			client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
				APIKey:     apiKey,
				BaseURL:    baseURL,
				HTTPClient: &http.Client{Transport: transport},
			})
			Expect(err).NotTo(HaveOccurred())

			_, _, err = client.AnalyzeSegmentWithModel(context.Background(), baseURL+"/files/v", "video/mp4", 0, time.Second, "analyze", ModelCarbon4)
			Expect(err).NotTo(HaveOccurred())
			_, _, err = client.AnalyzeSegmentWithModel(WithMaxOutputTokens(context.Background(), 16384), baseURL+"/files/v", "video/mp4", 0, time.Second, "analyze", ModelCarbon4)
			Expect(err).NotTo(HaveOccurred())
			Expect(transport.Verify()).To(Succeed())

			var firstBody, secondBody struct {
				GenerationConfig struct {
					MaxOutputTokens int32 `json:"maxOutputTokens"`
				} `json:"generationConfig"`
			}
			Expect(json.Unmarshal(transport.Requests()[0].Body, &firstBody)).To(Succeed())
			Expect(json.Unmarshal(transport.Requests()[1].Body, &secondBody)).To(Succeed())
			Expect(firstBody.GenerationConfig.MaxOutputTokens).To(Equal(int32(32768)))
			Expect(secondBody.GenerationConfig.MaxOutputTokens).To(Equal(int32(16384)))
			Expect(IsGemini4FrontierModel(ModelCarbon4)).To(BeTrue())
			Expect(IsGemini4FrontierModel(ModelNeon4)).To(BeTrue())
			Expect(IsGemini4FrontierModel(ModelHydrogen4)).To(BeFalse())
			Expect(IsGemini4FrontierModel(ModelHelium)).To(BeFalse())
			Expect(IsGemini4FrontierModel(ModelHelium)).To(BeFalse())
		})

		DescribeTable("rejects MAX_TOKENS responses when ResponseSchema or MaxOutputTokens is configured on ModelHydrogen4",
			func(setupCtx func() context.Context) {
				transport := testhelpers.NewMockTransport()
				transport.New(baseURL).
					Post("/v1beta/models/"+ModelHydrogen4+":generateContent").
					MatchHeader("X-Goog-Api-Key", apiKey).
					Reply(http.StatusOK).
					JSON(map[string]any{
						"candidates": []map[string]any{{
							"finishReason": "MAX_TOKENS",
							"content": map[string]any{
								"parts": []map[string]any{{"text": `{"has_exercise":true`}},
							},
						}},
						"usageMetadata": map[string]any{
							"promptTokenCount":     120,
							"candidatesTokenCount": 4096,
							"totalTokenCount":      4216,
						},
					})

				client, err := NewClientWithOptions(context.Background(), zap.NewNop(), Options{
					APIKey:     apiKey,
					BaseURL:    baseURL,
					HTTPClient: &http.Client{Transport: transport},
				})
				Expect(err).NotTo(HaveOccurred())

				_, usage, err := client.generateContent(setupCtx(), ModelHydrogen4, genai.Text("analyze"), nil)
				Expect(err).To(MatchError(ContainSubstring("MAX_TOKENS")))
				Expect(usage).NotTo(BeNil())
				Expect(usage.CandidateTokens).To(Equal(int32(4096)))
			},
			Entry("with WithResponseSchema", func() context.Context {
				return WithResponseSchema(context.Background(), &genai.Schema{
					Type:       genai.TypeObject,
					Properties: map[string]*genai.Schema{"has_exercise": {Type: genai.TypeBoolean}},
					Required:   []string{"has_exercise"},
				})
			}),
			Entry("with WithMaxOutputTokens", func() context.Context {
				return WithMaxOutputTokens(context.Background(), 4096)
			}),
		)
	})
})
