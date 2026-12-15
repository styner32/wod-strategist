package worker

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wod-strategist/api/internal/db"
	"go.uber.org/zap"
)

const geminiFileCacheTTL = 47 * time.Hour

type reusableGeminiFile struct {
	URI       string
	Name      string
	MIMEType  string
	Expires   *time.Time
	Duration  time.Duration
	LocalPath string
	// releaseLocal returns LocalPath's share of the retained-media budget.
	releaseLocal func()
}

// removeLocal deletes the retained local copy and returns its budget.
func (f reusableGeminiFile) removeLocal() {
	if f.LocalPath != "" {
		_ = os.Remove(f.LocalPath)
	}
	if f.releaseLocal != nil {
		f.releaseLocal()
	}
}

// Reanalysis keeps a local copy in the worker's memory-backed temp dir for the
// whole task so frame grids can read it. Copies that do not fit this budget,
// shared by concurrent runs, are deleted after upload or probe; those runs use
// VideoMetadata analysis.
const maxRetainedReanalysisMediaBytes int64 = 1 << 30

var retainedReanalysisMediaBytes atomic.Int64

// retainReanalysisMedia reserves size bytes of the budget and returns the
// release func, or nil when the copy does not fit.
func retainReanalysisMedia(size int64) func() {
	if size <= 0 {
		return nil
	}
	for {
		current := retainedReanalysisMediaBytes.Load()
		if current+size > maxRetainedReanalysisMediaBytes {
			return nil
		}
		if retainedReanalysisMediaBytes.CompareAndSwap(current, current+size) {
			var once sync.Once
			return func() { once.Do(func() { retainedReanalysisMediaBytes.Add(-size) }) }
		}
	}
}

// keepLocalForFrameGrids keeps file.LocalPath only while it fits the
// retained-media budget.
func keepLocalForFrameGrids(file reusableGeminiFile) reusableGeminiFile {
	if file.LocalPath == "" {
		return file
	}
	if info, err := os.Stat(file.LocalPath); err == nil {
		if release := retainReanalysisMedia(info.Size()); release != nil {
			file.releaseLocal = release
			return file
		}
	}
	_ = os.Remove(file.LocalPath)
	file.LocalPath = ""
	return file
}

func debugMediaIntervalValid(start, end *float64) bool {
	return start != nil && end != nil && *start >= 0 && *end > *start
}

func fileVideoDuration(file reusableGeminiFile) time.Duration {
	return file.Duration
}

func (w *Worker) geminiFileStillExists(ctx context.Context, name string) bool {
	exists, err := w.GeminiClient.FileExists(ctx, name)
	if err != nil {
		w.logger.Warn("failed to validate reusable Gemini file", zap.String("file_name", name), zap.Error(err))
		return false
	}
	return exists
}

func (w *Worker) reusableGeminiFileIfValid(
	ctx context.Context,
	uri, name, mimeType string,
	expires *time.Time,
	cutoff time.Time,
) (reusableGeminiFile, bool) {
	if uri == "" || name == "" || expires == nil || !expires.After(cutoff) || !w.geminiFileStillExists(ctx, name) {
		return reusableGeminiFile{}, false
	}
	return reusableGeminiFile{
		URI:      uri,
		Name:     name,
		MIMEType: mimeType,
		Expires:  expires,
	}, true
}

func (w *Worker) findReusableDebugGeminiFile(
	ctx context.Context,
	sessionID string,
	profileID uint,
	sourceURI string,
	excludeChunkRunID uint,
	excludeSessionRunID uint,
	preferSessionFirst bool,
	cutoff time.Time,
) reusableGeminiFile {
	const cacheWhere = "session_id = ? AND profile_id = ? AND source_gcs_uri = ? AND gemini_file_uri <> '' AND gemini_file_name <> '' AND gemini_file_expires_at > ?"

	findChunk := func() (reusableGeminiFile, bool) {
		var row db.ChunkReanalysisRun
		q := w.DB.WithContext(ctx).Where(cacheWhere, sessionID, profileID, sourceURI, cutoff)
		if excludeChunkRunID > 0 {
			q = q.Where("id <> ?", excludeChunkRunID)
		}
		if err := q.Order("created_at DESC").First(&row).Error; err == nil && w.geminiFileStillExists(ctx, row.GeminiFileName) {
			return reusableGeminiFile{
				URI:      row.GeminiFileURI,
				Name:     row.GeminiFileName,
				MIMEType: row.GeminiMIMEType,
				Expires:  row.GeminiFileExpiresAt,
			}, true
		}
		return reusableGeminiFile{}, false
	}

	findSession := func() (reusableGeminiFile, bool) {
		var row db.SessionReanalysisRun
		q := w.DB.WithContext(ctx).Where(cacheWhere, sessionID, profileID, sourceURI, cutoff)
		if excludeSessionRunID > 0 {
			q = q.Where("id <> ?", excludeSessionRunID)
		}
		if err := q.Order("created_at DESC").First(&row).Error; err == nil && w.geminiFileStillExists(ctx, row.GeminiFileName) {
			return reusableGeminiFile{
				URI:      row.GeminiFileURI,
				Name:     row.GeminiFileName,
				MIMEType: row.GeminiMIMEType,
				Expires:  row.GeminiFileExpiresAt,
			}, true
		}
		return reusableGeminiFile{}, false
	}

	if preferSessionFirst {
		if file, ok := findSession(); ok {
			return file
		}
		if file, ok := findChunk(); ok {
			return file
		}
		return reusableGeminiFile{}
	}
	if file, ok := findChunk(); ok {
		return file
	}
	if file, ok := findSession(); ok {
		return file
	}
	return reusableGeminiFile{}
}

func (w *Worker) uploadDebugGeminiSource(
	ctx context.Context,
	tempPrefix string,
	sourceLabel string,
	sourceURI string,
	probeDurationOnMissing bool,
) (reusableGeminiFile, int64, error) {
	localPath, err := createTempFile(tempPrefix, ".mp4")
	if err != nil {
		return reusableGeminiFile{}, 0, err
	}
	if err := w.StorageClient.DownloadFile(ctx, sourceURI, localPath); err != nil {
		_ = os.Remove(localPath)
		return reusableGeminiFile{}, 0, fmt.Errorf("download %s: %w", sourceLabel, err)
	}
	var uploadBytes int64
	if info, err := os.Stat(localPath); err == nil {
		uploadBytes = info.Size()
	}

	upload, err := w.GeminiClient.UploadVideo(ctx, localPath)
	if err != nil {
		_ = os.Remove(localPath)
		if upload != nil && upload.FileName != "" {
			if deleteErr := w.GeminiClient.DeleteFile(context.Background(), upload.FileName); deleteErr != nil {
				w.logger.Warn("failed to clean up incomplete debug upload", zap.String("source", sourceLabel), zap.Error(deleteErr))
			}
		}
		return reusableGeminiFile{}, uploadBytes, fmt.Errorf("upload %s: %w", sourceLabel, err)
	}
	if probeDurationOnMissing && upload.VideoDuration <= 0 {
		if seconds := w.MediaRunner.ProbeVideoDuration(ctx, localPath); seconds > 0 {
			upload.VideoDuration = secondsDuration(seconds)
		}
	}
	expires := time.Now().UTC().Add(geminiFileCacheTTL)
	return reusableGeminiFile{
		URI:       upload.FileURI,
		Name:      upload.FileName,
		MIMEType:  upload.MIMEType,
		Expires:   &expires,
		Duration:  upload.VideoDuration,
		LocalPath: localPath,
	}, uploadBytes, nil
}
