package worker

import (
	"context"
	"strings"

	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
)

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
	if w.DB == nil {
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
		if tp, ok := video_analysis.ParseStoredTargetPerson(row.TargetCues); ok && tp.ReferenceImage != "" {
			class, detectedMovement := video_analysis.ClassifyChunkActivity(row, WorkoutTypeWOD)
			nonAmbiguous := !tp.Ambiguous &&
				row.TargetConfidence >= video_analysis.TrackingMinConfidence &&
				(tp.Confidence == 0 || tp.Confidence >= video_analysis.TrackingMinConfidence)
			movKey := ""
			if class == video_analysis.ChunkActive && video_analysis.IsConcreteMovement(detectedMovement) {
				movKey = strings.ToLower(activity.CanonicalMovement(detectedMovement))
				if movKey == "" {
					movKey = strings.ToLower(strings.TrimSpace(detectedMovement))
				}
			}
			refs = append(refs, trackingReferenceRef{
				Start:        *row.MediaStartSecs,
				End:          *row.MediaEndSecs,
				Object:       tp.ReferenceImage,
				Active:       class == video_analysis.ChunkActive,
				NonAmbiguous: nonAmbiguous,
				FrameRegion:  strings.ToLower(video_analysis.SanitizeTrackingLabel(tp.FrameRegion)),
				Station:      strings.ToLower(video_analysis.SanitizeTrackingLabel(tp.Station)),
				MovementKey:  movKey,
			})
		}
	}
	return refs
}

const pass2TrackingPrompt = `

## Target Person Tracking Reference (Reference Only, Not Proof)
- Attached trailing reference image(s) mark the target person with a green box and TARGET label (nearby interval and session anchor stills).
- Observe ONLY this person; if absent in current interval, mark unknown or unassessed rather than substituting another athlete.
- Reference images are still frames for target identity only—never evidence of current exercise/rest state, form, ROM, or tempo.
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
		if img := video_analysis.DownloadTrackingReference(ctx, w.StorageClient, w.BucketName, obj); img != nil {
			images = append(images, img)
		}
	}
	if len(images) == 0 {
		return "", nil
	}
	return pass2TrackingPrompt, images
}
