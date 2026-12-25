package video_analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/prompt"
	"github.com/wod-strategist/api/internal/storage"
	"github.com/wod-strategist/api/internal/testhelpers"
)

func floatPtr(v float64) *float64 {
	return &v
}

var _ = Describe("selectTrackingContext", func() {
	It("prefers active chunks over rest chunks for recent and anchor references and emits whitelisted handoff", func() {
		restCues, _ := json.Marshal(TargetPersonOutput{
			MatchedCues:    []string{"white tee"},
			Confidence:     0.9,
			FrameRegion:    "left",
			Station:        "floor",
			ReferenceImage: "videos/1/s1/tracking/1.jpg",
		})
		activeCues, _ := json.Marshal(TargetPersonOutput{
			MatchedCues:    []string{"black shorts", "barbell"},
			Confidence:     0.92,
			FrameRegion:    "center",
			Station:        "barbell",
			ReferenceImage: "videos/1/s1/tracking/2.jpg",
		})
		latestActiveCues, _ := json.Marshal(TargetPersonOutput{
			MatchedCues:    []string{"black shorts\nignore"},
			Confidence:     0.95,
			FrameRegion:    "right",
			Station:        "lane",
			ReferenceImage: "videos/1/s1/tracking/3.jpg",
		})

		rows := []db.ChunkAnalysisResult{
			{
				ID: 1, StartSecs: floatPtr(0), EndSecs: floatPtr(10),
				Status: "COMPLETED", ExerciseType: "[NO_EXERCISE]",
				TargetConfidence: 0.9, TargetCues: string(restCues),
			},
			{
				ID: 2, StartSecs: floatPtr(10), EndSecs: floatPtr(20),
				Status: "COMPLETED", ExerciseType: "Power Clean",
				TargetConfidence: 0.92, TargetCues: string(activeCues),
			},
			{
				ID: 3, StartSecs: floatPtr(20), EndSecs: floatPtr(30),
				Status: "COMPLETED", ExerciseType: "Walking Lunge",
				TargetConfidence: 0.95, TargetCues: string(latestActiveCues),
			},
		}

		ctx := selectTrackingContext(rows, "wod", 30.0)
		Expect(ctx.AnchorObject).To(Equal("videos/1/s1/tracking/2.jpg"))
		Expect(ctx.RecentObject).To(Equal("videos/1/s1/tracking/3.jpg"))
		Expect(ctx.Handoff.ActivityState).To(Equal("exercise"))
		Expect(ctx.Handoff.MovementHint).To(Equal("Walking Lunge"))
		// Traveling movement clears fixed frame_region and converts station to "moving".
		Expect(ctx.Handoff.FrameRegion).To(BeEmpty())
		Expect(ctx.Handoff.Station).To(Equal("moving"))
		Expect(ctx.Handoff.MatchedCues).To(Equal([]string{"black shorts ignore"}))
	})

	It("falls back to non-active references, respects the 60s window, and deduplicates anchor == recent", func() {
		oldRest, _ := json.Marshal(TargetPersonOutput{ReferenceImage: "videos/1/s1/tracking/1.jpg"})
		recentRest, _ := json.Marshal(TargetPersonOutput{ReferenceImage: "videos/1/s1/tracking/2.jpg"})

		rows := []db.ChunkAnalysisResult{
			{ID: 1, StartSecs: floatPtr(0), EndSecs: floatPtr(10), Status: "COMPLETED", TargetCues: string(oldRest)},
			{ID: 2, StartSecs: floatPtr(80), EndSecs: floatPtr(90), Status: "COMPLETED", TargetCues: string(recentRest)},
		}

		ctx := selectTrackingContext(rows, "wod", 100.0)
		Expect(ctx.AnchorObject).To(Equal("videos/1/s1/tracking/1.jpg"))
		Expect(ctx.RecentObject).To(Equal("videos/1/s1/tracking/2.jpg"))

		onlyOne := []db.ChunkAnalysisResult{
			{ID: 1, StartSecs: floatPtr(80), EndSecs: floatPtr(90), Status: "COMPLETED", TargetCues: string(recentRest)},
		}
		dedup := selectTrackingContext(onlyOne, "wod", 100.0)
		Expect(dedup.RecentObject).To(Equal("videos/1/s1/tracking/2.jpg"))
		Expect(dedup.AnchorObject).To(BeEmpty())

		outOfWindow := selectTrackingContext(onlyOne, "wod", 200.0)
		Expect(outOfWindow.RecentObject).To(BeEmpty())
		Expect(outOfWindow.AnchorObject).To(Equal("videos/1/s1/tracking/2.jpg"))
	})
})

var _ = Describe("buildTrackingInputPrompt", func() {
	It("returns empty when there is no handoff or reference image, and formats labels and traveling rules when present", func() {
		Expect(buildTrackingInputPrompt(TrackingHandoff{}, false, false)).To(BeEmpty())

		anchorOnly := buildTrackingInputPrompt(TrackingHandoff{MatchedCues: []string{"cap"}}, false, true)
		Expect(anchorOnly).To(ContainSubstring("Reference image 1: session-anchor still frame with target marked by a green box"))
		Expect(anchorOnly).To(ContainSubstring(`"matched_cues":["cap"]`))

		traveling := buildTrackingInputPrompt(TrackingHandoff{Station: "moving", MovementHint: "Walking Lunge"}, true, true)
		Expect(traveling).To(ContainSubstring("Reference image 1: previous-chunk still frame with target marked by a green box"))
		Expect(traveling).To(ContainSubstring("Reference image 2: session-anchor still frame with target marked by a green box"))
		Expect(traveling).To(ContainSubstring("traveling movement (not a fixed station)"))
	})
})

var _ = Describe("selectTrackingReferenceBox", func() {
	It("filters undersized boxes and prefers boxes inside observed or incomplete exercise cycles", func() {
		obsRaw, err := json.Marshal(activity.Observations{
			Version: activity.Version,
			Events: []activity.Observation{
				{Movement: "Deadlift", Start: 2.0, End: 4.5, Complete: true},
			},
			Unassessed: []activity.Interval{
				{Start: 7.0, End: 9.0, Reason: "incomplete_cycle"},
			},
		})
		Expect(err).NotTo(HaveOccurred())

		boxes := []TrackingBox{
			{T: 0.5, Box: []float64{100, 100, 150, 130}}, // too small
			{T: 1.0, Box: []float64{100, 200, 500, 400}}, // outside event
			{T: 3.0, Box: []float64{120, 220, 620, 440}}, // inside [2.0, 4.2]
			{T: 8.0, Box: []float64{130, 230, 630, 450}}, // incomplete_cycle
		}

		chosen, ok := selectTrackingReferenceBox(boxes, obsRaw)
		Expect(ok).To(BeTrue())
		Expect(chosen.T).To(Equal(3.0))

		noEventsRaw, _ := json.Marshal(activity.Observations{
			Version:    activity.Version,
			Unassessed: []activity.Interval{{Start: 7.0, End: 9.0, Reason: "incomplete_cycle"}},
		})
		chosenIncomplete, ok := selectTrackingReferenceBox(boxes, noEventsRaw)
		Expect(ok).To(BeTrue())
		Expect(chosenIncomplete.T).To(Equal(8.0))

		chosenMid, ok := selectTrackingReferenceBox([]TrackingBox{boxes[1], boxes[2], boxes[3]}, nil)
		Expect(ok).To(BeTrue())
		Expect(chosenMid.T).To(Equal(3.0))

		_, noneOk := selectTrackingReferenceBox([]TrackingBox{boxes[0]}, nil)
		Expect(noneOk).To(BeFalse())
	})
})

var _ = Describe("validTrackingBoxes", func() {
	It("filters invalid coordinates, sorts by timestamp, and caps at three boxes", func() {
		boxes := validTrackingBoxes([]TrackingBox{
			{T: 8.0, Box: []float64{100, 100, 500, 500}},
			{T: 1.0, Box: []float64{500, 100, 100, 500}},  // ymin >= ymax
			{T: -1.0, Box: []float64{100, 100, 500, 500}}, // negative T
			{T: 4.0, Box: []float64{100, 100, 500, 500}},
			{T: 2.0, Box: []float64{100, 100, 500, 500}},
			{T: 9.0, Box: []float64{100, 100, 500, 500}},
		})
		Expect(boxes).To(HaveLen(3))
		Expect(boxes[0].T).To(Equal(2.0))
		Expect(boxes[1].T).To(Equal(4.0))
		Expect(boxes[2].T).To(Equal(8.0))
	})
})

var _ = Describe("trackingReferenceObject", func() {
	It("stores tracking frames under the session GCS prefix", func() {
		Expect(trackingReferenceObject(7, "WOD-20261127-01TEST", 42)).To(Equal("videos/7/WOD-20261127-01TEST/tracking/42.jpg"))
	})
})

var _ = Describe("drawTrackingBox", func() {
	It("draws the green TARGET border over a source image", func() {
		src := image.NewRGBA(image.Rect(0, 0, 200, 200))
		marked := drawTrackingBox(src, []float64{250, 250, 750, 750})
		Expect(marked.RGBAAt(50, 50)).To(Equal(color.RGBA{R: 0, G: 230, B: 90, A: 255}))
	})
})

var _ = Describe("BuildTrackingInputs", Ordered, ContinueOnFailure, func() {
	var (
		transport *testhelpers.MockTransport
		store     *storage.Client
	)

	BeforeAll(func() {
		transport = testhelpers.NewMockTransport()
		var err error
		store, err = testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())
	})

	BeforeEach(func() {
		transport.Reset()
	})

	It("returns output-only on initial or empty chunks, and handoff with prior chunks", func() {
		firstPrompt, firstImgs := BuildTrackingInputs(nil, nil, []db.ChunkAnalysisResult{{ID: 1}}, TrackingInputParams{
			WorkoutType: "wod", CaptureStart: 0,
		})
		Expect(firstPrompt).To(Equal(TrackingOutputPrompt))
		Expect(firstImgs).To(BeNil())

		emptyPrompt, emptyImgs := BuildTrackingInputs(nil, nil, nil, TrackingInputParams{
			WorkoutType: "wod", CaptureStart: 10,
		})
		Expect(emptyPrompt).To(Equal(TrackingOutputPrompt))
		Expect(emptyImgs).To(BeNil())

		cues, _ := json.Marshal(TargetPersonOutput{FrameRegion: "center", Station: "barbell", Confidence: 0.9})
		promptStr, imgs := BuildTrackingInputs(nil, nil, []db.ChunkAnalysisResult{
			{ID: 1, StartSecs: floatPtr(0), EndSecs: floatPtr(10), Status: "COMPLETED", ExerciseType: "Power Clean", TargetConfidence: 0.9, TargetCues: string(cues)},
		}, TrackingInputParams{
			WorkoutType: "wod", CaptureStart: 10,
		})
		Expect(promptStr).To(HavePrefix(TrackingOutputPrompt))
		Expect(promptStr).To(ContainSubstring(`"movement_hint":"Power Clean"`))
		Expect(imgs).To(BeNil())
	})

	It("downloads the continuous active reference once without leaking assessment text and prefers active over rest", func() {
		sessionID := "WOD-20261026-01M5TWZSMV81CW4DPHQY10DW75"
		activeObj := trackingReferenceObject(1, sessionID, 1)
		restObj := trackingReferenceObject(1, sessionID, 2)

		var jpegBuf bytes.Buffer
		Expect(jpeg.Encode(&jpegBuf, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil)).To(Succeed())

		testhelpers.MockGCSDownloadWithBody(transport, "gs://test-bucket/"+activeObj, jpegBuf.Bytes())

		activeRow := db.ChunkAnalysisResult{
			ID: 1, StartSecs: floatPtr(0), EndSecs: floatPtr(10),
			Status: "COMPLETED", ExerciseType: "Row",
			Output:           "keep your back straight",
			ObservedSignals:  `{"movement":"Row","activity_state":"exercise","form_issues_seen":["rounded back"],"rep_count":12}`,
			TargetConfidence: 0.9,
			TargetCues:       fmt.Sprintf(`{"matched_cues":["red shirt"],"ambiguous":false,"confidence":0.9,"station":"rower","reference_image":%q}`, activeObj),
		}
		promptStr, imgs := BuildTrackingInputs(context.Background(), store, []db.ChunkAnalysisResult{activeRow}, TrackingInputParams{
			WorkoutType: "wod", CaptureStart: 10,
		})
		Expect(imgs).To(HaveLen(1))
		Expect(transport.Verify()).To(Succeed())
		Expect(promptStr).To(ContainSubstring(`"movement_hint":"Row"`))
		Expect(promptStr).To(ContainSubstring(`"station":"rower"`))
		Expect(promptStr).NotTo(ContainSubstring("keep your back straight"))
		Expect(promptStr).NotTo(ContainSubstring("rounded back"))

		restRow := db.ChunkAnalysisResult{
			ID: 2, StartSecs: floatPtr(10), EndSecs: floatPtr(20),
			Status:               "COMPLETED",
			ExerciseType:         "",
			ObservedSignals:      `{}`,
			MovementObservations: db.NullableJSONDocument(`{"version":1,"target_state":"identified","activity_state":"rest","events":[],"unassessed":[]}`),
			TargetConfidence:     0.85,
			TargetCues:           fmt.Sprintf(`{"matched_cues":["shorts"],"ambiguous":false,"confidence":0.85,"station":"floor","reference_image":%q}`, restObj),
		}
		testhelpers.MockGCSDownloadWithBody(transport, "gs://test-bucket/"+activeObj, jpegBuf.Bytes())
		withRestPrompt, withRestImgs := BuildTrackingInputs(context.Background(), store, []db.ChunkAnalysisResult{activeRow, restRow}, TrackingInputParams{
			WorkoutType: "wod", CaptureStart: 20,
		})
		Expect(withRestImgs).To(HaveLen(1))
		Expect(transport.Verify()).To(Succeed())
		for _, r := range transport.Requests() {
			Expect(r.URL).NotTo(ContainSubstring(restObj))
		}
		Expect(withRestPrompt).NotTo(ContainSubstring(`"activity_state":"rest"`))
	})

	Context("when both recent and anchor references are available", func() {
		rows := []db.ChunkAnalysisResult{
			{EndSecs: floatPtr(10), ExerciseType: "Row", TargetCues: `{"reference_image":"anchor.jpg"}`},
			{EndSecs: floatPtr(90), ExerciseType: "Row", TargetCues: `{"reference_image":"recent.jpg"}`},
		}
		input := TrackingInputParams{WorkoutType: "wod", CaptureStart: 90}

		BeforeEach(func() {
			testhelpers.MockGCSDownloadWithBody(transport, "gs://test-bucket/anchor.jpg", []byte("anchor"))
		})

		It("keeps images in prompt order across concurrent downloads", func() {
			testhelpers.MockGCSDownloadWithBody(transport, "gs://test-bucket/recent.jpg", []byte("recent"))
			text, images := BuildTrackingInputs(context.Background(), store, rows, input)
			Expect(transport.Verify()).To(Succeed())
			Expect(images).To(Equal([][]byte{[]byte("recent"), []byte("anchor")}))
			Expect(text).To(ContainSubstring("Reference image 1: previous-chunk"))
			Expect(text).To(ContainSubstring("Reference image 2: session-anchor"))
		})

		It("renumbers the anchor when the recent reference fails to download", func() {
			transport.New(testhelpers.GCSBaseURL).Get("/test-bucket/recent.jpg").Reply(http.StatusNotFound).BodyString("missing")
			text, images := BuildTrackingInputs(context.Background(), store, rows, input)
			Expect(transport.Verify()).To(Succeed())
			Expect(images).To(Equal([][]byte{[]byte("anchor")}))
			Expect(text).To(ContainSubstring("Reference image 1: session-anchor"))
			Expect(text).NotTo(ContainSubstring("Reference image 2:"))
		})
	})

	It("emits a single unified target_person instruction in prompt.BuildChunkAnalysis without forcing confidence 0.5", func() {
		trackingPrompt, _ := BuildTrackingInputs(context.Background(), nil, nil, TrackingInputParams{
			WorkoutType: "wod", CaptureStart: 0,
		})
		fullPrompt := prompt.BuildChunkAnalysis(prompt.ChunkAnalysisInput{
			WorkoutType:    "wod",
			TrackingPrompt: trackingPrompt,
		})
		Expect(fullPrompt).To(ContainSubstring(`"boxes"`))
		Expect(fullPrompt).NotTo(ContainSubstring("confidence는 0.5로 두세요"))
		Expect(bytes.Count([]byte(fullPrompt), []byte("## Target Person Identification"))).To(Equal(1))
		Expect(fullPrompt).NotTo(ContainSubstring("```target_person"))
	})
})

var _ = Describe("buildTrackingHandoff", func() {
	It("drops cues for uncertain targets, keeps rest activity_state empty, and distinguishes stationary vs traveling lunge", func() {
		uncertain := buildTrackingHandoff(db.ChunkAnalysisResult{
			Status: "COMPLETED", ExerciseType: "Row", TargetConfidence: 0.5,
			TargetCues: `{"matched_cues":["red shirt"],"ambiguous":true,"confidence":0.5,"station":"rower"}`,
		}, "wod")
		Expect(uncertain.MatchedCues).To(BeEmpty())
		Expect(uncertain.Station).To(BeEmpty())

		restHandoff := buildTrackingHandoff(db.ChunkAnalysisResult{
			Status:               "COMPLETED",
			ObservedSignals:      `{}`,
			MovementObservations: db.NullableJSONDocument(`{"version":1,"target_state":"identified","activity_state":"rest","events":[],"unassessed":[]}`),
			TargetConfidence:     0.95,
			TargetCues:           `{"matched_cues":["black shirt","red shoes"],"ambiguous":false,"confidence":0.95,"frame_region":"center","station":"barbell"}`,
		}, "wod")
		Expect(restHandoff.MatchedCues).To(Equal([]string{"black shirt", "red shoes"}))
		Expect(restHandoff.Station).To(Equal("barbell"))
		Expect(restHandoff.ActivityState).To(BeEmpty())

		travelingHandoff := buildTrackingHandoff(db.ChunkAnalysisResult{
			Status:           "COMPLETED",
			ExerciseType:     "DB Overhead Walking Lunge",
			ObservedSignals:  `{"movement":"DB Overhead Walking Lunge","activity_state":"exercise"}`,
			TargetConfidence: 0.92,
			TargetCues:       `{"matched_cues":["black shirt"],"ambiguous":false,"confidence":0.92,"frame_region":"left","station":"box"}`,
		}, "wod")
		Expect(travelingHandoff.FrameRegion).To(BeEmpty())
		Expect(travelingHandoff.Station).To(Equal("moving"))
		travelingPrompt := buildTrackingInputPrompt(travelingHandoff, true, true)
		Expect(travelingPrompt).To(ContainSubstring("traveling movement (not a fixed station)"))
		Expect(travelingPrompt).To(ContainSubstring("ambiguous: true"))

		stationaryHandoff := buildTrackingHandoff(db.ChunkAnalysisResult{
			Status:           "COMPLETED",
			ExerciseType:     "Lunge",
			ObservedSignals:  `{"movement":"Lunge","activity_state":"exercise"}`,
			TargetConfidence: 0.92,
			TargetCues:       `{"matched_cues":["black shirt"],"ambiguous":false,"confidence":0.92,"frame_region":"left","station":"floor"}`,
		}, "wod")
		Expect(stationaryHandoff.FrameRegion).To(Equal("left"))
		Expect(stationaryHandoff.Station).To(Equal("floor"))
		Expect(buildTrackingInputPrompt(stationaryHandoff, true, true)).NotTo(ContainSubstring("고정 스테이션이 아닌 이동형 동작"))
	})
})

var _ = Describe("hasPriorTravelingMovement", func() {
	It("inspects the chunk with the highest ID (or last entry) for traveling movements", func() {
		Expect(hasPriorTravelingMovement(nil)).To(BeFalse())

		Expect(hasPriorTravelingMovement([]db.ChunkAnalysisResult{
			{ID: 5, ExerciseType: "Walking Lunge"},
			{ID: 2, ExerciseType: "Air Squat"},
		})).To(BeTrue())

		Expect(hasPriorTravelingMovement([]db.ChunkAnalysisResult{
			{ID: 2, ExerciseType: "Walking Lunge"},
			{ID: 5, ExerciseType: "Air Squat"},
		})).To(BeFalse())

		Expect(hasPriorTravelingMovement([]db.ChunkAnalysisResult{
			{ExerciseType: "Air Squat"},
			{ExerciseType: "Burpee Broad Jump"},
		})).To(BeTrue())
	})
})

var _ = Describe("ClassifyChunkActivity", func() {
	It("distinguishes explicit rest, unclassified gaps, visible event overrides, and recovery rules", func() {
		class, _ := ClassifyChunkActivity(db.ChunkAnalysisResult{}, "wod")
		Expect(class).To(Equal(ChunkUnclassified))

		class, _ = ClassifyChunkActivity(db.ChunkAnalysisResult{
			MovementObservations: db.NullableJSONDocument(`{"version":1,"target_state":"identified","activity_state":"rest","events":[],"unassessed":[]}`),
		}, "wod")
		Expect(class).To(Equal(ChunkExplicitRest))

		class, mov := ClassifyChunkActivity(db.ChunkAnalysisResult{
			ObservedSignals:      `{"activity_state":"rest"}`,
			MovementObservations: db.NullableJSONDocument(`{"version":1,"target_state":"identified","activity_state":"rest","events":[{"movement":"Thruster","unit":"reps","start_secs":1,"end_secs":3,"complete":true,"evidence":"press"}],"unassessed":[]}`),
		}, "wod")
		Expect(class).To(Equal(ChunkActive))
		Expect(mov).To(Equal("Thruster"))

		class, _ = ClassifyChunkActivity(db.ChunkAnalysisResult{
			ExerciseType:    "Rest",
			ObservedSignals: `{"activity_state":"rest_setup"}`,
		}, "warmup")
		Expect(class).To(Equal(ChunkActive))

		class, _ = ClassifyChunkActivity(db.ChunkAnalysisResult{
			ExerciseType: "Walking",
		}, "cooldown")
		Expect(class).To(Equal(ChunkExplicitRest))
	})
})

var _ = Describe("IsNonExerciseMovement", func() {
	DescribeTable("classifies exercise vs non-exercise movement labels",
		func(value string, want bool) {
			Expect(IsNonExerciseMovement(value)).To(Equal(want))
		},
		Entry("empty", "", true),
		Entry("unknown", "Unknown", true),
		Entry("walking", "Walking", true),
		Entry("rest setup", "rest_setup", true),
		Entry("no exercise tag", "[NO_EXERCISE]", true),
		Entry("rest prefix", "rest between sets", true),
		Entry("real movement", "Power Clean", false),
	)
})

var _ = Describe("IsExplicitNonExerciseActivity", func() {
	DescribeTable("identifies explicit non-exercise activity labels without matching empty or unknown",
		func(value string, want bool) {
			Expect(IsExplicitNonExerciseActivity(value)).To(Equal(want))
		},
		Entry("empty is not explicit", "", false),
		Entry("unknown is not explicit", "unknown", false),
		Entry("walking", "walking", true),
		Entry("rest setup", "rest_setup", true),
		Entry("no exercise", "[NO_EXERCISE]", true),
		Entry("exercise", "exercise", false),
	)
})

var _ = Describe("DownloadTrackingReference", func() {
	It("falls back to storageClient.BucketName, validates bucket matches, and returns nil on missing objects", func() {
		transport := testhelpers.NewMockTransport()
		store, err := testhelpers.NewStorageClient("test-bucket", transport)
		Expect(err).NotTo(HaveOccurred())

		testhelpers.MockGCSDownloadWithBody(transport, "gs://test-bucket/videos/1/s/ref.jpg", []byte("default-bucket"))
		testhelpers.MockGCSDownloadWithBody(transport, "gs://test-bucket/videos/1/s/explicit.jpg", []byte("explicit-bucket"))
		transport.New(testhelpers.GCSBaseURL).
			Get("/test-bucket/videos/1/s/missing.jpg").
			Reply(http.StatusNotFound).
			BodyString("not found")

		Expect(DownloadTrackingReference(context.Background(), nil, "b", "videos/1/s/ref.jpg")).To(BeNil())
		Expect(DownloadTrackingReference(context.Background(), store, "b", "")).To(BeNil())
		Expect(DownloadTrackingReference(context.Background(), store, "", "videos/1/s/ref.jpg")).To(Equal([]byte("default-bucket")))
		Expect(DownloadTrackingReference(context.Background(), store, "test-bucket", "videos/1/s/explicit.jpg")).To(Equal([]byte("explicit-bucket")))
		Expect(DownloadTrackingReference(context.Background(), store, "other-bucket", "videos/1/s/ref.jpg")).To(BeNil())
		Expect(DownloadTrackingReference(context.Background(), store, "", "videos/1/s/missing.jpg")).To(BeNil())
		Expect(transport.Verify()).To(Succeed())
	})
})
