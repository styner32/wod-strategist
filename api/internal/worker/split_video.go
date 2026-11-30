package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/gemini"
	promptpkg "github.com/wod-strategist/api/internal/modules/prompt"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"go.uber.org/zap"
)

const (
	// splitChunkDurationSecs is the target duration for each chunk when splitting
	// uploaded videos. Matches the real-time recording chunk interval.
	splitChunkDurationSecs = 10

	// splitAnalysisConcurrency is the number of chunks analyzed in parallel.
	// Bounded to avoid overwhelming the Gemini API rate limits and memory.
	// With ~18s per chunk and 10 workers, a 23-min video (143 chunks) completes
	// in ~4.3 minutes instead of ~43 minutes serially.
	splitAnalysisConcurrency = 10
)

// splitAndAnalyzeChunks splits a downloaded video into ~10-second segments,
// uploads each to GCS, and runs chunk analysis synchronously on each.
// This simulates the real-time recording flow for uploaded videos, providing
// accurate segment data for the two-pass deep analysis.
//
// The chunks are stored at: videos/{profileId}/{sessionId}/split_chunk_{NNN}.mp4
// Each chunk gets a ChunkAnalysisResult record with correct start_secs/end_secs.
func (w *Worker) splitAndAnalyzeChunks(ctx context.Context, videoPath string, p VideoAnalysisPayload) error {
	// 1. Probe total video duration
	totalDuration := w.MediaRunner.ProbeVideoDuration(ctx, videoPath)
	if totalDuration <= 0 {
		return fmt.Errorf("failed to probe video duration or video is empty")
	}

	w.logger.Info("Splitting uploaded video into chunks",
		zap.String("session_id", p.SessionID),
		zap.Float64("total_duration_secs", totalDuration),
		zap.Int("chunk_duration_secs", splitChunkDurationSecs))

	// 2. Create temp directory for split chunks
	tmpDir, err := createTempDir("split")
	if err != nil {
		return fmt.Errorf("failed to create temp dir for splitting: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	// 3. Run FFmpeg segment split
	chunkPattern := filepath.Join(tmpDir, "chunk_%03d.mp4")
	if err := runFFmpegSplit(ctx, w.logger, videoPath, chunkPattern, splitChunkDurationSecs); err != nil {
		return fmt.Errorf("ffmpeg split failed: %w", err)
	}

	// 4. Discover produced chunks (sorted by name for chronological order)
	chunkFiles, err := discoverChunkFiles(tmpDir)
	if err != nil {
		return fmt.Errorf("failed to discover chunk files: %w", err)
	}

	if len(chunkFiles) == 0 {
		return fmt.Errorf("ffmpeg split produced no chunk files")
	}

	w.logger.Info("FFmpeg split completed",
		zap.String("session_id", p.SessionID),
		zap.Int("chunk_count", len(chunkFiles)))
	intervals, err := verifiedSplitMediaIntervals(ctx, videoPath, tmpDir, chunkFiles, totalDuration)
	if err != nil {
		return fmt.Errorf("verify split source timestamps: %w", err)
	}

	// 5. Process each chunk in parallel: upload to GCS → analyze → save DB record
	// Uses a semaphore to bound concurrency and avoid overwhelming Gemini API.
	// NOTE: With the default asynq task timeout of 30 minutes and 10 concurrent
	// workers (~18s per chunk), this supports videos up to ~160 chunks (~27 min).
	// Videos significantly longer than 27 min may still time out and will be
	// resumed on the next retry via the coverage check + idempotent skip logic.
	var wg sync.WaitGroup
	sem := make(chan struct{}, splitAnalysisConcurrency)
	var errCount atomic.Int32
	var skipCount atomic.Int32
	existingChunks := w.loadCompletedSessionChunks(ctx, p.SessionID)

	for i, chunkFile := range chunkFiles {
		chunkPath := filepath.Join(tmpDir, chunkFile)

		// Standalone MP4 durations can omit source time due to timestamp reset
		// and container edits. Use the matching original packet timestamps.
		startSecs, endSecs := intervals[i].Start, intervals[i].End

		// Skip intervals already covered on the merged media timeline (either by
		// verified mobile chunks or by a previous partial split run).
		if db.IntervalCoveredByChunks(startSecs, endSecs, existingChunks) {
			skipCount.Add(1)
			os.Remove(chunkPath)
			continue
		}

		wg.Add(1)
		sem <- struct{}{} // acquire semaphore slot

		go func(idx int, path string, start, end float64) {
			defer wg.Done()
			defer func() { <-sem }() // release semaphore slot

			w.logger.Info("Processing split chunk",
				zap.String("session_id", p.SessionID),
				zap.Int("chunk_index", idx),
				zap.Int("total_chunks", len(chunkFiles)),
				zap.Float64("start_secs", start),
				zap.Float64("end_secs", end))

			// Start motion probe concurrently with GCS upload
			type probeResult struct {
				score float64
				err   error
			}
			probeChan := make(chan probeResult, 1)
			go func() {
				score, pErr := probeMotionScore(ctx, path)
				probeChan <- probeResult{score: score, err: pErr}
			}()

			// Upload chunk to GCS
			objectName := fmt.Sprintf("videos/%d/%s/split_chunk_%03d.mp4", p.ProfileID, p.SessionID, idx)
			gcsURI, uploadErr := w.StorageClient.UploadFromFile(ctx, path, objectName)

			// Wait for motion probe to finish
			var motionScore *float64
			pRes := <-probeChan
			if pRes.err == nil {
				motionScore = &pRes.score
			} else {
				w.logger.Warn("motion probe failed for split chunk", zap.Int("chunk_index", idx), zap.Error(pRes.err))
			}

			if uploadErr != nil {
				w.logger.Error("Failed to upload split chunk to GCS, skipping",
					zap.Int("chunk_index", idx),
					zap.Error(uploadErr))
				errCount.Add(1)
				os.Remove(path)
				return
			}

			// Run chunk analysis (reuse the same logic as HandleChunkAnalysisWithSessionTask)
			analysisErr := w.analyzeChunkInline(ctx, path, gcsURI, p, start, end, motionScore)
			if analysisErr != nil {
				w.logger.Warn("Chunk analysis failed for split chunk, recording as FAILED",
					zap.Int("chunk_index", idx),
					zap.Error(analysisErr))
				// Still record a FAILED entry so the chunk is tracked
				// Security: Do not expose raw internal error strings to user-facing database fields (CWE-209).
				w.saveChunkResultWithContext(ctx, p, gcsURI, start, end, "FAILED", "", "An internal error occurred during chunk analysis.", "{}", motionScore, "")
				errCount.Add(1)
			}

			// Free the local chunk file immediately to minimize tmpfs usage
			os.Remove(path)
		}(i, chunkPath, startSecs, endSecs)
	}

	wg.Wait()

	if skipped := skipCount.Load(); skipped > 0 {
		w.logger.Info("Skipped already-analyzed chunks",
			zap.String("session_id", p.SessionID),
			zap.Int32("skipped", skipped),
			zap.Int("total_chunks", len(chunkFiles)))
	}

	if failed := errCount.Load(); failed > 0 {
		w.logger.Warn("Some chunks failed during parallel analysis",
			zap.String("session_id", p.SessionID),
			zap.Int32("failed", failed),
			zap.Int("total_chunks", len(chunkFiles)))
	}

	return nil
}

type splitMediaInterval struct{ Start, End float64 }
type splitVideoPacket struct {
	PTS  string `json:"pts_time"`
	Hash string `json:"data_hash"`
}

// Packet identity is checked in decode order, so repeated/static frames cannot
// accidentally match a different GOP. A missing/reordered/changed packet fails
// verification and the caller falls back to indexing the full source video.
func verifiedSplitMediaIntervals(ctx context.Context, sourcePath, directory string, files []string, totalDuration float64) ([]splitMediaInterval, error) {
	source, err := readSplitVideoPackets(ctx, sourcePath)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 || totalDuration <= 0 || math.IsNaN(totalDuration) || math.IsInf(totalDuration, 0) {
		return nil, fmt.Errorf("invalid split duration or empty split")
	}
	intervals := make([]splitMediaInterval, len(files))
	cursor := 0
	for i, name := range files {
		packets, err := readSplitVideoPackets(ctx, filepath.Join(directory, name))
		if err != nil {
			return nil, err
		}
		if cursor+len(packets) > len(source) {
			return nil, fmt.Errorf("split %d has extra video packets", i)
		}
		for j, packet := range packets {
			if packet.Hash == "" || packet.Hash != source[cursor+j].Hash {
				return nil, fmt.Errorf("split %d changed or reordered source video packets", i)
			}
		}
		start, err := strconv.ParseFloat(source[cursor].PTS, 64)
		if err != nil || start < 0 || start >= totalDuration || math.IsNaN(start) || math.IsInf(start, 0) || i > 0 && start <= intervals[i-1].Start {
			return nil, fmt.Errorf("split %d has invalid source timestamp", i)
		}
		intervals[i].Start = start
		if i > 0 {
			intervals[i-1].End = start
		}
		cursor += len(packets)
	}
	if cursor != len(source) {
		return nil, fmt.Errorf("split omitted source video packets")
	}
	intervals[len(intervals)-1].End = totalDuration
	return intervals, nil
}

func readSplitVideoPackets(ctx context.Context, path string) ([]splitVideoPacket, error) {
	var output []byte
	_, err := runMediaExec(ctx, "probe_split_packets", func(execCtx context.Context) error {
		var runErr error
		output, runErr = exec.CommandContext(execCtx, "ffprobe", "-threads", mediaDecoderThreads(execCtx), "-v", "error", "-select_streams", "v:0", "-show_packets", "-show_data_hash", "sha256", "-show_entries", "packet=pts_time,data_hash", "-of", "json", path).Output()
		return runErr
	})
	if err != nil {
		return nil, fmt.Errorf("probe split video packets: %w", err)
	}
	var document struct {
		Packets []splitVideoPacket `json:"packets"`
	}
	if err := json.Unmarshal(output, &document); err != nil {
		return nil, fmt.Errorf("decode split video packets: %w", err)
	}
	if len(document.Packets) == 0 {
		return nil, fmt.Errorf("split video contains no video packets")
	}
	return document.Packets, nil
}

func splitChunkMediaInterval(cursor, probedDuration, totalDuration float64) (float64, float64) {
	start := cursor
	duration := probedDuration
	if duration <= 0 {
		duration = float64(splitChunkDurationSecs)
	}
	end := start + duration
	if totalDuration > 0 && end > totalDuration {
		end = totalDuration
	}
	if end < start {
		end = start
	}
	return start, end
}

func (w *Worker) lookupAppearanceCues(profileID uint, sessionID string) []string {
	if w == nil || w.DB == nil {
		return nil
	}
	if profileID == 0 && sessionID != "" {
		var sess db.Session
		if err := w.DB.Where("session_id = ?", sessionID).First(&sess).Error; err == nil {
			profileID = sess.ProfileID
		}
	}
	var cues []string
	if profileID != 0 {
		var profile db.Profile
		if err := w.DB.First(&profile, profileID).Error; err == nil {
			if text := extractAppearanceText(profile.Appearance); text != "" {
				cues = append(cues, text)
			}
		}
	}
	if sessionID != "" {
		var hint db.SessionAppearanceHint
		if err := w.DB.Where("session_id = ?", sessionID).First(&hint).Error; err == nil {
			if text := extractAppearanceText(hint.Hints); text != "" {
				cues = append(cues, text)
			}
		}
	}
	return cues
}

// analyzeChunkInline runs chunk analysis on a local file synchronously.
// This mirrors the core logic of HandleChunkAnalysisWithSessionTask but without
// the queue/unmarshal overhead — the file is already local.
func (w *Worker) analyzeChunkInline(ctx context.Context, localPath, gcsURI string, p VideoAnalysisPayload, startSecs, endSecs float64, motionScore *float64) error {
	normalizedHints := normalizeMovementHintsForWOD(p.Movements, p.WODDescription)
	var fitnessLevel string
	if !IsRecoveryWorkoutType(p.WorkoutType) {
		fitnessLevel = w.lookupFitnessLevel(p.ProfileID)
	}
	prompt := promptpkg.BuildChunkAnalysis(promptpkg.ChunkAnalysisInput{
		WorkoutType:               p.WorkoutType,
		FitnessLevel:              fitnessLevel,
		WODDescription:            p.WODDescription,
		MovementHints:             p.Movements,
		Injuries:                  p.Injuries,
		PersonalProfile:           w.lookupProfileString(p.ProfileID),
		AppearanceCues:            w.lookupAppearanceCues(p.ProfileID, p.SessionID),
		HeartRateBPM:              p.HeartRateBPM,
		HasPriorTravelingMovement: w.hasChunkTravelingPolicyContext(p.ProfileID, p.SessionID, normalizedHints, p.WODDescription),
		TrackingContinuityEnabled: w.TrackingContinuityEnabled,
	})

	analysis, geminiFile, usage, err := w.GeminiClient.AnalyzeChunkVideo(ctx, localPath, prompt, gemini.ModelHydrogen4)

	// Clean up Gemini file if uploaded
	if geminiFile != "" {
		defer func() {
			if delErr := w.GeminiClient.DeleteFile(ctx, geminiFile); delErr != nil {
				w.logger.Warn("Failed to delete Gemini file for split chunk", zap.Error(delErr))
			}
		}()
	}

	// Save token usage regardless of analysis outcome
	w.saveTokenUsage(p.SessionID, p.ProfileID, "chunk:analysis", usage)

	if err != nil {
		return fmt.Errorf("gemini analysis failed: %w", err)
	}

	if analysis == "" {
		return fmt.Errorf("gemini returned empty analysis")
	}

	// Extract exercise type and clean output (same as HandleChunkAnalysisWithSessionTask)
	parsed := video_analysis.ParseChunkResponse(analysis, video_analysis.ParseChunkOptions{})

	w.saveChunkResultWithContext(ctx, p, gcsURI, startSecs, endSecs, "COMPLETED", parsed.ExerciseType, parsed.Output, parsed.ObservedSignals, motionScore, "")

	w.logger.Info("Split chunk analysis completed",
		zap.String("session_id", p.SessionID),
		zap.String("detected_exercise", parsed.ExerciseType),
		zap.Float64("start_secs", startSecs),
		zap.Float64("end_secs", endSecs))

	return nil
}

// saveChunkResult persists a ChunkAnalysisResult to the database idempotently.
func (w *Worker) saveChunkResult(p VideoAnalysisPayload, gcsURI string, startSecs, endSecs float64, status, exerciseType, output, observedSignals string, motionScore *float64, skipReason string) {
	w.saveChunkResultWithContext(context.Background(), p, gcsURI, startSecs, endSecs, status, exerciseType, output, observedSignals, motionScore, skipReason)
}

func (w *Worker) saveChunkResultWithContext(ctx context.Context, p VideoAnalysisPayload, gcsURI string, startSecs, endSecs float64, status, exerciseType, output, observedSignals string, motionScore *float64, skipReason string) {
	result := &db.ChunkAnalysisResult{
		SessionID:         p.SessionID,
		FilePath:          gcsURI,
		ExerciseType:      exerciseType,
		Status:            status,
		Output:            output,
		ObservedSignals:   observedSignals,
		HeartRateBPM:      p.HeartRateBPM,
		StartSecs:         &startSecs,
		EndSecs:           &endSecs,
		MediaStartSecs:    &startSecs,
		MediaEndSecs:      &endSecs,
		WorkoutConfidence: p.WorkoutConfidence,
		MotionScore:       motionScore,
		SkipReason:        skipReason,
	}
	result.ProfileID = p.ProfileID
	if err := w.persistChunkAnalysisResult(ctx, result); err != nil && w.logger != nil {
		w.logger.Error("Failed to persist split chunk analysis result",
			zap.String("session_id", p.SessionID),
			zap.String("file_path", gcsURI),
			zap.Error(err))
	}
}

func (w *Worker) loadCompletedSessionChunks(ctx context.Context, sessionID string) []db.ChunkAnalysisResult {
	if w.DB == nil {
		return nil
	}
	var chunks []db.ChunkAnalysisResult
	if err := w.DB.WithContext(ctx).
		Select("id, profile_id, session_id, file_path, status, start_secs, end_secs, media_start_secs, media_end_secs").
		Where("session_id = ? AND status = ?", sessionID, "COMPLETED").
		Find(&chunks).Error; err != nil {
		if w.logger != nil {
			w.logger.Warn("Failed to query existing completed chunks before split",
				zap.String("session_id", sessionID),
				zap.Error(err))
		}
		return nil
	}
	return chunks
}

// chunkAlreadyAnalyzed checks if a COMPLETED chunk record already covers the
// given merged-media interval.
func (w *Worker) chunkAlreadyAnalyzed(sessionID string, startSecs float64) bool {
	endSecs := startSecs + float64(splitChunkDurationSecs)
	return db.IntervalCoveredByChunks(startSecs, endSecs, w.loadCompletedSessionChunks(context.Background(), sessionID))
}

// runFFmpegSplit uses FFmpeg's segment muxer to split a video into chunks
// at keyframe boundaries. Uses -c copy for fast, lossless splitting.
func runFFmpegSplit(ctx context.Context, log *zap.Logger, inputPath, outputPattern string, segmentDuration int) error {
	_, err := runMediaExec(ctx, "segment_split", func(execCtx context.Context) error {
		args := []string{
			"-i", inputPath,
			"-c", "copy",
			"-f", "segment",
			"-segment_time", fmt.Sprintf("%d", segmentDuration),
			"-reset_timestamps", "1",
			"-y",
			outputPattern,
		}
		args = limitMediaCommandThreads(execCtx, args)
		log.Info("Running FFmpeg segment split", zap.Strings("args", args))

		cmd := exec.CommandContext(execCtx, "ffmpeg", args...)
		output, runErr := cmd.CombinedOutput()
		if runErr != nil {
			log.Error("FFmpeg segment split failed",
				zap.Error(runErr),
				zap.String("output", string(output)))
			return fmt.Errorf("ffmpeg segment: %s: %w", string(output), runErr)
		}
		log.Info("FFmpeg segment split completed")
		return nil
	})
	return err
}

// discoverChunkFiles returns sorted chunk filenames from the given directory.
// Only files matching the chunk_*.mp4 pattern are included.
func discoverChunkFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var chunks []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, "chunk_") && strings.HasSuffix(name, ".mp4") {
			chunks = append(chunks, name)
		}
	}

	sort.Strings(chunks)
	return chunks, nil
}
