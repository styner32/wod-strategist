package worker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"github.com/oklog/ulid/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/testhelpers"
	"github.com/wod-strategist/api/internal/wodeval"
	"github.com/wod-strategist/api/internal/workoutprogress"
	"go.uber.org/zap"
	"net/http"
	"strings"
	"time"
)

var _ = Describe("WOD full-session evaluation", func() {
	It("rebases final evidence without changing independent observations or carrying pre-WOD capture coordinates", func() {
		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{APIKey: "test", HTTPClient: &http.Client{Transport: transport}})
		Expect(err).To(Succeed())
		transport.New("https://generativelanguage.googleapis.com").Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").Reply(200).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": `{"form":80,"intensity":70,"consistency":75,"movements":{},"summary":"관찰된 수행을 비교했습니다."}`}}}}}})
		start, captureEnd := 120.0, 180.0
		progress := workoutprogress.Build([]workoutprogress.Interval{{ID: "set", Start: 120, End: 180, Activity: "exercise", Movement: "Power Clean", CaptureStart: &start, CaptureEnd: &captureEnd, RepEvents: []activity.Observation{{Movement: "Power Clean", Unit: "reps", Start: 130, End: 132, Complete: true, Evidence: "complete catch and return"}}, FormObservations: []workoutprogress.Observation{{Start: 130, End: 132, Evidence: "visible neutral trunk"}}}}, nil, "source")
		before, err := json.Marshal(progress)
		Expect(err).To(Succeed())
		w := &Worker{GeminiClient: client, logger: zap.NewNop()}
		w.synthesizeWODWithProgress(context.Background(), VideoAnalysisPayload{WorkoutType: "wod"}, wodeval.Start{Seconds: &start, Status: "confirmed"}, []wodSegmentEvidence{{TargetConfirmed: true, Movement: "Power Clean", StartSecs: 120, EndSecs: 180, Form: []string{"visible neutral trunk"}, Pace: []string{"observed cycle"}}}, true, progress, "")
		after, err := json.Marshal(progress)
		Expect(err).To(Succeed())
		Expect(after).To(Equal(before))
		Expect(transport.Verify()).To(Succeed())
		var request struct {
			Contents []struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"contents"`
		}
		Expect(json.Unmarshal(transport.Requests()[0].Body, &request)).To(Succeed())
		prompt := request.Contents[0].Parts[0].Text
		Expect(prompt).To(ContainSubstring(`"start_secs":10`))
		Expect(prompt).NotTo(ContainSubstring(`"start_secs":130`))
		Expect(prompt).NotTo(ContainSubstring(`"capture_start_secs"`))
	})
	It("keeps historical sessions opted out and enables only newly registered WODs", func() {
		conn, err := testhelpers.InitDB()
		Expect(err).To(Succeed())
		testhelpers.CleanupDB(conn)
		profile := testhelpers.CreateProfile(conn, &db.Profile{})
		legacy := testhelpers.CreateSession(conn, &db.Session{SessionID: "WOD-20261013-LEGACY", ProfileID: profile.ID, WorkoutType: "wod"})
		w := &Worker{DB: conn, logger: zap.NewNop()}
		p := VideoAnalysisPayload{SessionID: legacy.SessionID, ProfileID: profile.ID, WorkoutType: "wod"}
		Expect(w.ensureWODEvaluationSession(context.Background(), p)).To(Succeed())
		Expect(w.wodEvaluationVersion(context.Background(), p)).To(Equal(0))
		p.SessionID = "WOD-20261013-NEW"
		Expect(w.ensureWODEvaluationSession(context.Background(), p)).To(Succeed())
		Expect(w.wodEvaluationVersion(context.Background(), p)).To(Equal(1))
		oldTime := time.Now().Add(-48 * time.Hour)
		location, err := time.LoadLocation("Asia/Seoul")
		Expect(err).To(Succeed())
		p.SessionID = fmt.Sprintf("WOD-%s-%s", oldTime.In(location).Format("20060102"), ulid.MustNew(ulid.Timestamp(oldTime), rand.Reader).String())
		Expect(w.ensureWODEvaluationSession(context.Background(), p)).To(Succeed())
		Expect(w.wodEvaluationVersion(context.Background(), p)).To(Equal(0))
		p.WorkoutType = "warmup"
		Expect(w.wodEvaluationVersion(context.Background(), p)).To(Equal(0))
	})
	It("requires visible target/onset evidence and accepts a valid start at zero", func() {
		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{APIKey: "test", HTTPClient: &http.Client{Transport: transport}})
		Expect(err).To(Succeed())
		result := `{"seconds":0,"target_confirmed":true,"preceding_activity":"unknown","evidence":"The target begins the first burpee on the first frame"}`
		transport.New("https://generativelanguage.googleapis.com").Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").Reply(200).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": result}}}}}})
		w := &Worker{GeminiClient: client, logger: zap.NewNop()}
		got := w.detectWODStart(context.Background(), VideoAnalysisPayload{}, &gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: time.Minute}, []Segment{{Start: "00:00", End: "00:30", Type: "Burpee"}}, nil)
		Expect(got.Status).To(Equal("confirmed"))
		Expect(got.Seconds).NotTo(BeNil())
		Expect(*got.Seconds).To(Equal(0.0))
		Expect(transport.Verify()).To(Succeed())
	})
	It("clips a segment at the corrected start and preserves later rest gaps", func() {
		seconds := 15.0
		got := trimWODSegments([]Segment{{Start: "00:00", End: "00:10", Type: "Burpee"}, {Start: "00:10", End: "00:20", Type: "Burpee"}, {Start: "00:30", End: "00:40", Type: "Burpee"}}, wodeval.Start{Seconds: &seconds, Status: "confirmed"})
		Expect(got).To(HaveLen(2))
		Expect(convertToSeconds(got[0].Start).Seconds()).To(Equal(15.0))
		Expect(got[1].Start).To(Equal("00:30"))
	})
	It("rejects background activity and evidence beyond the exact segment", func() {
		seg := Segment{Start: "00:10", End: "00:20"}
		_, ok := decodeWODEvidenceList("```wod_evidence\n"+`{"target_confirmed":false,"movement":"Burpee","start_secs":10,"end_secs":20}`+"\n```", seg)
		Expect(ok).To(BeFalse())
		_, ok = decodeWODEvidenceList("```wod_evidence\n"+`{"target_confirmed":true,"movement":"Burpee","start_secs":10,"end_secs":21}`+"\n```", seg)
		Expect(ok).To(BeFalse())
	})
	It("synthesizes all observations without video, history, or pre-WOD waiting", func() {
		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{APIKey: "test", HTTPClient: &http.Client{Transport: transport}})
		Expect(err).NotTo(HaveOccurred())
		transport.New("https://generativelanguage.googleapis.com").Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").Reply(200).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": `{"form":80,"intensity":60,"consistency":90,"movements":{"Burpee":{"form":80,"intensity":60},"Walking":{"form":10}},"summary":"좋습니다."}`}}}}}})
		w := &Worker{GeminiClient: client, logger: zap.NewNop()}
		start := 120.0
		end := 180.0
		evidence := []wodSegmentEvidence{{TargetConfirmed: true, Movement: "Burpee", StartSecs: 120, EndSecs: 130, Pace: []string{"early pace"}}, {TargetConfirmed: true, Movement: "Burpee", StartSecs: 170, EndSecs: 180, Pace: []string{"late pace"}}}
		raw := w.synthesizeWODWithProgress(context.Background(), VideoAnalysisPayload{WorkoutType: "wod"}, wodeval.Start{Seconds: &start, EndSeconds: &end, Status: "confirmed"}, evidence, true, workoutprogress.Progress{}, "")
		score, ok := wodeval.Decode(raw)
		Expect(ok).To(BeTrue())
		Expect(*score.Overall).To(Equal(76))
		Expect(score.Movements).NotTo(HaveKey("Walking"))
		Expect(transport.Verify()).To(Succeed())
		requests := transport.Requests()
		Expect(requests).NotTo(BeEmpty())
		var body map[string]any
		Expect(json.Unmarshal([]byte(requests[0].Body), &body)).To(Succeed())
		text := string(requests[0].Body)
		Expect(text).To(ContainSubstring("early pace"))
		Expect(text).To(ContainSubstring("late pace"))
		Expect(strings.Contains(text, "fileUri")).To(BeFalse())
		Expect(text).NotTo(ContainSubstring(`\"start_secs\":120`))
	})
	It("stays complete across post-WOD footage and verified recording pauses, matching movement names by catalog key", func() {
		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{APIKey: "test", HTTPClient: &http.Client{Transport: transport}})
		Expect(err).NotTo(HaveOccurred())
		transport.New("https://generativelanguage.googleapis.com").Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").Reply(200).JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": `{"form":80,"intensity":60,"consistency":90,"movements":{"power clean":{"form":80,"intensity":60}},"summary":"좋습니다."}`}}}}}})
		set := func(id string, from, to float64) workoutprogress.Interval {
			return workoutprogress.Interval{ID: id, Start: from, End: to, Activity: "exercise", Movement: "Power Clean", FormObservations: []workoutprogress.Observation{{Start: from, End: from + 2, Evidence: "stable catch"}}}
		}
		progress := workoutprogress.Build([]workoutprogress.Interval{set("early", 120, 150), set("late", 150, 180)}, []workoutprogress.Gap{{Start: 180, End: 180.03, Clock: "media", Reason: "not_analyzed"}, {Start: 200, End: 230, Clock: "capture", Reason: "recording_gap"}}, "source")
		evidence := []wodSegmentEvidence{{TargetConfirmed: true, Movement: "Power Clean", StartSecs: 120, EndSecs: 150, Pace: []string{"early pace"}}, {TargetConfirmed: true, Movement: "Power Clean", StartSecs: 150, EndSecs: 180, Pace: []string{"late pace"}}}
		start := 120.0
		w := &Worker{GeminiClient: client, logger: zap.NewNop()}
		score, ok := wodeval.Decode(w.synthesizeWODWithProgress(context.Background(), VideoAnalysisPayload{WorkoutType: "wod"}, wodeval.Start{Seconds: &start, Status: "confirmed"}, evidence, true, progress, "", func(string, *gemini.TokenUsage) {}))
		Expect(ok).To(BeTrue())
		Expect(score.EvidenceStatus).To(Equal("complete"))
		Expect(score.WODStart.EndSeconds).NotTo(BeNil())
		Expect(*score.WODStart.EndSeconds).To(Equal(180.0))
		Expect(score.Intensity).NotTo(BeNil())
		Expect(score.Overall).NotTo(BeNil())
		Expect(score.Movements).To(HaveKey("power clean"))
		Expect(transport.Verify()).To(Succeed())
	})
	It("preserves nullable scores through the public parser and suppresses partial intensity", func() {
		w := &Worker{logger: zap.NewNop()}
		start := 10.0
		end := 100.0
		raw := w.synthesizeWODWithProgress(context.Background(), VideoAnalysisPayload{}, wodeval.Start{Seconds: &start, EndSeconds: &end, Status: "confirmed"}, nil, false, workoutprogress.Progress{}, "")
		parsed := ParseSessionScore("```score\n" + raw + "\n```")
		score, ok := wodeval.Decode(parsed)
		Expect(ok).To(BeTrue())
		Expect(score.Intensity).To(BeNil())
		Expect(score.Overall).To(BeNil())
		Expect(score.WODStart.EndSeconds).To(BeNil())
	})

	It("reuses a previously confirmed auto-detected WODStart without calling Gemini when covered by an exercise segment", func() {
		conn, err := testhelpers.InitDB()
		Expect(err).To(Succeed())
		testhelpers.CleanupDB(conn)
		profile := testhelpers.CreateProfile(conn, &db.Profile{})
		session := testhelpers.CreateSession(conn, &db.Session{
			SessionID:   "WOD-20261014-01JREUSEWODSTART00",
			ProfileID:   profile.ID,
			WorkoutType: "wod",
		})
		testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
			SessionID:    session.SessionID,
			ProfileID:    profile.ID,
			Status:       "COMPLETED",
			SessionScore: `{"evaluation_version":1,"wod_start":{"seconds":12.5,"end_seconds":30,"status":"confirmed","source":"auto"," evidence":"first rep"}}`,
		})

		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).To(Succeed())
		w := &Worker{DB: conn, GeminiClient: client, logger: zap.NewNop()}

		got := w.detectWODStart(
			context.Background(),
			VideoAnalysisPayload{SessionID: session.SessionID, ProfileID: profile.ID, WorkoutType: "wod"},
			&gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: time.Minute},
			[]Segment{{Start: "00:10", End: "00:30", Type: "Burpee"}},
			nil,
		)
		Expect(got.Status).To(Equal("confirmed"))
		Expect(got.Seconds).NotTo(BeNil())
		Expect(*got.Seconds).To(Equal(12.5))
		Expect(transport.Requests()).To(BeEmpty())
	})

	It("queries only a bounded window with MediaResolutionLow, 1 FPS, and LOW thinking for a 0-second candidate", func() {
		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).To(Succeed())
		transport.New("https://generativelanguage.googleapis.com").
			Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": `{"seconds":0,"target_confirmed":true,"preceding_activity":"unknown","evidence":"begins burpee immediately"}`}}}}}})

		w := &Worker{GeminiClient: client, logger: zap.NewNop()}
		got := w.detectWODStart(
			context.Background(),
			VideoAnalysisPayload{WorkoutType: "wod"},
			&gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: 10 * time.Minute},
			[]Segment{{Start: "00:00", End: "00:45", Type: "Burpee"}},
			nil,
		)
		Expect(got.Status).To(Equal("confirmed"))
		Expect(got.Seconds).NotTo(BeNil())
		Expect(*got.Seconds).To(Equal(0.0))
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(1))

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
		Expect(body.Contents[0].Parts[0].VideoMetadata.StartOffset).To(Equal("0s"))
		Expect(body.Contents[0].Parts[0].VideoMetadata.EndOffset).To(Equal("30s"))
		Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())
		Expect(*body.Contents[0].Parts[0].VideoMetadata.FPS).To(Equal(1.0))
		Expect(body.GenerationConfig.MediaResolution).To(Equal("MEDIA_RESOLUTION_LOW"))
		Expect(body.GenerationConfig.ThinkingConfig.ThinkingLevel).To(Equal("LOW"))
	})

	It("queries candidate +/-30s (60s max) for a late-start candidate with and without HR context", func() {
		parseWire := func(raw []byte) (startOffset, endOffset string, fps float64, mediaRes, thinkingLevel, prompt string) {
			var body struct {
				Contents []struct {
					Parts []struct {
						Text          string `json:"text"`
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
			Expect(json.Unmarshal(raw, &body)).To(Succeed())
			Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
			Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())
			for _, part := range body.Contents[0].Parts {
				if part.Text != "" {
					prompt = part.Text
				}
			}
			return body.Contents[0].Parts[0].VideoMetadata.StartOffset,
				body.Contents[0].Parts[0].VideoMetadata.EndOffset,
				*body.Contents[0].Parts[0].VideoMetadata.FPS,
				body.GenerationConfig.MediaResolution,
				body.GenerationConfig.ThinkingConfig.ThinkingLevel,
				prompt
		}

		// Case A: without HR context
		transportNoHR := testhelpers.NewMockTransport()
		clientNoHR, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transportNoHR},
		})
		Expect(err).To(Succeed())
		transportNoHR.New("https://generativelanguage.googleapis.com").
			Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": `{"seconds":489,"target_confirmed":true,"preceding_activity":"rest_setup","evidence":"picks up barbell at 489s"}`}}}}}})

		wNoHR := &Worker{GeminiClient: clientNoHR, logger: zap.NewNop()}
		gotNoHR := wNoHR.detectWODStart(
			context.Background(),
			VideoAnalysisPayload{WorkoutType: "wod"},
			&gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: 25 * time.Minute},
			[]Segment{{Start: "08:05", End: "12:00", Type: "Thruster"}},
			nil,
		)
		Expect(gotNoHR.Status).To(Equal("confirmed"))
		Expect(gotNoHR.Seconds).NotTo(BeNil())
		Expect(*gotNoHR.Seconds).To(Equal(489.0))
		Expect(transportNoHR.Verify()).To(Succeed())

		startOffset, endOffset, fps, mediaRes, thinkingLevel, prompt := parseWire(transportNoHR.Requests()[0].Body)
		Expect(startOffset).To(Equal("455s"))
		Expect(endOffset).To(Equal("515s"))
		Expect(fps).To(Equal(1.0))
		Expect(mediaRes).To(Equal("MEDIA_RESOLUTION_LOW"))
		Expect(thinkingLevel).To(Equal("LOW"))
		Expect(prompt).To(ContainSubstring("Thruster"))

		// Case B: with DB and completed valid HR timeline around 485s
		conn, err := testhelpers.InitDB()
		Expect(err).To(Succeed())
		testhelpers.CleanupDB(conn)
		profile := testhelpers.CreateProfile(conn, &db.Profile{})
		session := testhelpers.CreateSession(conn, &db.Session{
			SessionID:   "WOD-20261201-01JHRWODSTARTWINDOW000",
			ProfileID:   profile.ID,
			WorkoutType: "wod",
		})
		chunkStart, chunkEnd := 450.0, 600.0
		testhelpers.CreateChunkAnalysisResult(conn, &db.ChunkAnalysisResult{
			SessionID:      session.SessionID,
			ProfileID:      profile.ID,
			Status:         "COMPLETED",
			StartSecs:      &chunkStart,
			EndSecs:        &chunkEnd,
			MediaStartSecs: &chunkStart,
			MediaEndSecs:   &chunkEnd,
		})
		testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
			SessionID:        session.SessionID,
			ProfileID:        profile.ID,
			Status:           "COMPLETED",
			SensorState:      db.SensorStateCompleted,
			SensorVersion:    1,
			SensorProcessing: db.JSONDocument(`{"request_id":"req-1","target_generation":"gen-1","calculation_inputs":{"calculation_version":1}}`),
			SensorTimeline: db.JSONDocument(`{
				"clock":"capture_clock",
				"source":{"request_id":"req-1","source_generation":"gen-1","sensor_version":"1","hr_calculation_version":1},
				"points":[
					{"start_ms":460000,"heart_rate_bpm":{"status":"valid","value":112}},
					{"start_ms":488000,"heart_rate_bpm":{"status":"valid","value":146}}
				]
			}`),
		})

		transportHR := testhelpers.NewMockTransport()
		clientHR, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transportHR},
		})
		Expect(err).To(Succeed())
		transportHR.New("https://generativelanguage.googleapis.com").
			Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": `{"seconds":489,"target_confirmed":true,"preceding_activity":"rest_setup","evidence":"picks up barbell at 489s"}`}}}}}})

		wHR := &Worker{DB: conn, GeminiClient: clientHR, logger: zap.NewNop()}
		gotHR := wHR.detectWODStart(
			context.Background(),
			VideoAnalysisPayload{SessionID: session.SessionID, ProfileID: profile.ID, WorkoutType: "wod"},
			&gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: 25 * time.Minute},
			[]Segment{{Start: "08:05", End: "12:00", Type: "Thruster"}},
			nil,
		)
		Expect(gotHR.Status).To(Equal("confirmed"))
		Expect(gotHR.Seconds).NotTo(BeNil())
		Expect(*gotHR.Seconds).To(Equal(489.0))
		Expect(transportHR.Verify()).To(Succeed())

		startOffset, endOffset, fps, mediaRes, thinkingLevel, prompt = parseWire(transportHR.Requests()[0].Body)
		Expect(startOffset).To(Equal("455s"))
		Expect(endOffset).To(Equal("515s"))
		Expect(fps).To(Equal(1.0))
		Expect(mediaRes).To(Equal("MEDIA_RESOLUTION_LOW"))
		Expect(thinkingLevel).To(Equal("LOW"))
		Expect(prompt).To(ContainSubstring(`"bpm":146`))
	})

	It("ensures at least candidate+15s window end when the first segment is shorter than 15s", func() {
		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).To(Succeed())
		transport.New("https://generativelanguage.googleapis.com").
			Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": `{"seconds":486,"target_confirmed":true,"preceding_activity":"rest_setup","evidence":"starts short thruster set"}`}}}}}})

		w := &Worker{GeminiClient: client, logger: zap.NewNop()}
		got := w.detectWODStart(
			context.Background(),
			VideoAnalysisPayload{WorkoutType: "wod"},
			&gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: 25 * time.Minute},
			[]Segment{{Start: "08:05", End: "08:12", Type: "Thruster"}},
			nil,
		)
		Expect(got.Status).To(Equal("confirmed"))
		Expect(transport.Verify()).To(Succeed())

		var body struct {
			Contents []struct {
				Parts []struct {
					VideoMetadata *struct {
						StartOffset string `json:"startOffset"`
						EndOffset   string `json:"endOffset"`
					} `json:"videoMetadata"`
				} `json:"parts"`
			} `json:"contents"`
		}
		Expect(json.Unmarshal(transport.Requests()[0].Body, &body)).To(Succeed())
		Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
		Expect(body.Contents[0].Parts[0].VideoMetadata.StartOffset).To(Equal("455s"))
		Expect(body.Contents[0].Parts[0].VideoMetadata.EndOffset).To(Equal("500s"))
	})

	It("returns unresolved after a single bounded query on segments[0] when seconds is null or target is unconfirmed without advancing to segments[1]", func() {
		segments := []Segment{
			{Start: "01:00", End: "01:20", Type: "Clean"},
			{Start: "04:00", End: "06:00", Type: "Clean"},
			{Start: "08:00", End: "10:00", Type: "Clean"},
		}
		assertBoundedLowResRequest := func(raw []byte, expectedStart, expectedEnd string) {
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
			Expect(json.Unmarshal(raw, &body)).To(Succeed())
			Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
			Expect(body.Contents[0].Parts[0].VideoMetadata.StartOffset).To(Equal(expectedStart))
			Expect(body.Contents[0].Parts[0].VideoMetadata.EndOffset).To(Equal(expectedEnd))
			Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())
			Expect(*body.Contents[0].Parts[0].VideoMetadata.FPS).To(Equal(1.0))
			Expect(body.GenerationConfig.MediaResolution).To(Equal("MEDIA_RESOLUTION_LOW"))
			Expect(body.GenerationConfig.ThinkingConfig.ThinkingLevel).To(Equal("LOW"))
		}

		// Case 1: seconds is null -> returns unresolved after 1 query on segments[0]
		transportNull := testhelpers.NewMockTransport()
		clientNull, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transportNull},
		})
		Expect(err).To(Succeed())
		transportNull.New("https://generativelanguage.googleapis.com").
			Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": `{"seconds":null,"target_confirmed":true,"preceding_activity":"rest_setup","evidence":"brief practice rep"}`}}}}}})

		wNull := &Worker{GeminiClient: clientNull, logger: zap.NewNop()}
		gotNull := wNull.detectWODStart(
			context.Background(),
			VideoAnalysisPayload{WorkoutType: "wod"},
			&gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: 25 * time.Minute},
			segments,
			nil,
		)
		Expect(gotNull.Status).To(Equal("unresolved"))
		Expect(gotNull.Seconds).To(BeNil())
		Expect(transportNull.Verify()).To(Succeed())
		Expect(transportNull.Requests()).To(HaveLen(1))
		assertBoundedLowResRequest(transportNull.Requests()[0].Body, "30s", "80s")

		// Case 2: target_confirmed is false -> returns unresolved after 1 query on segments[0]
		transportUnconfirmed := testhelpers.NewMockTransport()
		clientUnconfirmed, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transportUnconfirmed},
		})
		Expect(err).To(Succeed())
		transportUnconfirmed.New("https://generativelanguage.googleapis.com").
			Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": `{"seconds":65,"target_confirmed":false,"preceding_activity":"rest_setup","evidence":"occluded athlete"}`}}}}}})

		wUnconfirmed := &Worker{GeminiClient: clientUnconfirmed, logger: zap.NewNop()}
		gotUnconfirmed := wUnconfirmed.detectWODStart(
			context.Background(),
			VideoAnalysisPayload{WorkoutType: "wod"},
			&gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: 25 * time.Minute},
			segments,
			nil,
		)
		Expect(gotUnconfirmed.Status).To(Equal("unresolved"))
		Expect(gotUnconfirmed.Seconds).To(BeNil())
		Expect(transportUnconfirmed.Verify()).To(Succeed())
		Expect(transportUnconfirmed.Requests()).To(HaveLen(1))
		assertBoundedLowResRequest(transportUnconfirmed.Requests()[0].Body, "30s", "80s")
	})

	It("rejects an onset timestamp outside the inspected video window even if covered by another segment", func() {
		transport := testhelpers.NewMockTransport()
		client, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transport},
		})
		Expect(err).To(Succeed())
		// Attempt 0 inspects [30s, 80s]; model hallucinates 245s (which belongs to segments[1]).
		transport.New("https://generativelanguage.googleapis.com").
			Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": `{"seconds":245,"target_confirmed":true,"preceding_activity":"rest_setup","evidence":"hallucinated future set"}`}}}}}})

		w := &Worker{GeminiClient: client, logger: zap.NewNop()}
		got := w.detectWODStart(
			context.Background(),
			VideoAnalysisPayload{WorkoutType: "wod"},
			&gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: 25 * time.Minute},
			[]Segment{
				{Start: "01:00", End: "01:20", Type: "Clean"},
				{Start: "04:00", End: "06:00", Type: "Clean"},
			},
			nil,
		)
		Expect(got.Status).To(Equal("unresolved"))
		Expect(got.Seconds).To(BeNil())
		Expect(transport.Verify()).To(Succeed())
		Expect(transport.Requests()).To(HaveLen(1))
	})

	It("stops as unresolved without advancing to segments[1] when the first window query fails transiently or returns invalid JSON", func() {
		segments := []Segment{
			{Start: "00:05", End: "01:00", Type: "Burpee"},
			{Start: "04:00", End: "06:00", Type: "Burpee"},
		}

		// Case A: transient HTTP 503 error on attempt 0
		transportErr := testhelpers.NewMockTransport()
		clientErr, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transportErr},
		})
		Expect(err).To(Succeed())
		transportErr.New("https://generativelanguage.googleapis.com").
			Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			Reply(http.StatusServiceUnavailable).
			JSON(map[string]any{"error": map[string]any{"message": "temporarily unavailable"}})

		wErr := &Worker{GeminiClient: clientErr, logger: zap.NewNop()}
		gotErr := wErr.detectWODStart(
			context.Background(),
			VideoAnalysisPayload{WorkoutType: "wod"},
			&gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: 25 * time.Minute},
			segments,
			nil,
		)
		Expect(gotErr.Status).To(Equal("unresolved"))
		Expect(gotErr.Seconds).To(BeNil())
		Expect(transportErr.Verify()).To(Succeed())
		Expect(transportErr.Requests()).To(HaveLen(1))

		// Case B: malformed JSON on attempt 0
		transportBadJSON := testhelpers.NewMockTransport()
		clientBadJSON, err := gemini.NewClientWithOptions(context.Background(), zap.NewNop(), gemini.Options{
			APIKey:     "test",
			HTTPClient: &http.Client{Transport: transportBadJSON},
		})
		Expect(err).To(Succeed())
		transportBadJSON.New("https://generativelanguage.googleapis.com").
			Post("/v1beta/models/" + gemini.ModelHydrogen4 + ":generateContent").
			Reply(http.StatusOK).
			JSON(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "not valid json"}}}}}})

		wBadJSON := &Worker{GeminiClient: clientBadJSON, logger: zap.NewNop()}
		gotBadJSON := wBadJSON.detectWODStart(
			context.Background(),
			VideoAnalysisPayload{WorkoutType: "wod"},
			&gemini.UploadResult{FileURI: "https://example.com/video", MIMEType: "video/mp4", VideoDuration: 25 * time.Minute},
			segments,
			nil,
		)
		Expect(gotBadJSON.Status).To(Equal("unresolved"))
		Expect(gotBadJSON.Seconds).To(BeNil())
		Expect(transportBadJSON.Verify()).To(Succeed())
		Expect(transportBadJSON.Requests()).To(HaveLen(1))
	})
})

