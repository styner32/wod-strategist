package worker

import (
	"math"
	"sort"
	"strings"

	"github.com/wod-strategist/api/internal/activity"
	"github.com/wod-strategist/api/internal/db"
	"github.com/wod-strategist/api/internal/modules/video_analysis"
)

// Pass 1 reads the chunk timeline as one continuous sequence of the same
// person instead of judging each 10-second chunk in isolation. Movement
// assessment stays independent; only which media Pass 2 observes, and how it is
// grouped, follows the person's continuous activity.

const (
	// timelineTouchToleranceSecs treats adjacent verified media intervals as continuous.
	timelineTouchToleranceSecs = 0.05
	// labelChangeMinCompleteCycles is the evidence a single chunk needs to keep
	// a movement label different from identical neighbours.
	labelChangeMinCompleteCycles = 2
)

type timelineChunk struct {
	Start, End               float64 // verified merged-media seconds
	CaptureStart, CaptureEnd *float64
	Class                    video_analysis.ChunkActivityClass
	Movement                 string // label hint for Pass 2; "Unknown" when unclear
	Candidates               []string
	completeCycles           map[string]int
	hasUnknownMovement       bool // retained even when smoothing replaces the label
	UserFixed                bool // a saved correction decided the class; never smoothed
	BridgedRest              bool // originally non-active, bridged between active neighbours
	Description              string
}

func newTimelineChunk(chunk db.ChunkAnalysisResult, workoutType string) timelineChunk {
	class, movement := video_analysis.ClassifyChunkActivity(chunk, workoutType)
	evidence := video_analysis.ReadChunkMovementEvidence(chunk)
	desc := chunk.Output
	if len(desc) > 200 {
		desc = desc[:200] + "..."
	}
	tc := timelineChunk{
		Start: *chunk.MediaStartSecs, End: *chunk.MediaEndSecs,
		CaptureStart: chunk.StartSecs, CaptureEnd: chunk.EndSecs,
		Class: class, Movement: movement, completeCycles: evidence.CompleteCycles,
		Description: desc,
	}
	if class == video_analysis.ChunkActive && movement != "" {
		tc.Candidates = []string{movement}
	}
	return tc
}

// timelineContinuous reports touching media intervals without a recording pause.
func timelineContinuous(a, b timelineChunk) bool {
	if math.Abs(b.Start-a.End) > timelineTouchToleranceSecs {
		return false
	}
	if a.CaptureEnd != nil && b.CaptureStart != nil {
		return (*b.CaptureStart-*a.CaptureEnd)-(b.Start-a.End) <= 0.01
	}
	return true
}

func sameMovementLabel(a, b string) bool {
	ca, cb := activity.CanonicalMovement(a), activity.CanonicalMovement(b)
	if ca == "" {
		ca = strings.TrimSpace(a)
	}
	if cb == "" {
		cb = strings.TrimSpace(b)
	}
	return strings.EqualFold(ca, cb)
}

func addCandidate(list []string, m string) []string {
	if !video_analysis.IsConcreteMovement(m) {
		return list
	}
	for _, existing := range list {
		if sameMovementLabel(existing, m) {
			return list
		}
	}
	return append(list, m)
}

// bridgeChunks bridges two consecutive non-active chunks between two continuous active chunks
func bridgeChunks(out []timelineChunk, prev, next timelineChunk, from, to int) {
	movement := "Unknown"
	if video_analysis.IsConcreteMovement(prev.Movement) && sameMovementLabel(prev.Movement, next.Movement) {
		movement = prev.Movement
	}
	candidates := addCandidate(addCandidate(nil, prev.Movement), next.Movement)
	for k := from; k <= to; k++ {
		out[k].Class = video_analysis.ChunkActive
		out[k].Movement = movement
		out[k].BridgedRest = true
		out[k].Candidates = append([]string(nil), candidates...)
	}
}

// smoothChunkSequence applies hysteresis: activity and movement change only
// when the new state lasts two chunks. A single non-active chunk between two
// continuous active chunks, or two consecutive explicit rest chunks between
// identical concrete movements, are bridged; two consecutive rest chunks between
// different movements, three or more consecutive rest chunks (30s+), and two or
// more unclassified chunks remain split. A single deviating label between
// identical neighbours is treated as the neighbours' movement unless it shows
// its own complete cycles. Saved user corrections are never overridden.
func smoothChunkSequence(chunks []timelineChunk) []timelineChunk {
	out := append([]timelineChunk(nil), chunks...)
	for i, c := range chunks {
		if c.Class == video_analysis.ChunkActive && !video_analysis.IsConcreteMovement(c.Movement) {
			out[i].hasUnknownMovement = true
		}
	}
	for i := 1; i+1 < len(chunks); i++ {
		prev, cur, next := chunks[i-1], chunks[i], chunks[i+1]
		if prev.Class != video_analysis.ChunkActive || cur.UserFixed || !timelineContinuous(prev, cur) {
			continue
		}

		// [Active, Rest/Unclassified, Active] -> [Active, Active (bridged), Active]
		if cur.Class != video_analysis.ChunkActive && next.Class == video_analysis.ChunkActive && timelineContinuous(cur, next) {
			bridgeChunks(out, prev, next, i, i)
			continue
		}

		// [Active(X), ExplicitRest, ExplicitRest, Active(X)] -> [Active(X), Active (bridged), Active (bridged), Active(X)]
		if i+2 < len(chunks) &&
			!next.UserFixed &&
			cur.Class == video_analysis.ChunkExplicitRest &&
			next.Class == video_analysis.ChunkExplicitRest &&
			chunks[i+2].Class == video_analysis.ChunkActive &&
			video_analysis.IsConcreteMovement(prev.Movement) &&
			sameMovementLabel(prev.Movement, chunks[i+2].Movement) &&
			timelineContinuous(cur, next) && timelineContinuous(next, chunks[i+2]) {
			bridgeChunks(out, prev, chunks[i+2], i, i+1)
			i++ // skip next chunk since i+1 is already bridged
			continue
		}

		// [Active(X), Active(Y, <2 reps), Active(X)] -> [Active(X), Active(X), Active(X)]
		if cur.Class == video_analysis.ChunkActive && next.Class == video_analysis.ChunkActive &&
			timelineContinuous(cur, next) &&
			video_analysis.IsConcreteMovement(prev.Movement) &&
			sameMovementLabel(prev.Movement, next.Movement) &&
			!sameMovementLabel(cur.Movement, prev.Movement) {
			own := 0
			if video_analysis.IsConcreteMovement(cur.Movement) {
				name := activity.CanonicalMovement(cur.Movement)
				if name == "" {
					name = strings.TrimSpace(cur.Movement)
				}
				own = cur.completeCycles[name]
			}
			if own < labelChangeMinCompleteCycles {
				out[i].Candidates = addCandidate(addCandidate(nil, prev.Movement), cur.Movement)
				out[i].Movement = prev.Movement
			}
		}
	}
	return out
}

func prepareSmoothedTimelineChunks(chunks []timelineChunk) []timelineChunk {
	if len(chunks) == 0 {
		return nil
	}
	ordered := append([]timelineChunk(nil), chunks...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Start < ordered[j].Start })
	// Rows of one retained object share an interval; keep the first.
	deduped := make([]timelineChunk, 0, len(ordered))
	for _, c := range ordered {
		if n := len(deduped); n > 0 && math.Abs(deduped[n-1].Start-c.Start) < 0.01 && math.Abs(deduped[n-1].End-c.End) < 0.01 {
			continue
		}
		deduped = append(deduped, c)
	}
	return smoothChunkSequence(deduped)
}

// buildContinuousSegments groups continuous active chunks into bouts that are
// never cut at 10-second chunk edges or by movement-label changes, and returns
// explicitly non-exercise chunks as skipped media. Unclassified chunks that are
// not bridged are neither (they remain not_analyzed).
func buildContinuousSegments(chunks []timelineChunk) ([]Segment, []Segment) {
	smoothed := prepareSmoothedTimelineChunks(chunks)

	var segments, skipped []Segment
	for i := 0; i < len(smoothed); {
		c := smoothed[i]
		if c.Class != video_analysis.ChunkActive {
			if c.Class == video_analysis.ChunkExplicitRest {
				skipped = append(skipped, Segment{Start: formatSegmentTimestamp(c.Start), End: formatSegmentTimestamp(c.End), Type: "Rest"})
			}
			i++
			continue
		}
		j := i
		for j+1 < len(smoothed) && smoothed[j+1].Class == video_analysis.ChunkActive && timelineContinuous(smoothed[j], smoothed[j+1]) {
			j++
		}
		segments = append(segments, boutSegment(smoothed, i, j))
		i = j + 1
	}
	return segments, mergeSegmentsByMovement(skipped)
}

func boutSegment(chunks []timelineChunk, first, last int) Segment {
	// No padding into adjacent rest: skipped media must stay skipped so
	// coverage stays complete and no claimed repetition overlaps a skipped gap.
	start, end := chunks[first].Start, chunks[last].End

	counts := map[string]int{}
	order := []string{}
	var candidates []string
	var descriptions []string
	hasUnknownMovement := false
	for _, c := range chunks[first : last+1] {
		hasUnknownMovement = hasUnknownMovement || c.hasUnknownMovement
		if video_analysis.IsConcreteMovement(c.Movement) {
			key := strings.ToLower(activity.CanonicalMovement(c.Movement))
			if key == "" {
				key = strings.ToLower(strings.TrimSpace(c.Movement))
			}
			if counts[key] == 0 {
				order = append(order, c.Movement)
			}
			counts[key]++
		}
		for _, m := range c.Candidates {
			candidates = addCandidate(candidates, m)
		}
		if c.Description != "" {
			descriptions = append(descriptions, c.Description)
		}
	}
	movement, best := "Unknown", 0
	for _, m := range order {
		key := strings.ToLower(activity.CanonicalMovement(m))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(m))
		}
		if counts[key] > best {
			movement, best = m, counts[key]
		}
	}
	desc := strings.Join(descriptions, " | ")
	if len(candidates) > 1 {
		desc = "청크 후보 종목: " + strings.Join(candidates, ", ") + " | " + desc
	}
	return Segment{
		Start: formatSegmentTimestamp(start), End: formatSegmentTimestamp(end),
		Type: movement, Description: desc, hasUnknownMovement: hasUnknownMovement,
	}
}
