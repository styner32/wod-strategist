package video_analysis

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	"github.com/wod-strategist/api/internal/modules/media"
	"github.com/wod-strategist/api/internal/testhelpers"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type fakeChunkGemini struct {
	analysis    string
	geminiFile  string
	usage       *gemini.TokenUsage
	err         error
	plainCalls  int
	imageCalls  int
	lastImages  [][]byte
	deletedFile []string
}

func (f *fakeChunkGemini) AnalyzeChunkVideo(_ context.Context, _, _, _ string) (string, string, *gemini.TokenUsage, error) {
	f.plainCalls++
	return f.analysis, f.geminiFile, f.usage, f.err
}

func (f *fakeChunkGemini) AnalyzeChunkVideoWithImages(_ context.Context, _, _, _ string, images [][]byte) (string, string, *gemini.TokenUsage, error) {
	f.imageCalls++
	f.lastImages = images
	return f.analysis, f.geminiFile, f.usage, f.err
}

func (f *fakeChunkGemini) DeleteFile(_ context.Context, name string) error {
	f.deletedFile = append(f.deletedFile, name)
	return nil
}

var _ = Describe("ValidateChunkData", func() {
	var (
		ctx      context.Context
		database *gorm.DB
		profile  db.Profile
		other    db.Profile
		sess     db.Session
	)

	BeforeEach(func() {
		ctx = context.Background()
		database = ensureVideoAnalysisTestDB()
		testhelpers.CleanupDB(database)
		profile = testhelpers.CreateProfile(database, &db.Profile{Name: "Athlete"})
		other = testhelpers.CreateProfile(database, &db.Profile{Name: "Other"})
		sess = testhelpers.CreateSession(database, &db.Session{
			SessionID:   "WOD-20261201-01VAVALIDATESESS000000001",
			ProfileID:   profile.ID,
			WorkoutType: "wod",
		})
	})

	It("rejects invalid file paths, missing entities, and profile mismatches, and returns valid records", func() {
		_, _, err := ValidateChunkData(ctx, database, profile.ID, sess.SessionID, "/local/chunk.mp4")
		Expect(err).To(MatchError(ErrInvalidFilePath))

		_, _, err = ValidateChunkData(ctx, database, profile.ID+9999, sess.SessionID, "gs://b/videos/1/s/c.mp4")
		Expect(err).To(MatchError(ErrProfileNotFound))

		_, _, err = ValidateChunkData(ctx, database, profile.ID, "WOD-20261201-01VAMISSINGSESS000000001", "gs://b/videos/1/s/c.mp4")
		Expect(err).To(MatchError(ErrSessionNotFound))

		_, _, err = ValidateChunkData(ctx, database, other.ID, sess.SessionID, "gs://b/videos/1/s/c.mp4")
		Expect(err).To(MatchError(ErrInvalidSessionProfile))

		gotProfile, gotSess, err := ValidateChunkData(ctx, database, profile.ID, sess.SessionID, "gs://b/videos/1/s/c.mp4")
		Expect(err).NotTo(HaveOccurred())
		Expect(gotProfile.ID).To(Equal(profile.ID))
		Expect(gotSess.SessionID).To(Equal(sess.SessionID))
	})
})

var _ = Describe("AnalyzeChunkVideo", func() {
	var (
		ctx      context.Context
		database *gorm.DB
		profile  db.Profile
		sess     db.Session
		runner   *media.Runner
	)

	BeforeEach(func() {
		ctx = context.Background()
		database = ensureVideoAnalysisTestDB()
		testhelpers.CleanupDB(database)
		profile = testhelpers.CreateProfile(database, &db.Profile{Name: "Athlete", FitnessLevel: "intermediate"})
		sess = testhelpers.CreateSession(database, &db.Session{
			SessionID:   "WOD-20261201-01VAANALYZESESS0000000001",
			ProfileID:   profile.ID,
			WorkoutType: "wod",
		})
		runner = media.NewRunner(false, zap.NewNop())
	})

	It("returns wrapped download errors without invoking Gemini", func() {
		storage := &fakeChunkStorage{files: map[string][]byte{}}
		gem := &fakeChunkGemini{analysis: "[EXERCISE: Deadlift]\n좋은 자세입니다."}
		localPath := filepath.Join(GinkgoT().TempDir(), "chunk.mp4")

		_, _, _, err := AnalyzeChunkVideo(ctx, database, runner, storage, gem, &profile, &sess, localPath, "gs://test-bucket/missing.mp4", 42, 0, 0, ChunkAnalysisOptions{})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to download chunk file from GCS"))
		Expect(storage.generations).To(Equal([]int64{42}))
		Expect(gem.plainCalls).To(Equal(0))
		Expect(gem.imageCalls).To(Equal(0))
	})

	It("uses AnalyzeChunkVideo without prior refs, cleans up geminiFile, and tolerates motion probe failure on non-video bytes", func() {
		gcsURI := "gs://test-bucket/videos/chunk_000.mp4"
		storage := &fakeChunkStorage{files: map[string][]byte{gcsURI: []byte("not-a-real-mp4")}}
		tokenUsage := &gemini.TokenUsage{TotalTokens: 120}
		gem := &fakeChunkGemini{
			analysis:   "[EXERCISE: Air Squat]\n무릎 정렬이 좋습니다.",
			geminiFile: "files/gemini-chunk-000",
			usage:      tokenUsage,
		}
		localPath := filepath.Join(GinkgoT().TempDir(), "chunk.mp4")

		analysis, motionScore, usage, err := AnalyzeChunkVideo(ctx, database, runner, storage, gem, &profile, &sess, localPath, gcsURI, 7, 0, 145, ChunkAnalysisOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(analysis).To(ContainSubstring("Air Squat"))
		Expect(motionScore).To(BeNil())
		Expect(usage).To(Equal(tokenUsage))
		Expect(storage.generations).To(Equal([]int64{7}))
		Expect(gem.plainCalls).To(Equal(1))
		Expect(gem.imageCalls).To(Equal(0))
		Expect(gem.deletedFile).To(Equal([]string{"files/gemini-chunk-000"}))
	})

	It("returns ErrChunkAnalysisEmpty and deletes geminiFile when Gemini returns empty output", func() {
		gcsURI := "gs://test-bucket/videos/chunk_empty.mp4"
		storage := &fakeChunkStorage{files: map[string][]byte{gcsURI: []byte("not-a-real-mp4")}}
		gem := &fakeChunkGemini{
			analysis:   "",
			geminiFile: "files/gemini-empty",
			usage:      &gemini.TokenUsage{TotalTokens: 10},
		}
		localPath := filepath.Join(GinkgoT().TempDir(), "chunk.mp4")

		_, _, usage, err := AnalyzeChunkVideo(ctx, database, runner, storage, gem, &profile, &sess, localPath, gcsURI, 0, 0, 0, ChunkAnalysisOptions{})
		Expect(errors.Is(err, ErrChunkAnalysisEmpty)).To(BeTrue())
		Expect(usage).NotTo(BeNil())
		Expect(gem.deletedFile).To(Equal([]string{"files/gemini-empty"}))
	})

	It("attaches prior tracking reference images and calls AnalyzeChunkVideoWithImages when continuity is enabled", func() {
		refObj := "videos/1/s/tracking/ref_0.jpg"
		cuesRaw, err := json.Marshal(TargetPersonOutput{
			MatchedCues:    []string{"black hoodie"},
			Confidence:     0.94,
			FrameRegion:    "center",
			Station:        "barbell",
			ReferenceImage: refObj,
		})
		Expect(err).NotTo(HaveOccurred())

		start0, end0 := 0.0, 10.0
		testhelpers.CreateChunkAnalysisResult(database, &db.ChunkAnalysisResult{
			SessionID:        sess.SessionID,
			ProfileID:        profile.ID,
			FilePath:         "gs://test-bucket/videos/chunk_000.mp4",
			Status:           "COMPLETED",
			ExerciseType:     "Deadlift",
			StartSecs:        &start0,
			EndSecs:          &end0,
			TargetConfidence: 0.94,
			TargetCues:       string(cuesRaw),
		})

		chunkURI := "gs://test-bucket/videos/chunk_010.mp4"
		storage := &fakeChunkStorage{
			files: map[string][]byte{
				chunkURI:                          []byte("not-a-real-mp4"),
				"gs://test-bucket/" + refObj:      []byte("jpeg-ref-bytes"),
			},
		}
		gem := &fakeChunkGemini{
			analysis:   "[EXERCISE: Deadlift]\n좋은 유지입니다.",
			geminiFile: "files/gemini-chunk-010",
		}
		localPath := filepath.Join(GinkgoT().TempDir(), "chunk_010.mp4")

		analysis, _, _, err := AnalyzeChunkVideo(ctx, database, runner, storage, gem, &profile, &sess, localPath, chunkURI, 11, 10.0, 0, ChunkAnalysisOptions{
			TrackingContinuityEnabled: true,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(analysis).To(ContainSubstring("Deadlift"))
		Expect(gem.imageCalls).To(Equal(1))
		Expect(gem.plainCalls).To(Equal(0))
		Expect(gem.lastImages).To(Equal([][]byte{[]byte("jpeg-ref-bytes")}))
		Expect(gem.deletedFile).To(Equal([]string{"files/gemini-chunk-010"}))
	})
})

var _ = Describe("buildChunkPromptInput", func() {
	It("decodes hints, injuries, profile summary, and prior traveling movement", func() {
		injuries := "right shoulder"
		male := "male"
		profile := &db.Profile{
			Gender:       &male,
			FitnessLevel: "advanced",
		}
		sess := &db.Session{
			SessionID:      "WOD-20261201-01VAPROMPTINPUT00000001",
			WorkoutType:    "wod",
			WODDescription: "For Time: 21-15-9",
			MovementHints:  db.JSONDocument(`[" Thruster ", "thruster", "Pull-up"]`),
		}
		profile.Injuries = &injuries

		in := buildChunkPromptInput(
			context.Background(),
			nil,
			profile,
			sess,
			[]db.ChunkAnalysisResult{{ID: 1, ExerciseType: "Walking Lunge"}},
			162,
			ChunkAnalysisOptions{
				TrackingContinuityEnabled: true,
				CaptureFeedbackEnabled:    true,
				ActivityCountingEnabled:   true,
			},
			"\nTRACKING",
		)

		Expect(in.MovementHints).To(Equal([]string{"Thruster", "Pull-up"}))
		Expect(in.Injuries).To(Equal([]string{"right shoulder"}))
		Expect(in.PersonalProfile).To(Equal("성별: 남, 피트니스 레벨: 고급"))
		Expect(in.HasPriorTravelingMovement).To(BeTrue())
		Expect(in.HeartRateBPM).To(Equal(162))
		Expect(in.TrackingPrompt).To(Equal("\nTRACKING"))
	})
})
