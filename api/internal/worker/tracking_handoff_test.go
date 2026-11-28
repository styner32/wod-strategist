package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	promptpkg "github.com/wod-strategist/api/internal/modules/prompt"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

var _ = Describe("Tracking channel", func() {
	It("keeps at most three valid normalized boxes in time order", func() {
		boxes := validTrackingBoxes([]trackingBox{
			{T: 9, Box: []float64{100, 100, 900, 400}},
			{T: 1, Box: []float64{100, 100, 900, 400}},
			{T: 5, Box: []float64{500, 100, 400, 400}}, // ymin >= ymax
			{T: 2, Box: []float64{0, 0, 1200, 10}},     // out of range
			{T: 3, Box: []float64{1, 2, 3}},            // malformed
			{T: 4, Box: []float64{100, 100, 900, 400}},
			{T: 6, Box: []float64{100, 100, 900, 400}},
		})
		Expect(boxes).To(HaveLen(3))
		Expect([]float64{boxes[0].T, boxes[1].T, boxes[2].T}).To(Equal([]float64{1, 4, 6}))
	})

	It("stores box, location and station from target_person but never a model-supplied reference image", func() {
		cues, conf := parseTargetPerson("```target_person\n" + `{"matched_cues":["red shirt"],"ambiguous":false,"confidence":0.9,"boxes":[{"t":1,"box_2d":[100,200,900,500]}],"frame_region":"left","station":"rower","reference_image":"videos/9/other/tracking/1.jpg"}` + "\n```")
		Expect(conf).To(Equal(0.9))
		tp, ok := parseStoredTargetPerson(cues)
		Expect(ok).To(BeTrue())
		Expect(tp.Boxes).To(HaveLen(1))
		Expect(tp.Station).To(Equal("rower"))
		Expect(tp.ReferenceImage).To(BeEmpty())
		legacy, _ := parseTargetPerson("```target_person\n" + `{"matched_cues":["red shirt"],"ambiguous":false,"confidence":0.9}` + "\n```")
		Expect(legacy).To(Equal(`{"matched_cues":["red shirt"],"ambiguous":false,"confidence":0.9}`), "the stored shape is unchanged without tracking fields")

		// Boxes-only block without matched_cues key (e.g. [NO_EXERCISE] rest chunk).
		noCuesInput := "[NO_EXERCISE]\n```target_person\n" + `{"boxes":[{"t":2.5,"box_2d":[110,300,940,610]}],"confidence":0.88,"ambiguous":false,"frame_region":"center","station":"floor"}` + "\n```"
		noCuesJSON, noCuesConf := parseTargetPerson(noCuesInput)
		Expect(noCuesConf).To(Equal(0.88))
		tpNoCues, ok := parseStoredTargetPerson(noCuesJSON)
		Expect(ok).To(BeTrue())
		Expect(tpNoCues.MatchedCues).To(BeEmpty())
		Expect(tpNoCues.Boxes).To(HaveLen(1))
		Expect(stripTargetPerson(stripExerciseTag(noCuesInput))).To(BeEmpty())

		// Duplicate target_person blocks merge boxes instead of dropping the second block.
		dupInput := "좋은 자세입니다.\n```target_person\n" + `{"matched_cues":["black shirt"],"ambiguous":false,"confidence":0.9}` + "\n```\n```target_person\n" + `{"matched_cues":[],"ambiguous":false,"confidence":0.92,"boxes":[{"t":0.5,"box_2d":[120,400,980,620]}],"frame_region":"center","station":"barbell"}` + "\n```"
		dupJSON, dupConf := parseTargetPerson(dupInput)
		Expect(dupConf).To(Equal(0.92))
		tpDup, ok := parseStoredTargetPerson(dupJSON)
		Expect(ok).To(BeTrue())
		Expect(tpDup.MatchedCues).To(Equal([]string{"black shirt"}))
		Expect(tpDup.Boxes).To(HaveLen(1))
		Expect(tpDup.Station).To(Equal("barbell"))
		Expect(stripTargetPerson(dupInput)).To(Equal("좋은 자세입니다."))
	})

	It("emits a single unified target_person instruction without forcing confidence 0.5 when appearance cues are absent", func() {
		w := &Worker{TrackingContinuityEnabled: true}
		trackingPrompt, _ := w.trackingInputs(context.Background(), 1, "WOD-20261026-01ABC", WorkoutTypeWOD, "gs://b/videos/1/WOD-20261026-01ABC/c.mp4", 0)
		fullPrompt := promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{
			WorkoutType:               WorkoutTypeWOD,
			TrackingContinuityEnabled: true,
			TrackingPrompt:            trackingPrompt,
		})
		Expect(fullPrompt).To(ContainSubstring(`"boxes"`))
		Expect(fullPrompt).NotTo(ContainSubstring("confidence는 0.5로 두세요"))
		Expect(bytes.Count([]byte(fullPrompt), []byte("```target_person"))).To(Equal(1))

		disabledPrompt := promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{
			WorkoutType:               WorkoutTypeWOD,
			TrackingContinuityEnabled: false,
		})
		Expect(bytes.Count([]byte(disabledPrompt), []byte("```target_person"))).To(Equal(1))
		Expect(disabledPrompt).NotTo(ContainSubstring("confidence는 0.5로 두세요"))
	})

	It("hands forward only tracking fields, never assessment output", func() {
		prev := db.ChunkAnalysisResult{
			Status: "COMPLETED", ExerciseType: "Row", TargetConfidence: 0.9,
			Output:          "keep your back straight",
			ObservedSignals: `{"movement":"Row","activity_state":"exercise","form_issues_seen":["rounded back"],"rep_count":12}`,
			TargetCues:      `{"matched_cues":["red shirt"],"ambiguous":false,"confidence":0.9,"frame_region":"left","station":"rower"}`,
		}
		h := buildTrackingHandoff(prev, WorkoutTypeWOD)
		raw, err := json.Marshal(h)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(raw)).To(Equal(`{"matched_cues":["red shirt"],"frame_region":"left","station":"rower","activity_state":"exercise","movement_hint":"Row"}`))
		prompt := trackingInputPrompt(h, true, true)
		for _, forbidden := range []string{"keep your back straight", "rounded back", "rep_count", "12"} {
			Expect(prompt).NotTo(ContainSubstring(forbidden))
		}
		Expect(prompt).To(ContainSubstring("첨부 이미지 1"))
		Expect(prompt).To(ContainSubstring("첨부 이미지 2"))
		Expect(prompt).To(ContainSubstring("다른 사람으로 바꾸지 말고"))
		Expect(prompt).To(ContainSubstring("원인이나 변명으로 쓰지 마세요"))

		prev.TargetCues = `{"matched_cues":["red shirt"],"ambiguous":true,"confidence":0.5,"station":"rower"}`
		prev.TargetConfidence = 0.5
		uncertain := buildTrackingHandoff(prev, WorkoutTypeWOD)
		Expect(uncertain.MatchedCues).To(BeEmpty(), "an uncertain target is not handed forward")
		Expect(uncertain.Station).To(BeEmpty())
		Expect(trackingInputPrompt(trackingHandoff{}, false, false)).To(BeEmpty())

		restPrev := db.ChunkAnalysisResult{
			Status:               "COMPLETED",
			ExerciseType:         "",
			ObservedSignals:      `{}`,
			MovementObservations: db.NullableJSONDocument(`{"version":1,"target_state":"identified","activity_state":"rest","events":[],"unassessed":[]}`),
			TargetConfidence:     0.95,
			TargetCues:           `{"matched_cues":["black shirt","red shoes"],"ambiguous":false,"confidence":0.95,"frame_region":"center","station":"barbell"}`,
		}
		restHandoff := buildTrackingHandoff(restPrev, WorkoutTypeWOD)
		Expect(restHandoff.MatchedCues).To(Equal([]string{"black shirt", "red shoes"}))
		Expect(restHandoff.Station).To(Equal("barbell"))
		Expect(restHandoff.ActivityState).To(BeEmpty(), "prior rest state must not prime the next chunk to classify exercise as rest")

		travelingPrev := db.ChunkAnalysisResult{
			Status:           "COMPLETED",
			ExerciseType:     "DB Overhead Walking Lunge",
			ObservedSignals:  `{"movement":"DB Overhead Walking Lunge","activity_state":"exercise"}`,
			TargetConfidence: 0.92,
			TargetCues:       `{"matched_cues":["black shirt","red shoes"],"ambiguous":false,"confidence":0.92,"frame_region":"left","station":"box"}`,
		}
		travelingHandoff := buildTrackingHandoff(travelingPrev, WorkoutTypeWOD)
		Expect(travelingHandoff.FrameRegion).To(BeEmpty(), "traveling movement clears fixed frame_region lock")
		Expect(travelingHandoff.Station).To(Equal("moving"))
		Expect(travelingHandoff.MovementHint).To(Equal("DB Overhead Walking Lunge"))
		travelingPrompt := trackingInputPrompt(travelingHandoff, true, true)
		Expect(travelingPrompt).To(ContainSubstring("고정 스테이션이 아닌 이동형 동작"))
		Expect(travelingPrompt).To(ContainSubstring("ambiguous: true"))

		stationaryLungePrev := db.ChunkAnalysisResult{
			Status:           "COMPLETED",
			ExerciseType:     "Lunge",
			ObservedSignals:  `{"movement":"Lunge","activity_state":"exercise"}`,
			TargetConfidence: 0.92,
			TargetCues:       `{"matched_cues":["black shirt","red shoes"],"ambiguous":false,"confidence":0.92,"frame_region":"left","station":"floor"}`,
		}
		stationaryLungeHandoff := buildTrackingHandoff(stationaryLungePrev, WorkoutTypeWOD)
		Expect(stationaryLungeHandoff.FrameRegion).To(Equal("left"), "stationary lunge keeps existing tracking handoff untouched")
		Expect(stationaryLungeHandoff.Station).To(Equal("floor"))
		Expect(trackingInputPrompt(stationaryLungeHandoff, true, true)).NotTo(ContainSubstring("고정 스테이션이 아닌 이동형 동작"))
	})

	It("selects an in-cycle or mid-chunk usable box and rejects tiny edge slivers", func() {
		// Rejects tiny edge bystander leg crop like [480,0,580,60] (area 6000 < 8000).
		_, ok := selectTrackingReferenceBox([]trackingBox{
			{T: 9.0, Box: []float64{480, 0, 580, 60}},
		}, nil)
		Expect(ok).To(BeFalse())

		// Avoids t=9.0 post-rep drop boundary when an active mid-chunk box exists.
		box, ok := selectTrackingReferenceBox([]trackingBox{
			{T: 1.0, Box: []float64{173, 560, 461, 742}},
			{T: 5.5, Box: []float64{263, 563, 442, 706}},
			{T: 9.0, Box: []float64{172, 574, 452, 725}},
		}, []byte(`{"version":1,"events":[{"movement":"Deadlift","unit":"reps","start_secs":6.5,"end_secs":9.0,"complete":true}]}`))
		Expect(ok).To(BeTrue())
		Expect(box.T).To(Equal(5.5))

		// Prefers box strictly inside an active repetition before the final 0.3s drop.
		inRepBox, ok := selectTrackingReferenceBox([]trackingBox{
			{T: 1.0, Box: []float64{284, 81, 446, 321}},
			{T: 5.0, Box: []float64{144, 13, 442, 171}},
			{T: 8.0, Box: []float64{141, 10, 442, 171}},
		}, []byte(`{"version":1,"events":[{"movement":"Handstand Push-up","unit":"reps","start_secs":7.6,"end_secs":9.2,"complete":true}]}`))
		Expect(ok).To(BeTrue())
		Expect(inRepBox.T).To(Equal(8.0))

		// Prefers box inside an incomplete_cycle unassessed span over a mid-chunk rest/partner-occluded frame when events is empty.
		incompleteBox, ok := selectTrackingReferenceBox([]trackingBox{
			{T: 1.5, Box: []float64{210, 310, 620, 560}},
			{T: 5.0, Box: []float64{180, 200, 880, 640}},
			{T: 9.0, Box: []float64{220, 100, 610, 340}},
		}, []byte(`{"version":1,"events":[],"unassessed":[{"start_secs":0.0,"end_secs":2.2,"reason":"incomplete_cycle","movement":"Power Snatch"}]}`))
		Expect(ok).To(BeTrue())
		Expect(incompleteBox.T).To(Equal(1.5))
	})

	It("marks the target box in pixel space regardless of resolution", func() {
		src := image.NewRGBA(image.Rect(0, 0, 200, 100))
		r := trackingBoxRect(src.Bounds(), []float64{100, 250, 900, 750})
		Expect(r).To(Equal(image.Rect(50, 10, 150, 90)))
		marked := drawTrackingBox(src, []float64{100, 250, 900, 750})
		Expect(marked.At(50, 50)).To(Equal(color.RGBA{R: 0, G: 230, B: 90, A: 255}))
		Expect(marked.At(100, 50)).To(Equal(color.RGBA{}), "the inside of the box is untouched")
	})

	It("is silent when disabled and stores references under the session prefix", func() {
		w := &Worker{}
		prompt, images := w.trackingInputs(context.Background(), 1, "WOD-20261026-01ABC", WorkoutTypeWOD, "gs://b/videos/1/WOD-20261026-01ABC/c.mp4", 10)
		Expect(prompt).To(BeEmpty())
		Expect(images).To(BeNil())
		w.TrackingContinuityEnabled = true
		prompt, images = w.trackingInputs(context.Background(), 1, "WOD-20261026-01ABC", WorkoutTypeWOD, "gs://b/videos/1/WOD-20261026-01ABC/c.mp4", 10)
		Expect(prompt).To(Equal(trackingOutputPrompt))
		Expect(images).To(BeNil())
		Expect(trackingReferenceObject(1, "WOD-20261026-01ABC", 42)).To(Equal("videos/1/WOD-20261026-01ABC/tracking/42.jpg"))
	})

	Context("with stored chunks", func() {
		var (
			dbOnce           sync.Once
			dbConn           *gorm.DB
			w                *Worker
			storageTransport *testhelpers.MockTransport
		)

		BeforeEach(func() {
			dbOnce.Do(func() {
				var err error
				dbConn, err = testhelpers.InitDB()
				Expect(err).NotTo(HaveOccurred())
			})
			testhelpers.CleanupDB(dbConn)
		})

		It("sends the latest continuous reference image and the previous chunk's tracking summary", func() {
			storageTransport = testhelpers.NewMockTransport()
			storageClient, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
			Expect(err).NotTo(HaveOccurred())
			w = &Worker{DB: dbConn, StorageClient: storageClient, BucketName: "test-bucket", logger: zap.NewNop(), TrackingContinuityEnabled: true}
			profile := testhelpers.CreateProfile(dbConn, &db.Profile{})
			sessionID := "WOD-20261026-01M5TWZSMV81CW4DPHQY10DW75"
			start, end := 0.0, 10.0
			prev := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
				SessionID: sessionID, ProfileID: profile.ID, Status: "COMPLETED", ExerciseType: "Row",
				FilePath: fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_0.mp4", profile.ID, sessionID),
				Output:   "keep your back straight", ObservedSignals: `{"movement":"Row","activity_state":"exercise","form_issues_seen":["rounded back"]}`,
				TargetConfidence: 0.9, StartSecs: &start, EndSecs: &end,
			})
			object := trackingReferenceObject(profile.ID, sessionID, prev.ID)
			Expect(dbConn.Model(&db.ChunkAnalysisResult{}).Where("id = ?", prev.ID).Update("target_cues",
				fmt.Sprintf(`{"matched_cues":["red shirt"],"ambiguous":false,"confidence":0.9,"station":"rower","reference_image":%q}`, object)).Error).To(Succeed())

			var jpegBytes bytes.Buffer
			Expect(jpeg.Encode(&jpegBytes, image.NewRGBA(image.Rect(0, 0, 4, 4)), nil)).To(Succeed())
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+object, jpegBytes.Bytes())

			prompt, images := w.trackingInputs(context.Background(), profile.ID, sessionID, WorkoutTypeWOD,
				fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_1.mp4", profile.ID, sessionID), 10)
			Expect(storageTransport.Verify()).To(Succeed())
			Expect(images).To(HaveLen(1), "the anchor equals the latest reference, so it is sent once")
			Expect(prompt).To(ContainSubstring(trackingOutputPrompt))
			Expect(prompt).To(ContainSubstring(`"movement_hint":"Row"`))
			Expect(prompt).To(ContainSubstring(`"station":"rower"`))
			Expect(prompt).NotTo(ContainSubstring("keep your back straight"))
			Expect(prompt).NotTo(ContainSubstring("rounded back"))
		})

		It("prefers the latest active chunk reference over a subsequent [NO_EXERCISE] rest chunk within the fallback window", func() {
			storageTransport = testhelpers.NewMockTransport()
			storageClient, err := testhelpers.NewStorageClient("test-bucket", storageTransport)
			Expect(err).NotTo(HaveOccurred())
			w = &Worker{DB: dbConn, StorageClient: storageClient, BucketName: "test-bucket", logger: zap.NewNop(), TrackingContinuityEnabled: true}
			profile := testhelpers.CreateProfile(dbConn, &db.Profile{})
			sessionID := "WOD-20261028-01M602PXNAAZFKKNKXNSN2D61S"

			s0, e0 := 410.0, 420.0
			activeChunk := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
				SessionID: sessionID, ProfileID: profile.ID, Status: "COMPLETED", ExerciseType: "Handstand Push-up",
				FilePath:         fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_41.mp4", profile.ID, sessionID),
				ObservedSignals:  `{"movement":"Handstand Push-up","activity_state":"exercise"}`,
				TargetConfidence: 0.95, StartSecs: &s0, EndSecs: &e0,
			})
			activeObj := trackingReferenceObject(profile.ID, sessionID, activeChunk.ID)
			Expect(dbConn.Model(&db.ChunkAnalysisResult{}).Where("id = ?", activeChunk.ID).Update("target_cues",
				fmt.Sprintf(`{"matched_cues":["black shirt"],"ambiguous":false,"confidence":0.95,"station":"floor","reference_image":%q}`, activeObj)).Error).To(Succeed())

			s1, e1 := 420.0, 430.0
			falseRestChunk := testhelpers.CreateChunkAnalysisResult(dbConn, &db.ChunkAnalysisResult{
				SessionID: sessionID, ProfileID: profile.ID, Status: "COMPLETED", ExerciseType: "",
				FilePath:             fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_42.mp4", profile.ID, sessionID),
				ObservedSignals:      `{}`,
				MovementObservations: db.NullableJSONDocument(`{"version":1,"target_state":"identified","activity_state":"rest","events":[],"unassessed":[]}`),
				TargetConfidence:     0.85, StartSecs: &s1, EndSecs: &e1,
			})
			restObj := trackingReferenceObject(profile.ID, sessionID, falseRestChunk.ID)
			Expect(dbConn.Model(&db.ChunkAnalysisResult{}).Where("id = ?", falseRestChunk.ID).Update("target_cues",
				fmt.Sprintf(`{"matched_cues":["shorts"],"ambiguous":false,"confidence":0.85,"station":"floor","reference_image":%q}`, restObj)).Error).To(Succeed())

			var activeJPEG bytes.Buffer
			Expect(jpeg.Encode(&activeJPEG, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil)).To(Succeed())
			// Only activeObj should be fetched from GCS; restObj must never be downloaded.
			testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://test-bucket/"+activeObj, activeJPEG.Bytes())

			prompt, images := w.trackingInputs(context.Background(), profile.ID, sessionID, WorkoutTypeWOD,
				fmt.Sprintf("gs://test-bucket/videos/%d/%s/chunk_43.mp4", profile.ID, sessionID), 430.0)
			Expect(storageTransport.Verify()).To(Succeed())
			Expect(images).To(HaveLen(1))
			Expect(prompt).NotTo(ContainSubstring(`"activity_state":"rest"`))
		})
	})
})
