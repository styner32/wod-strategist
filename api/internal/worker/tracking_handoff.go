package worker

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"go.uber.org/zap"
)

const trackingMinConfidence = 0.7

func sanitizeTrackingLabel(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "`", ""))
	if r := []rune(s); len(r) > 40 {
		s = string(r[:40])
	}
	return s
}

func parseStoredTargetPerson(raw string) (video_analysis.TargetPersonOutput, bool) {
	var tp video_analysis.TargetPersonOutput
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &tp) != nil {
		return tp, false
	}
	return tp, true
}

func (w *Worker) downloadTrackingReference(ctx context.Context, object string) []byte {
	if object == "" || w.StorageClient == nil || w.BucketName == "" {
		return nil
	}
	local, err := createTempFile("tracking-ref", ".jpg")
	if err != nil {
		return nil
	}
	defer os.Remove(local)
	if err := w.StorageClient.DownloadFile(ctx, "gs://"+w.BucketName+"/"+object, local); err != nil {
		w.logger.Warn("tracking reference unavailable; continuing without it", zap.String("object", object), zap.Error(err))
		return nil
	}
	raw, err := os.ReadFile(local)
	if err != nil || len(raw) == 0 {
		return nil
	}
	return raw
}

type trackingReferenceRef struct {
	Start, End   float64 // verified merged-media seconds of the source chunk
	Object       string
	Active       bool
	NonAmbiguous bool
	FrameRegion  string
	Station      string
	MovementKey  string
}

// loadTrackingReferences lists chunk reference images on the merged-media
// timeline. Chunks without verified media offsets are never used.
func (w *Worker) loadTrackingReferences(ctx context.Context, sessionID string, profileID uint) []trackingReferenceRef {
	if !w.TrackingContinuityEnabled || w.DB == nil {
		return nil
	}
	var rows []db.ChunkAnalysisResult
	if err := w.DB.WithContext(ctx).Where("session_id = ? AND profile_id = ? AND status = ?", sessionID, profileID, "COMPLETED").
		Order("media_start_secs ASC NULLS LAST, id ASC").Find(&rows).Error; err != nil {
		return nil
	}
	refs := []trackingReferenceRef{}
	for _, row := range rows {
		if !debugMediaIntervalValid(row.MediaStartSecs, row.MediaEndSecs) {
			continue
		}
		if tp, ok := parseStoredTargetPerson(row.TargetCues); ok && tp.ReferenceImage != "" {
			class, detectedMovement := classifyChunkActivity(row, WorkoutTypeWOD)
			nonAmbiguous := !tp.Ambiguous &&
				row.TargetConfidence >= trackingMinConfidence &&
				(tp.Confidence == 0 || tp.Confidence >= trackingMinConfidence)
			movKey := ""
			if class == chunkActive && isConcreteMovement(detectedMovement) {
				movKey = strings.ToLower(activity.CanonicalMovement(detectedMovement))
				if movKey == "" {
					movKey = strings.ToLower(strings.TrimSpace(detectedMovement))
				}
			}
			refs = append(refs, trackingReferenceRef{
				Start:        *row.MediaStartSecs,
				End:          *row.MediaEndSecs,
				Object:       tp.ReferenceImage,
				Active:       class == chunkActive,
				NonAmbiguous: nonAmbiguous,
				FrameRegion:  strings.ToLower(sanitizeTrackingLabel(tp.FrameRegion)),
				Station:      strings.ToLower(sanitizeTrackingLabel(tp.Station)),
				MovementKey:  movKey,
			})
		}
	}
	return refs
}

const pass2TrackingPrompt = `

## 대상 인물 추적 기준 (추적용 참고, 확정 아님)
- 영상 뒤에 첨부된 기준 이미지에는 대상 인물이 초록 박스와 TARGET 라벨로 표시되어 있습니다(이 구간 부근과 세션 기준 정지 프레임).
- 이 사람만 관찰하세요. 현재 영상에서 보이지 않으면 다른 사람으로 바꾸지 말고 unknown 또는 unassessed로 기록하세요.
- 기준 이미지는 대상 식별용 정지 스냅샷이며 현재 구간의 운동·휴식 판정이나 자세·가동범위·템포 평가의 근거가 아닙니다.
`

const maxPass2TransitionTrackingRefs = 2

func trackingRefDiffersFromChosen(cand, prev trackingReferenceRef) bool {
	if cand.Station != "" && cand.Station != prev.Station {
		return true
	}
	if cand.FrameRegion != "" && cand.FrameRegion != prev.FrameRegion {
		return true
	}
	if cand.MovementKey != "" && prev.MovementKey != "" && cand.MovementKey != prev.MovementKey {
		return true
	}
	return false
}

func selectPass2TrackingObjects(refs []trackingReferenceRef, start, end float64) []string {
	if len(refs) == 0 {
		return nil
	}
	nearActiveIdx, nearFallbackIdx := -1, -1
	anchorActive := ""
	for i, ref := range refs {
		if ref.Active && anchorActive == "" {
			anchorActive = ref.Object
		}
		if ref.End > start && ref.Start < end {
			if nearFallbackIdx < 0 {
				nearFallbackIdx = i
			}
			if ref.Active && nearActiveIdx < 0 {
				nearActiveIdx = i
			}
		}
	}
	nearIdx := nearActiveIdx
	if nearIdx < 0 {
		nearIdx = nearFallbackIdx
	}
	near := ""
	if nearIdx >= 0 {
		near = refs[nearIdx].Object
	}
	anchor := anchorActive
	if anchor == "" {
		anchor = refs[0].Object
	}

	seenObj := map[string]bool{}
	var objects []string
	addObj := func(obj string) {
		if obj == "" || seenObj[obj] {
			return
		}
		seenObj[obj] = true
		objects = append(objects, obj)
	}
	addObj(near)

	if nearIdx >= 0 {
		chosenSegRefs := []trackingReferenceRef{refs[nearIdx]}
		transitionsAdded := 0
		for i := nearIdx + 1; i < len(refs) && transitionsAdded < maxPass2TransitionTrackingRefs; i++ {
			cand := refs[i]
			if !(cand.End > start && cand.Start < end) || !cand.Active || !cand.NonAmbiguous || cand.Object == "" || seenObj[cand.Object] {
				continue
			}
			distinctFromAll := true
			for _, prev := range chosenSegRefs {
				if !trackingRefDiffersFromChosen(cand, prev) {
					distinctFromAll = false
					break
				}
			}
			if !distinctFromAll {
				continue
			}
			chosenSegRefs = append(chosenSegRefs, cand)
			addObj(cand.Object)
			transitionsAdded++
		}
	}

	addObj(anchor)
	return objects
}

// pass2TrackingInputs returns the reference nearest the window start, up to 2
// mid-segment station/region/movement transition references, plus the session
// anchor (preferring active-exercise references over rest chunks), and the
// prompt that explains them.
func (w *Worker) pass2TrackingInputs(ctx context.Context, refs []trackingReferenceRef, start, end float64) (string, [][]byte) {
	objects := selectPass2TrackingObjects(refs, start, end)
	if len(objects) == 0 {
		return "", nil
	}
	var images [][]byte
	for _, obj := range objects {
		if img := w.downloadTrackingReference(ctx, obj); img != nil {
			images = append(images, img)
		}
	}
	if len(images) == 0 {
		return "", nil
	}
	return pass2TrackingPrompt, images
}
