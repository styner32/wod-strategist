package worker

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
)

var _ = Describe("server-split media mapping", func() {
	var runner *media.Runner
	BeforeEach(func() {
		runner = media.NewRunner(true, zap.NewNop())
	})

	It("keeps source presentation times despite MP4 timestamp resets and rejects missing or reordered clips", func() {
		if !hasFfmpeg() {
			Skip("ffmpeg is unavailable")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		directory, err := os.MkdirTemp("", "verified-split-test")
		Expect(err).NotTo(HaveOccurred())
		defer os.RemoveAll(directory)
		source := filepath.Join(directory, "source.mp4")
		output, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=96x64:rate=30", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "8.5", "-c:v", "libx264", "-g", "30", "-bf", "2", "-c:a", "aac", "-y", source).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(output))
		Expect(runFFmpegSplit(ctx, zap.NewNop(), source, filepath.Join(directory, "chunk_%03d.mp4"), 2)).To(Succeed())
		files, err := discoverChunkFiles(directory)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(files)).To(BeNumerically(">", 2))
		duration := runner.ProbeVideoDuration(ctx, source)
		intervals, err := verifiedSplitMediaIntervals(ctx, source, directory, files, duration)
		Expect(err).NotTo(HaveOccurred())
		Expect(intervals[0].Start).To(BeNumerically("~", 0, 1e-6))
		// With B-frame decode delay, the muxer cuts at the 3-second keyframe.
		Expect(intervals[1].Start).To(BeNumerically("~", 3, 1e-6))
		Expect(intervals[len(intervals)-1].End).To(Equal(duration))
		// The fixture has B-frames and AAC encoder delay; accumulating each
		// standalone movie's duration creates an observable source-time drift.
		legacyCursor := 0.0
		maxDrift := 0.0
		for i, name := range files {
			maxDrift = math.Max(maxDrift, math.Abs(legacyCursor-intervals[i].Start))
			legacyCursor += runner.ProbeVideoDuration(ctx, filepath.Join(directory, name))
			if i > 0 {
				Expect(intervals[i-1].End).To(Equal(intervals[i].Start))
			}
		}
		Expect(maxDrift).To(BeNumerically(">", 0.02))
		reordered := append([]string(nil), files...)
		reordered[0], reordered[1] = reordered[1], reordered[0]
		_, err = verifiedSplitMediaIntervals(ctx, source, directory, reordered, duration)
		Expect(err).To(HaveOccurred())
		_, err = verifiedSplitMediaIntervals(ctx, source, directory, files[:len(files)-1], duration)
		Expect(err).To(MatchError(ContainSubstring("omitted source video packets")))
	})

	It("persists the source-video-relative interval separately from capture timestamps", func() {
		database, err := testhelpers.InitDB()
		Expect(err).NotTo(HaveOccurred())
		testhelpers.CleanupDB(database)
		profile := testhelpers.CreateProfile(database, &db.Profile{})
		w := &Worker{DB: database, logger: zap.NewNop()}

		w.saveChunkResultWithContext(
			context.Background(),
			VideoAnalysisPayload{SessionID: "split-media-session", ProfileID: profile.ID},
			"gs://test-bucket/videos/1/split-media-session/split_chunk_000.mp4",
			30.25,
			60.5,
			"COMPLETED",
			"Pull-up",
			"coaching",
			"{}",
			nil,
			"",
		)

		var result db.ChunkAnalysisResult
		Expect(database.Where("session_id = ?", "split-media-session").First(&result).Error).To(Succeed())
		Expect(result.StartSecs).NotTo(BeNil())
		Expect(result.EndSecs).NotTo(BeNil())
		Expect(result.MediaStartSecs).NotTo(BeNil())
		Expect(result.MediaEndSecs).NotTo(BeNil())
		Expect(*result.StartSecs).To(Equal(30.25))
		Expect(*result.EndSecs).To(Equal(60.5))
		Expect(*result.MediaStartSecs).To(Equal(30.25))
		Expect(*result.MediaEndSecs).To(Equal(60.5))
	})

	It("deduplicates repeated saveChunkResultWithContext writes", func() {
		database, err := testhelpers.InitDB()
		Expect(err).NotTo(HaveOccurred())
		testhelpers.CleanupDB(database)
		profile := testhelpers.CreateProfile(database, &db.Profile{})
		w := &Worker{DB: database, logger: zap.NewNop()}

		sessionID := "split-idempotent-session"
		capStart, capEnd := 118.5, 128.5
		medStart, medEnd := 0.0, 10.0
		testhelpers.CreateChunkAnalysisResult(database, &db.ChunkAnalysisResult{
			SessionID:      sessionID,
			ProfileID:      profile.ID,
			FilePath:       "gs://test-bucket/videos/1/" + sessionID + "/mobile_000.mp4",
			Status:         "COMPLETED",
			HeartRateBPM:   154,
			StartSecs:      &capStart,
			EndSecs:        &capEnd,
			MediaStartSecs: &medStart,
			MediaEndSecs:   &medEnd,
		})

		splitURI := "gs://test-bucket/videos/1/" + sessionID + "/split_chunk_001.mp4"
		p := VideoAnalysisPayload{SessionID: sessionID, ProfileID: profile.ID}
		w.saveChunkResultWithContext(context.Background(), p, splitURI, 10.0, 20.0, "FAILED", "", "An internal error occurred during chunk analysis.", "{}", nil, "")
		w.saveChunkResultWithContext(context.Background(), p, splitURI, 10.0, 20.0, "COMPLETED", "Burpee", "steady pace", "{}", nil, "")
		w.saveChunkResultWithContext(context.Background(), p, splitURI, 10.0, 20.0, "COMPLETED", "Burpee", "duplicate retry", "{}", nil, "")

		var splitRows []db.ChunkAnalysisResult
		Expect(database.Where("session_id = ? AND file_path = ?", sessionID, splitURI).Find(&splitRows).Error).To(Succeed())
		Expect(splitRows).To(HaveLen(1))
		Expect(splitRows[0].Status).To(Equal("COMPLETED"))
		Expect(splitRows[0].Output).To(Equal("steady pace"))
	})
})

var _ = Describe("analyzeChunkInline", func() {
	It("attaches structured JSON response schema to Gemini and persists the parsed chunk result", func() {
		const (
			baseURL = "https://example.test"
			apiKey  = "test-api-key"
		)

		database, err := testhelpers.InitDB()
		Expect(err).NotTo(HaveOccurred())
		testhelpers.CleanupDB(database)

		profile := testhelpers.CreateProfile(database, &db.Profile{Name: "Split Athlete"})
		session := testhelpers.CreateSession(database, &db.Session{
			SessionID:   "WOD-20261203-01SPLITINLINEJSON00000001",
			ProfileID:   profile.ID,
			WorkoutType: "wod",
		})

		transport := testhelpers.NewMockTransport()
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
					"name":     "files/mock-split",
					"uri":      baseURL + "/files/mock-split",
					"mimeType": "video/mp4",
				},
			})
		transport.New(baseURL).
			Get("/v1beta/files/mock-split").
			MatchHeader("X-Goog-Api-Key", apiKey).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"name":  "files/mock-split",
				"state": "ACTIVE",
			})
		transport.New(baseURL).
			Post("/v1beta/models/"+gemini.ModelHydrogen4+":generateContent").
			MatchHeader("X-Goog-Api-Key", apiKey).
			Reply(http.StatusOK).
			JSON(map[string]any{
				"candidates": []map[string]any{{
					"content": map[string]any{
						"parts": []map[string]any{{"text": `{"has_exercise":true,"exercise_type":"Pull-up","coaching_feedback":"팔꿈치를 끝까지 펴 주세요.","observed_signals":{"movement":"Pull-up","activity_state":"exercise","rep_count":4}}`}},
					},
				}},
			})
		transport.New(baseURL).
			Delete("/v1beta/files/mock-split").
			MatchHeader("X-Goog-Api-Key", apiKey).
			Reply(http.StatusOK).
			JSON(map[string]any{})

		gemClient, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:       apiKey,
			BaseURL:      baseURL,
			HTTPClient:   &http.Client{Transport: transport},
			PollInterval: time.Millisecond,
			Sleep:        func(time.Duration) {},
		})
		Expect(err).NotTo(HaveOccurred())

		w := NewWorker(database, nil, "test-bucket", gemClient, nil, zap.NewNop())
		localPath := filepath.Join(GinkgoT().TempDir(), "chunk.mp4")
		Expect(os.WriteFile(localPath, []byte("fake-mp4"), 0o644)).To(Succeed())

		gcsURI := "gs://test-bucket/videos/1/" + session.SessionID + "/split_chunk_000.mp4"
		err = w.analyzeChunkInline(context.Background(), localPath, gcsURI, VideoAnalysisPayload{
			SessionID: session.SessionID,
			ProfileID: profile.ID,
		}, 0, 10, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(transport.Verify()).To(Succeed())

		var reqBody struct {
			GenerationConfig struct {
				ResponseMIMEType string `json:"responseMimeType"`
				ResponseSchema   *struct {
					Type       string         `json:"type"`
					Properties map[string]any `json:"properties"`
				} `json:"responseSchema"`
			} `json:"generationConfig"`
		}
		Expect(json.Unmarshal(transport.Requests()[3].Body, &reqBody)).To(Succeed())
		Expect(reqBody.GenerationConfig.ResponseMIMEType).To(Equal("application/json"))
		Expect(reqBody.GenerationConfig.ResponseSchema).NotTo(BeNil())
		Expect(reqBody.GenerationConfig.ResponseSchema.Type).To(Equal("OBJECT"))
		Expect(reqBody.GenerationConfig.ResponseSchema.Properties).To(HaveKey("has_exercise"))
		Expect(reqBody.GenerationConfig.ResponseSchema.Properties).To(HaveKey("exercise_type"))
		Expect(reqBody.GenerationConfig.ResponseSchema.Properties).To(HaveKey("coaching_feedback"))
		Expect(reqBody.GenerationConfig.ResponseSchema.Properties).To(HaveKey("observed_signals"))
		Expect(reqBody.GenerationConfig.ResponseSchema.Properties).To(HaveKey("target_person"))

		var saved db.ChunkAnalysisResult
		Expect(database.Where("session_id = ? AND file_path = ?", session.SessionID, gcsURI).First(&saved).Error).To(Succeed())
		Expect(saved.ExerciseType).To(Equal("Pull-up"))
		Expect(saved.Output).To(Equal("팔꿈치를 끝까지 펴 주세요."))
		var signals map[string]any
		Expect(json.Unmarshal([]byte(saved.ObservedSignals), &signals)).To(Succeed())
		Expect(signals).To(HaveKeyWithValue("movement", "Pull-up"))
		Expect(signals).To(HaveKeyWithValue("rep_count", float64(4)))
	})
})
