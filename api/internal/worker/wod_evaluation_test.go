package worker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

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
	"gorm.io/gorm"
)

var _ = Describe("trimWODSegments", func() {
	It("clips a segment at the corrected start and preserves later rest gaps", func() {
		seconds := 15.0
		segments := []Segment{
			{Start: "00:00", End: "00:10", Type: "Burpee"},
			{Start: "00:10", End: "00:20", Type: "Burpee"},
			{Start: "00:30", End: "00:40", Type: "Burpee"},
		}

		got := trimWODSegments(
			segments,
			wodeval.Start{Seconds: &seconds, Status: "confirmed"},
		)
		Expect(got).To(HaveLen(2))
		Expect(convertToSeconds(got[0].Start).Seconds()).To(Equal(15.0))
		Expect(got[1].Start).To(Equal("00:30"))
	})

	It("drops segments with malformed timestamps while preserving valid 0:00 segments", func() {
		seconds := 0.0
		segments := []Segment{
			{Start: "00:00", End: "00:10", Type: "Burpee"},
			{Start: "bad", End: "00:20", Type: "Air Squat"},
			{Start: "00:20", End: "bad", Type: "Pull-up"},
		}

		got := trimWODSegments(
			segments,
			wodeval.Start{Seconds: &seconds, Status: "confirmed"},
		)
		Expect(got).To(Equal([]Segment{{Start: "00:00", End: "00:10", Type: "Burpee"}}))
	})
})

var _ = Describe("decodeWODEvidenceList", func() {
	seg := Segment{Start: "00:10", End: "00:20"}
	wrapEvidence := func(body string) string {
		return "```wod_evidence\n" + body + "\n```"
	}

	It("rejects unconfirmed background activity", func() {
		raw := wrapEvidence(`{
			"target_confirmed": false,
			"movement": "Burpee",
			"start_secs": 10,
			"end_secs": 20
		}`)

		_, ok := decodeWODEvidenceList(raw, seg)
		Expect(ok).To(BeFalse())
	})

	It("rejects evidence extending beyond the segment bounds", func() {
		raw := wrapEvidence(`{
			"target_confirmed": true,
			"movement": "Burpee",
			"start_secs": 10,
			"end_secs": 21
		}`)

		_, ok := decodeWODEvidenceList(raw, seg)
		Expect(ok).To(BeFalse())
	})
})

var _ = Describe("synthesizeWODWithProgress observation coverage", func() {
	makeWorker := func(transport *testhelpers.MockTransport) *Worker {
		client := newTestGeminiClient(transport, func(opts *gemini.Options) {
			opts.APIKey = "test"
		})
		return &Worker{
			GeminiClient: client,
			logger:       zap.NewNop(),
		}
	}

	makeSet := func(id string, from, to float64) workoutprogress.Interval {
		return workoutprogress.Interval{
			ID:       id,
			Start:    from,
			End:      to,
			Activity: "exercise",
			Movement: "Power Clean",
			RepEvents: []activity.Observation{
				{
					Movement: "Power Clean",
					Unit:     "reps",
					Start:    from + 1,
					End:      from + 3,
					Complete: true,
					Evidence: "complete rep",
				},
			},
			FormObservations: []workoutprogress.Observation{
				{Start: from + 1, End: from + 3, Evidence: "stable catch"},
			},
			PaceObservations: []workoutprogress.Observation{
				{Start: from + 1, End: from + 3, Evidence: "steady pace"},
			},
		}
	}

	It("keeps partial evidence_status while returning scores, end_seconds, and continuous coverage for confirmed start", func() {
		transport := testhelpers.NewMockTransport()
		mockGeminiTextSuccess(transport, `{
			"form": 80,
			"intensity": 60,
			"consistency": 90,
			"movements": {"Power Clean": {"form": 80, "intensity": 60}},
			"summary": "98.8% 구간을 관찰했습니다."
		}`)
		w := makeWorker(transport)

		progress := workoutprogress.Build(
			[]workoutprogress.Interval{makeSet("early", 10, 60), makeSet("late", 61.2, 110)},
			[]workoutprogress.Gap{{Start: 60, End: 61.2, Clock: "media", Reason: "not_visible"}},
			"source",
		)
		evidence := []wodSegmentEvidence{
			{TargetConfirmed: true, Movement: "Power Clean", StartSecs: 10, EndSecs: 60, Pace: []string{"early pace"}},
			{TargetConfirmed: true, Movement: "Power Clean", StartSecs: 61.2, EndSecs: 110, Pace: []string{"late pace"}},
		}
		start := 10.0

		raw := w.synthesizeWODWithProgress(
			context.Background(),
			VideoAnalysisPayload{WorkoutType: "wod"},
			wodeval.Start{Seconds: &start, Status: "confirmed"},
			evidence,
			true,
			progress,
			"",
			func(string, *gemini.TokenUsage) {},
		)

		score, ok := wodeval.Decode(raw)
		Expect(ok).To(BeTrue())
		Expect(score.EvidenceStatus).To(Equal("partial"))
		Expect(score.Form).To(HaveValue(Equal(80)))
		Expect(score.Intensity).To(HaveValue(Equal(60)))
		Expect(score.Consistency).To(HaveValue(Equal(90)))
		Expect(score.Overall).To(HaveValue(Equal(76)))
		Expect(score.WODStart.EndSeconds).To(HaveValue(Equal(110.0)))
		Expect(score.ObservationCoverage).To(HaveValue(BeNumerically("~", 0.988, 1e-9)))
		Expect(score.ObservedSeconds).To(HaveValue(BeNumerically("~", 98.8, 1e-9)))
		Expect(score.UnobservedSeconds).To(HaveValue(BeNumerically("~", 1.2, 1e-9)))
		Expect(transport.Verify()).To(Succeed())
	})

	It("returns scores and coverage when WOD start is unresolved while keeping training load window invalid", func() {
		transport := testhelpers.NewMockTransport()
		mockGeminiTextSuccess(transport, `{
			"form": 80,
			"intensity": 60,
			"consistency": 90,
			"movements": {"Power Clean": {"form": 80, "intensity": 60}},
			"summary": "시작 시점은 미확정입니다."
		}`)
		w := makeWorker(transport)

		progress := workoutprogress.Build(
			[]workoutprogress.Interval{makeSet("early", 0, 50), makeSet("late", 51.2, 100)},
			[]workoutprogress.Gap{{Start: 50, End: 51.2, Clock: "media", Reason: "not_visible"}},
			"source",
		)
		evidence := []wodSegmentEvidence{
			{TargetConfirmed: true, Movement: "Power Clean", StartSecs: 0, EndSecs: 50, Pace: []string{"early pace"}},
			{TargetConfirmed: true, Movement: "Power Clean", StartSecs: 51.2, EndSecs: 100, Pace: []string{"late pace"}},
		}

		raw := w.synthesizeWODWithProgress(
			context.Background(),
			VideoAnalysisPayload{WorkoutType: "wod"},
			wodeval.Start{Status: "unresolved", Source: "video"},
			evidence,
			true,
			progress,
			"",
			func(string, *gemini.TokenUsage) {},
		)

		score, ok := wodeval.Decode(raw)
		Expect(ok).To(BeTrue())
		Expect(score.EvidenceStatus).To(Equal("partial"))
		Expect(score.WODStart.Status).To(Equal("unresolved"))
		Expect(score.WODStart.EndSeconds).To(BeNil())
		Expect(wodeval.ValidWindow(score.WODStart)).To(BeFalse())
		Expect(score.Intensity).To(HaveValue(Equal(60)))
		Expect(score.Consistency).To(HaveValue(Equal(90)))
		Expect(score.Overall).To(HaveValue(Equal(76)))
		Expect(score.ObservationCoverage).To(HaveValue(BeNumerically("~", 0.988, 1e-9)))
		Expect(transport.Verify()).To(Succeed())
	})

	It("withholds consistency and overall when partial coverage has only a single non-comparable observation", func() {
		transport := testhelpers.NewMockTransport()
		mockGeminiTextSuccess(transport, `{
			"form": 80,
			"intensity": 60,
			"consistency": 90,
			"movements": {"Power Clean": {"form": 80, "intensity": 60}},
			"summary": "단일 관찰"
		}`)
		w := makeWorker(transport)

		progress := workoutprogress.Build(
			[]workoutprogress.Interval{makeSet("only", 0, 50)},
			[]workoutprogress.Gap{{Start: 50, End: 55, Clock: "media", Reason: "not_visible"}},
			"source",
		)
		evidence := []wodSegmentEvidence{
			{TargetConfirmed: true, Movement: "Power Clean", StartSecs: 0, EndSecs: 55, Pace: []string{"single pace"}},
		}
		start := 0.0

		raw := w.synthesizeWODWithProgress(
			context.Background(),
			VideoAnalysisPayload{WorkoutType: "wod"},
			wodeval.Start{Seconds: &start, Status: "confirmed"},
			evidence,
			true,
			progress,
			"",
			func(string, *gemini.TokenUsage) {},
		)

		score, ok := wodeval.Decode(raw)
		Expect(ok).To(BeTrue())
		Expect(score.Form).To(HaveValue(Equal(80)))
		Expect(score.Intensity).To(HaveValue(Equal(60)))
		Expect(score.Consistency).To(BeNil())
		Expect(score.Overall).To(BeNil())
		Expect(score.ObservationCoverage).To(HaveValue(BeNumerically("~", 0.9091, 1e-9)))
		Expect(transport.Verify()).To(Succeed())
	})
})

var _ = Describe("WOD full-session evaluation", Ordered, ContinueOnFailure, func() {
	var (
		conn      *gorm.DB
		transport *testhelpers.MockTransport
		w         *Worker
	)

	BeforeAll(func() {
		conn = ensureWorkerTestDB()

		transport = testhelpers.NewMockTransport()
		client := newTestGeminiClient(transport, func(opts *gemini.Options) {
			opts.APIKey = "test"
		})

		w = &Worker{
			DB:           conn,
			GeminiClient: client,
			logger:       zap.NewNop(),
		}
	})

	BeforeEach(func() {
		testhelpers.CleanupDB(conn)
		transport.Reset()
	})

	Describe("ensureWODEvaluationSession", func() {
		var profile db.Profile

		BeforeEach(func() {
			profile = testhelpers.CreateProfile(conn, &db.Profile{})
		})

		It("keeps existing legacy sessions opted out at version 0", func() {
			legacy := testhelpers.CreateSession(conn, &db.Session{
				SessionID:   "WOD-20261013-LEGACY",
				ProfileID:   profile.ID,
				WorkoutType: "wod",
			})
			p := VideoAnalysisPayload{
				SessionID:   legacy.SessionID,
				ProfileID:   profile.ID,
				WorkoutType: "wod",
			}

			Expect(w.ensureWODEvaluationSession(context.Background(), p)).To(Succeed())
			Expect(w.wodEvaluationVersion(context.Background(), p)).To(Equal(0))
		})

		It("enables evaluation version 1 for newly registered WOD sessions", func() {
			p := VideoAnalysisPayload{
				SessionID:   "WOD-20261013-NEW",
				ProfileID:   profile.ID,
				WorkoutType: "wod",
			}

			Expect(w.ensureWODEvaluationSession(context.Background(), p)).To(Succeed())
			Expect(w.wodEvaluationVersion(context.Background(), p)).To(Equal(1))
		})

		It("keeps pre-rollout ULID sessions opted out at version 0", func() {
			oldTime := time.Now().Add(-48 * time.Hour)
			location, err := time.LoadLocation("Asia/Seoul")
			Expect(err).To(Succeed())

			sessionID := fmt.Sprintf(
				"WOD-%s-%s",
				oldTime.In(location).Format("20060102"),
				ulid.MustNew(ulid.Timestamp(oldTime), rand.Reader).String(),
			)
			p := VideoAnalysisPayload{
				SessionID:   sessionID,
				ProfileID:   profile.ID,
				WorkoutType: "wod",
			}

			Expect(w.ensureWODEvaluationSession(context.Background(), p)).To(Succeed())
			Expect(w.wodEvaluationVersion(context.Background(), p)).To(Equal(0))
		})

		It("returns version 0 for non-WOD workout types", func() {
			p := VideoAnalysisPayload{
				SessionID:   "WOD-20261013-NEW",
				ProfileID:   profile.ID,
				WorkoutType: "wod",
			}

			Expect(w.ensureWODEvaluationSession(context.Background(), p)).To(Succeed())
			Expect(w.wodEvaluationVersion(context.Background(), p)).To(Equal(1))

			p.WorkoutType = "warmup"
			Expect(w.wodEvaluationVersion(context.Background(), p)).To(Equal(0))
		})
	})

	Describe("synthesizeWODWithProgress", func() {
		extractTextPrompt := func(raw []byte) string {
			var request struct {
				Contents []struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"contents"`
			}
			Expect(json.Unmarshal(raw, &request)).To(Succeed())
			Expect(request.Contents).NotTo(BeEmpty())
			Expect(request.Contents[0].Parts).NotTo(BeEmpty())
			return request.Contents[0].Parts[0].Text
		}

		It("rebases final evidence without mutating input progress or carrying pre-WOD capture coordinates", func() {
			mockGeminiTextSuccess(transport, `{
				"form": 80,
				"intensity": 70,
				"consistency": 75,
				"movements": {},
				"summary": "관찰된 수행을 비교했습니다."
			}`)

			start, captureEnd := 120.0, 180.0
			progress := workoutprogress.Build(
				[]workoutprogress.Interval{
					{
						ID:           "set",
						Start:        120,
						End:          180,
						Activity:     "exercise",
						Movement:     "Power Clean",
						CaptureStart: &start,
						CaptureEnd:   &captureEnd,
						RepEvents: []activity.Observation{
							{
								Movement: "Power Clean",
								Unit:     "reps",
								Start:    130,
								End:      132,
								Complete: true,
								Evidence: "complete catch and return",
							},
						},
						FormObservations: []workoutprogress.Observation{
							{Start: 130, End: 132, Evidence: "visible neutral trunk"},
						},
					},
				},
				nil,
				"source",
			)
			before, err := json.Marshal(progress)
			Expect(err).To(Succeed())

			evidence := []wodSegmentEvidence{
				{
					TargetConfirmed: true,
					Movement:        "Power Clean",
					StartSecs:       120,
					EndSecs:         180,
					Form:            []string{"visible neutral trunk"},
					Pace:            []string{"observed cycle"},
				},
			}

			w.synthesizeWODWithProgress(
				context.Background(),
				VideoAnalysisPayload{WorkoutType: "wod"},
				wodeval.Start{Seconds: &start, Status: "confirmed"},
				evidence,
				true,
				progress,
				"",
			)

			after, err := json.Marshal(progress)
			Expect(err).To(Succeed())
			Expect(after).To(Equal(before))
			Expect(transport.Verify()).To(Succeed())

			prompt := extractTextPrompt(transport.Requests()[0].Body)
			Expect(prompt).To(ContainSubstring(`"start_secs":10`))
			Expect(prompt).NotTo(ContainSubstring(`"start_secs":130`))
			Expect(prompt).NotTo(ContainSubstring(`"capture_start_secs"`))
		})

		It("synthesizes all observations without video, history, or pre-WOD waiting", func() {
			mockGeminiTextSuccess(transport, `{
				"form": 80,
				"intensity": 60,
				"consistency": 90,
				"movements": {
					"Burpee": {"form": 80, "intensity": 60},
					"Walking": {"form": 10}
				},
				"summary": "좋습니다."
			}`)

			start, end := 120.0, 180.0
			evidence := []wodSegmentEvidence{
				{
					TargetConfirmed: true,
					Movement:        "Burpee",
					StartSecs:       120,
					EndSecs:         130,
					Pace:            []string{"early pace"},
				},
				{
					TargetConfirmed: true,
					Movement:        "Burpee",
					StartSecs:       170,
					EndSecs:         180,
					Pace:            []string{"late pace"},
				},
			}

			raw := w.synthesizeWODWithProgress(
				context.Background(),
				VideoAnalysisPayload{WorkoutType: "wod"},
				wodeval.Start{Seconds: &start, EndSeconds: &end, Status: "confirmed"},
				evidence,
				true,
				workoutprogress.Progress{},
				"",
			)

			score, ok := wodeval.Decode(raw)
			Expect(ok).To(BeTrue())
			Expect(score.Overall).To(HaveValue(Equal(76)))
			Expect(score.Movements).NotTo(HaveKey("Walking"))
			Expect(transport.Verify()).To(Succeed())

			requests := transport.Requests()
			Expect(requests).NotTo(BeEmpty())

			var body map[string]any
			Expect(json.Unmarshal(requests[0].Body, &body)).To(Succeed())
			Expect(string(requests[0].Body)).NotTo(ContainSubstring("fileUri"))

			prompt := extractTextPrompt(requests[0].Body)
			Expect(prompt).To(ContainSubstring("early pace"))
			Expect(prompt).To(ContainSubstring("late pace"))
			Expect(prompt).NotTo(ContainSubstring(`"start_secs":120`))
		})

		It("stays complete across post-WOD footage and verified recording pauses, matching movement names by catalog key", func() {
			mockGeminiTextSuccess(transport, `{
				"form": 80,
				"intensity": 60,
				"consistency": 90,
				"movements": {
					"power clean": {"form": 80, "intensity": 60}
				},
				"summary": "좋습니다."
			}`)

			set := func(id string, from, to float64) workoutprogress.Interval {
				return workoutprogress.Interval{
					ID:       id,
					Start:    from,
					End:      to,
					Activity: "exercise",
					Movement: "Power Clean",
					FormObservations: []workoutprogress.Observation{
						{Start: from, End: from + 2, Evidence: "stable catch"},
					},
				}
			}

			progress := workoutprogress.Build(
				[]workoutprogress.Interval{
					set("early", 120, 150),
					set("late", 150, 180),
				},
				[]workoutprogress.Gap{
					{Start: 180, End: 180.03, Clock: "media", Reason: "not_analyzed"},
					{Start: 200, End: 230, Clock: "capture", Reason: "recording_gap"},
				},
				"source",
			)

			evidence := []wodSegmentEvidence{
				{
					TargetConfirmed: true,
					Movement:        "Power Clean",
					StartSecs:       120,
					EndSecs:         150,
					Pace:            []string{"early pace"},
				},
				{
					TargetConfirmed: true,
					Movement:        "Power Clean",
					StartSecs:       150,
					EndSecs:         180,
					Pace:            []string{"late pace"},
				},
			}

			start := 120.0
			raw := w.synthesizeWODWithProgress(
				context.Background(),
				VideoAnalysisPayload{WorkoutType: "wod"},
				wodeval.Start{Seconds: &start, Status: "confirmed"},
				evidence,
				true,
				progress,
				"",
				func(string, *gemini.TokenUsage) {},
			)

			score, ok := wodeval.Decode(raw)
			Expect(ok).To(BeTrue())
			Expect(score.EvidenceStatus).To(Equal("complete"))
			Expect(score.WODStart.EndSeconds).To(HaveValue(Equal(180.0)))
			Expect(score.Intensity).NotTo(BeNil())
			Expect(score.Overall).NotTo(BeNil())
			Expect(score.Movements).To(HaveKey("power clean"))
			Expect(transport.Verify()).To(Succeed())
		})

		It("preserves nullable scores through the public parser and suppresses partial intensity", func() {
			start, end := 10.0, 100.0
			raw := w.synthesizeWODWithProgress(
				context.Background(),
				VideoAnalysisPayload{},
				wodeval.Start{Seconds: &start, EndSeconds: &end, Status: "confirmed"},
				nil,
				false,
				workoutprogress.Progress{},
				"",
			)

			parsed := ParseSessionScore("```score\n" + raw + "\n```")
			score, ok := wodeval.Decode(parsed)
			Expect(ok).To(BeTrue())
			Expect(score.Intensity).To(BeNil())
			Expect(score.Overall).To(BeNil())
			Expect(score.WODStart.EndSeconds).To(BeNil())
			Expect(transport.Requests()).To(BeEmpty())
		})
	})

	Describe("detectWODStart", func() {
		type wodStartWire struct {
			StartOffset     string
			EndOffset       string
			FPS             float64
			MediaResolution string
			ThinkingLevel   string
			Prompt          string
		}

		parseWODStartWire := func(raw []byte) wodStartWire {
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
			Expect(body.Contents).NotTo(BeEmpty())
			Expect(body.Contents[0].Parts).NotTo(BeEmpty())
			Expect(body.Contents[0].Parts[0].VideoMetadata).NotTo(BeNil())
			Expect(body.Contents[0].Parts[0].VideoMetadata.FPS).NotTo(BeNil())

			var prompt string
			for _, part := range body.Contents[0].Parts {
				if part.Text != "" {
					prompt = part.Text
				}
			}

			return wodStartWire{
				StartOffset:     body.Contents[0].Parts[0].VideoMetadata.StartOffset,
				EndOffset:       body.Contents[0].Parts[0].VideoMetadata.EndOffset,
				FPS:             *body.Contents[0].Parts[0].VideoMetadata.FPS,
				MediaResolution: body.GenerationConfig.MediaResolution,
				ThinkingLevel:   body.GenerationConfig.ThinkingConfig.ThinkingLevel,
				Prompt:          prompt,
			}
		}

		expectBoundedLowResWindow := func(raw []byte, wantStart, wantEnd string) wodStartWire {
			wire := parseWODStartWire(raw)
			Expect(wire.StartOffset).To(Equal(wantStart))
			Expect(wire.EndOffset).To(Equal(wantEnd))
			Expect(wire.FPS).To(Equal(1.0))
			Expect(wire.MediaResolution).To(Equal("MEDIA_RESOLUTION_LOW"))
			Expect(wire.ThinkingLevel).To(Equal("LOW"))
			return wire
		}

		defaultWODUpload := func(duration time.Duration) *gemini.UploadResult {
			return &gemini.UploadResult{
				FileURI:       "https://example.com/video",
				MIMEType:      "video/mp4",
				VideoDuration: duration,
			}
		}

		It("reuses a previously confirmed auto-detected WODStart without calling Gemini when covered by an exercise segment", func() {
			profile := testhelpers.CreateProfile(conn, &db.Profile{})
			session := testhelpers.CreateSession(conn, &db.Session{
				SessionID:   "WOD-20261014-01JREUSEWODSTART00",
				ProfileID:   profile.ID,
				WorkoutType: "wod",
			})
			testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
				SessionID: session.SessionID,
				ProfileID: profile.ID,
				Status:    "COMPLETED",
				SessionScore: `{
					"evaluation_version": 1,
					"wod_start": {
						"seconds": 12.5,
						"end_seconds": 30,
						"status": "confirmed",
						"source": "auto",
						"evidence": "first rep"
					}
				}`,
			})

			got := w.detectWODStart(
				context.Background(),
				VideoAnalysisPayload{
					SessionID:   session.SessionID,
					ProfileID:   profile.ID,
					WorkoutType: "wod",
				},
				defaultWODUpload(time.Minute),
				[]Segment{
					{Start: "00:10", End: "00:30", Type: "Burpee"},
				},
				nil,
			)
			Expect(got.Status).To(Equal("confirmed"))
			Expect(got.Seconds).To(HaveValue(Equal(12.5)))
			Expect(transport.Requests()).To(BeEmpty())
		})

		Context("bounded query window and prompt context", func() {
			It("accepts a valid onset at video time zero without requiring preceding rest_setup", func() {
				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 0,
					"target_confirmed": true,
					"preceding_activity": "unknown",
					"evidence": "The target begins the first burpee on the first frame"
				}`)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{},
					defaultWODUpload(time.Minute),
					[]Segment{
						{Start: "00:00", End: "00:30", Type: "Burpee"},
					},
					nil,
				)
				Expect(got.Status).To(Equal("confirmed"))
				Expect(got.Seconds).To(HaveValue(Equal(0.0)))
				Expect(transport.Verify()).To(Succeed())
			})

			It("queries 0s..30s with MediaResolutionLow, 1 FPS, and LOW thinking for a 0-second candidate", func() {
				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 0,
					"target_confirmed": true,
					"preceding_activity": "unknown",
					"evidence": "begins burpee immediately"
				}`)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(10*time.Minute),
					[]Segment{
						{Start: "00:00", End: "00:45", Type: "Burpee"},
					},
					nil,
				)
				Expect(got.Status).To(Equal("confirmed"))
				Expect(got.Seconds).To(HaveValue(Equal(0.0)))
				Expect(transport.Verify()).To(Succeed())
				Expect(transport.Requests()).To(HaveLen(1))
				expectBoundedLowResWindow(transport.Requests()[0].Body, "0s", "30s")
			})

			It("queries candidate +/-30s (60s max) for a late-start candidate without HR context", func() {
				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 489,
					"target_confirmed": true,
					"preceding_activity": "rest_setup",
					"evidence": "picks up barbell at 489s"
				}`)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					[]Segment{
						{Start: "08:05", End: "12:00", Type: "Thruster"},
					},
					nil,
				)
				Expect(got.Status).To(Equal("confirmed"))
				Expect(got.Seconds).To(HaveValue(Equal(489.0)))
				Expect(transport.Verify()).To(Succeed())

				wire := expectBoundedLowResWindow(transport.Requests()[0].Body, "455s", "515s")
				Expect(wire.Prompt).To(ContainSubstring("Thruster"))
			})

			It("includes nearby valid HR readings in the prompt for a late-start candidate", func() {
				profile := testhelpers.CreateProfile(conn, &db.Profile{})
				session := testhelpers.CreateSession(conn, &db.Session{
					SessionID:   "WOD-20261201-01JHRWODSTARTWINDOW000",
					ProfileID:   profile.ID,
					WorkoutType: "wod",
				})
				// Capture 488s is halfway through the chunk, at media 485s.
				testhelpers.CreateChunkAnalysisResult(conn, &db.ChunkAnalysisResult{
					SessionID:      session.SessionID,
					ProfileID:      profile.ID,
					Status:         "COMPLETED",
					StartSecs:      ptr(450.0),
					EndSecs:        ptr(526.0),
					MediaStartSecs: ptr(450.0),
					MediaEndSecs:   ptr(520.0),
				})
				testhelpers.CreateAnalysisResult(conn, &db.AnalysisResult{
					SessionID:     session.SessionID,
					ProfileID:     profile.ID,
					Status:        "COMPLETED",
					SensorState:   db.SensorStateCompleted,
					SensorVersion: 1,
					SensorProcessing: db.JSONDocument(`{
						"request_id": "req-1",
						"target_generation": "gen-1",
						"calculation_inputs": {
							"calculation_version": 1
						}
					}`),
					SensorTimeline: db.JSONDocument(`{
						"clock": "capture_clock",
						"source": {
							"request_id": "req-1",
							"source_generation": "gen-1",
							"sensor_version": "1",
							"hr_calculation_version": 1
						},
						"points": [
							{"start_ms": 460000, "heart_rate_bpm": {"status": "valid", "value": 112}},
							{"start_ms": 488000, "heart_rate_bpm": {"status": "valid", "value": 146}},
							{"start_ms": 526000, "heart_rate_bpm": {"status": "valid", "value": 159}}
						]
					}`),
				})

				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 489,
					"target_confirmed": true,
					"preceding_activity": "rest_setup",
					"evidence": "picks up barbell at 489s"
				}`)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{
						SessionID:   session.SessionID,
						ProfileID:   profile.ID,
						WorkoutType: "wod",
					},
					defaultWODUpload(25*time.Minute),
					[]Segment{
						{Start: "08:05", End: "12:00", Type: "Thruster"},
					},
					nil,
				)
				Expect(got.Status).To(Equal("confirmed"))
				Expect(got.Seconds).To(HaveValue(Equal(489.0)))
				Expect(transport.Verify()).To(Succeed())

				wire := expectBoundedLowResWindow(transport.Requests()[0].Body, "455s", "515s")
				Expect(wire.Prompt).To(ContainSubstring(`{"seconds":485,"bpm":146}`))
				Expect(wire.Prompt).NotTo(ContainSubstring(`"bpm":159`), "HR samples at capture end are outside the chunk")
			})

			It("extends the window end to at least candidate+15s when the first segment is shorter than 15s", func() {
				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 486,
					"target_confirmed": true,
					"preceding_activity": "rest_setup",
					"evidence": "starts short thruster set"
				}`)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					[]Segment{
						{Start: "08:05", End: "08:12", Type: "Thruster"},
					},
					nil,
				)
				Expect(got.Status).To(Equal("confirmed"))
				Expect(transport.Verify()).To(Succeed())
				expectBoundedLowResWindow(transport.Requests()[0].Body, "455s", "500s")
			})
		})

		Context("when segments[0] reports an invalid onset", func() {
			segments := []Segment{
				{Start: "01:00", End: "01:20", Type: "Clean"},
				{Start: "04:00", End: "06:00", Type: "Clean"},
				{Start: "08:00", End: "10:00", Type: "Clean"},
			}

			It("stops as unresolved after one query when target_confirmed is false", func() {
				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 65,
					"target_confirmed": false,
					"preceding_activity": "rest_setup",
					"evidence": "occluded athlete"
				}`)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					segments,
					nil,
				)
				Expect(got.Status).To(Equal("unresolved"))
				Expect(got.Seconds).To(BeNil())
				Expect(transport.Verify()).To(Succeed())
				Expect(transport.Requests()).To(HaveLen(1))
				expectBoundedLowResWindow(transport.Requests()[0].Body, "30s", "80s")
			})

			It("stops as unresolved after one query when preceding_activity is already exercise", func() {
				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 65,
					"target_confirmed": true,
					"preceding_activity": "exercise",
					"evidence": "already mid-set"
				}`)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					segments,
					nil,
				)
				Expect(got.Status).To(Equal("unresolved"))
				Expect(got.Seconds).To(BeNil())
				Expect(transport.Verify()).To(Succeed())
				Expect(transport.Requests()).To(HaveLen(1))
				expectBoundedLowResWindow(transport.Requests()[0].Body, "30s", "80s")
			})

			It("rejects an onset timestamp outside the inspected video window even if covered by another segment", func() {
				// Attempt 0 inspects [30s, 80s]; model hallucinates 245s (which belongs to segments[1]).
				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 245,
					"target_confirmed": true,
					"preceding_activity": "rest_setup",
					"evidence": "hallucinated future set"
				}`)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					segments[:2],
					nil,
				)
				Expect(got.Status).To(Equal("unresolved"))
				Expect(got.Seconds).To(BeNil())
				Expect(transport.Verify()).To(Succeed())
				Expect(transport.Requests()).To(HaveLen(1))
			})
		})

		Context("segment boundary lead tolerance", func() {
			queryReportedStart := func(segs []Segment, reportedSecs float64) wodeval.Start {
				replyJSON := fmt.Sprintf(`{
					"decision": "onset_confirmed",
					"seconds": %.2f,
					"target_confirmed": true,
					"preceding_activity": "rest_setup",
					"evidence": "first rep initiation"
				}`, reportedSecs)
				mockGeminiTextSuccess(transport, replyJSON)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					segs,
					nil,
				)
				Expect(transport.Verify()).To(Succeed())
				Expect(transport.Requests()).To(HaveLen(1))
				return got
			}

			It("accepts and clamps a confirmed onset up to 1.0s before a segment start", func() {
				// 12/10 bug: 297.0s reported vs segment start 04:57.13 (297.13s) -> accepted and clamped to 297.13s.
				got := queryReportedStart(
					[]Segment{
						{Start: "04:57.13", End: "06:00", Type: "Burpee Box Step-over"},
					},
					297.0,
				)
				Expect(got.Status).To(Equal("confirmed"))
				Expect(got.Seconds).To(HaveValue(BeNumerically("~", 297.13, 0.001)))
			})

			It("rejects an onset more than 1.0s before a segment start", func() {
				// 295.5s is 1.63s before 297.13s -> unresolved.
				got := queryReportedStart(
					[]Segment{
						{Start: "04:57.13", End: "06:00", Type: "Burpee Box Step-over"},
					},
					295.5,
				)
				Expect(got.Status).To(Equal("unresolved"))
				Expect(got.Seconds).To(BeNil())
			})

			It("preserves an exact earlier-segment match over lead clamping to a later segment", func() {
				// 296.2s is inside segments[0] [290, 296.5), even though within 1.0s of segments[1] (297.13s).
				got := queryReportedStart(
					[]Segment{
						{Start: "04:50", End: "04:56.5", Type: "Clean"},
						{Start: "04:57.13", End: "06:00", Type: "Clean"},
					},
					296.2,
				)
				Expect(got.Status).To(Equal("confirmed"))
				Expect(got.Seconds).To(HaveValue(BeNumerically("~", 296.2, 0.001)))
			})

			It("rejects a lead-clamped onset that lands at or past the inspected window end", func() {
				// Attempt 0 inspects [30s, 75s); 74.5s clamps to segments[1].Start (75.20s), which is outside [30s, 75s).
				got := queryReportedStart(
					[]Segment{
						{Start: "01:00", End: "01:10", Type: "Clean"},
						{Start: "01:15.20", End: "02:00", Type: "Clean"},
					},
					74.5,
				)
				Expect(got.Status).To(Equal("unresolved"))
				Expect(got.Seconds).To(BeNil())
			})

			It("rejects a lead-clamped onset moved from 0s to a positive timestamp without preceding rest_setup", func() {
				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 0,
					"target_confirmed": true,
					"preceding_activity": "unknown",
					"evidence": "first rep initiation"
				}`)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					[]Segment{
						{Start: "00:00.50", End: "00:30", Type: "Clean"},
					},
					nil,
				)
				Expect(got.Status).To(Equal("unresolved"))
				Expect(got.Seconds).To(BeNil())
				Expect(transport.Verify()).To(Succeed())
				Expect(transport.Requests()).To(HaveLen(1))
			})
		})

		Context("when earlier candidate segments return seconds null", func() {
			It("advances to the next candidate segment and confirms onset", func() {
				// 12/11 bug: segments[0] has background athlete only (seconds: null) -> advances to segments[1].
				mockGeminiTextSuccess(transport, `{
					"decision": "no_target_exercise",
					"seconds": null,
					"target_confirmed": false,
					"preceding_activity": "rest_setup",
					"evidence": "background athlete only"
				}`)
				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 184,
					"target_confirmed": true,
					"preceding_activity": "rest_setup",
					"evidence": "target begins first HSPU rep"
				}`)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					[]Segment{
						{Start: "00:19", End: "00:29", Type: "Handstand Push-up"},
						{Start: "03:00", End: "04:00", Type: "Handstand Push-up"},
						{Start: "05:00", End: "06:00", Type: "Handstand Push-up"},
					},
					nil,
				)
				Expect(got.Status).To(Equal("confirmed"))
				Expect(got.Seconds).To(HaveValue(Equal(184.0)))
				Expect(transport.Verify()).To(Succeed())

				reqs := transport.Requests()
				Expect(reqs).To(HaveLen(2))
				expectBoundedLowResWindow(reqs[0].Body, "0s", "34s")
				expectBoundedLowResWindow(reqs[1].Body, "150s", "210s")
			})

			It("caps probing at 4 attempts across 5 candidate segments", func() {
				for i := 0; i < 4; i++ {
					mockGeminiTextSuccess(transport, `{
						"decision": "no_target_exercise",
						"seconds": null,
						"target_confirmed": false,
						"preceding_activity": "rest_setup",
						"evidence": "no target onset"
					}`)
				}

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					[]Segment{
						{Start: "00:20", End: "00:30", Type: "Clean"},
						{Start: "02:00", End: "02:30", Type: "Clean"},
						{Start: "04:00", End: "04:30", Type: "Clean"},
						{Start: "06:00", End: "06:30", Type: "Clean"},
						{Start: "08:00", End: "08:30", Type: "Clean"},
					},
					nil,
				)
				Expect(got.Status).To(Equal("unresolved"))
				Expect(got.Seconds).To(BeNil())
				Expect(transport.Verify()).To(Succeed())
				Expect(transport.Requests()).To(HaveLen(4))
			})
		})

		Context("when a candidate segment is longer than the initial 60s window", func() {
			It("inspects the remaining tail of segments[0] and confirms onset before advancing to segments[1]", func() {
				mockGeminiTextSuccess(transport, `{
					"decision": "no_target_exercise",
					"seconds": null,
					"target_confirmed": false,
					"preceding_activity": "rest_setup",
					"evidence": "background athlete only"
				}`)
				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 95,
					"target_confirmed": true,
					"preceding_activity": "rest_setup",
					"evidence": "target begins first clean at 95s"
				}`)

				segments := []Segment{
					{Start: "01:00", End: "02:30", Type: "Clean"},
					{Start: "04:00", End: "04:30", Type: "Clean"},
				}
				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					segments,
					nil,
				)
				Expect(got.Status).To(Equal("confirmed"))
				Expect(got.Seconds).To(HaveValue(Equal(95.0)))
				Expect(transport.Verify()).To(Succeed())

				reqs := transport.Requests()
				Expect(reqs).To(HaveLen(2))
				expectBoundedLowResWindow(reqs[0].Body, "30s", "90s")
				expectBoundedLowResWindow(reqs[1].Body, "80s", "140s")

				trimmed := trimWODSegments(segments, got)
				Expect(trimmed).To(HaveLen(2))
				Expect(convertToSeconds(trimmed[0].Start).Seconds()).To(Equal(95.0))
			})

			It("advances to segments[1] only after inspecting the full span of segments[0]", func() {
				for i := 0; i < 3; i++ {
					mockGeminiTextSuccess(transport, `{
						"decision": "no_target_exercise",
						"seconds": null,
						"target_confirmed": false,
						"preceding_activity": "rest_setup",
						"evidence": "background athlete only"
					}`)
				}
				mockGeminiTextSuccess(transport, `{
					"decision": "onset_confirmed",
					"seconds": 243,
					"target_confirmed": true,
					"preceding_activity": "rest_setup",
					"evidence": "target begins first clean in second segment"
				}`)

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					[]Segment{
						{Start: "01:00", End: "02:30", Type: "Clean"},
						{Start: "04:00", End: "04:30", Type: "Clean"},
					},
					nil,
				)
				Expect(got.Status).To(Equal("confirmed"))
				Expect(got.Seconds).To(HaveValue(Equal(243.0)))
				Expect(transport.Verify()).To(Succeed())

				reqs := transport.Requests()
				Expect(reqs).To(HaveLen(4))
				expectBoundedLowResWindow(reqs[0].Body, "30s", "90s")
				expectBoundedLowResWindow(reqs[1].Body, "80s", "140s")
				expectBoundedLowResWindow(reqs[2].Body, "130s", "150s")
				expectBoundedLowResWindow(reqs[3].Body, "210s", "270s")
			})

			It("stops as unresolved at the 4-attempt cap without advancing to segments[1] while segments[0] still has uninspected footage", func() {
				for i := 0; i < 4; i++ {
					mockGeminiTextSuccess(transport, `{
						"decision": "no_target_exercise",
						"seconds": null,
						"target_confirmed": false,
						"preceding_activity": "rest_setup",
						"evidence": "no target onset"
					}`)
				}
				transport.New(preferredTestGeminiBase).
					Post(preferredTestGeminiPath).
					SetOptional().
					Reply(http.StatusOK).
					JSON(map[string]any{
						"candidates": []any{
							map[string]any{
								"content": map[string]any{
									"parts": []any{
										map[string]any{
											"text": `{
												"decision": "onset_confirmed",
												"seconds": 365,
												"target_confirmed": true,
												"preceding_activity": "rest_setup",
												"evidence": "starts second segment"
											}`,
										},
									},
								},
							},
						},
					})

				segments := []Segment{
					{Start: "01:00", End: "05:00", Type: "Clean"},
					{Start: "06:00", End: "06:30", Type: "Clean"},
				}
				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					segments,
					nil,
				)
				Expect(got.Status).To(Equal("unresolved"))
				Expect(got.Seconds).To(BeNil())
				Expect(trimWODSegments(segments, got)).To(Equal(segments))
				Expect(transport.Verify()).To(Succeed())

				reqs := transport.Requests()
				Expect(reqs).To(HaveLen(4))
				expectBoundedLowResWindow(reqs[0].Body, "30s", "90s")
				expectBoundedLowResWindow(reqs[1].Body, "80s", "140s")
				expectBoundedLowResWindow(reqs[2].Body, "130s", "190s")
				expectBoundedLowResWindow(reqs[3].Body, "180s", "240s")
			})
		})

		Context("when segments[0] returns an ambiguous or malformed null-onset response", func() {
			segments := []Segment{
				{Start: "01:00", End: "01:30", Type: "Clean"},
				{Start: "04:00", End: "04:30", Type: "Clean"},
			}

			expectUnresolvedWithoutAdvancing := func(firstReply string) {
				mockGeminiTextSuccess(transport, firstReply)
				transport.New(preferredTestGeminiBase).
					Post(preferredTestGeminiPath).
					SetOptional().
					Reply(http.StatusOK).
					JSON(map[string]any{
						"candidates": []any{
							map[string]any{
								"content": map[string]any{
									"parts": []any{
										map[string]any{
											"text": `{
												"decision": "onset_confirmed",
												"seconds": 243,
												"target_confirmed": true,
												"preceding_activity": "rest_setup",
												"evidence": "starts second clean set at 243s"
											}`,
										},
									},
								},
							},
						},
					})

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					segments,
					nil,
				)
				Expect(got.Status).To(Equal("unresolved"))
				Expect(got.Seconds).To(BeNil())
				Expect(trimWODSegments(segments, got)).To(Equal(segments))
				Expect(transport.Verify()).To(Succeed())
				Expect(transport.Requests()).To(HaveLen(1))
			}

			It("stops as unresolved and preserves the first segment when target is already mid-set with seconds null", func() {
				expectUnresolvedWithoutAdvancing(`{
					"decision": "ambiguous",
					"seconds": null,
					"target_confirmed": true,
					"preceding_activity": "exercise",
					"evidence": "target mid-set, start obscured"
				}`)
			})

			It("stops as unresolved and preserves the first segment on an empty JSON object response", func() {
				expectUnresolvedWithoutAdvancing(`{}`)
			})

			It("stops as unresolved and preserves the first segment on a JSON null literal response", func() {
				expectUnresolvedWithoutAdvancing(`null`)
			})

			It("stops as unresolved and preserves the first segment when seconds is null without evidence", func() {
				expectUnresolvedWithoutAdvancing(`{
					"decision": "no_target_exercise",
					"seconds": null,
					"target_confirmed": false,
					"preceding_activity": "rest_setup",
					"evidence": ""
				}`)
			})
		})

		Context("when the first window query fails", func() {
			segments := []Segment{
				{Start: "00:05", End: "01:00", Type: "Burpee"},
				{Start: "04:00", End: "06:00", Type: "Burpee"},
			}

			It("stops as unresolved without advancing on a transient HTTP 503 error", func() {
				transport.New(preferredTestGeminiBase).
					Post(preferredTestGeminiPath).
					Reply(http.StatusServiceUnavailable).
					JSON(map[string]any{
						"error": map[string]any{
							"message": "temporarily unavailable",
						},
					})

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					segments,
					nil,
				)
				Expect(got.Status).To(Equal("unresolved"))
				Expect(got.Seconds).To(BeNil())
				Expect(transport.Verify()).To(Succeed())
				Expect(transport.Requests()).To(HaveLen(1))
			})

			It("stops as unresolved without advancing on malformed JSON", func() {
				mockGeminiTextSuccess(transport, "not valid json")

				got := w.detectWODStart(
					context.Background(),
					VideoAnalysisPayload{WorkoutType: "wod"},
					defaultWODUpload(25*time.Minute),
					segments,
					nil,
				)
				Expect(got.Status).To(Equal("unresolved"))
				Expect(got.Seconds).To(BeNil())
				Expect(transport.Verify()).To(Succeed())
				Expect(transport.Requests()).To(HaveLen(1))
			})
		})
	})
})
