package worker

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/wod-strategist/api/internal/modules/video_analysis"
	"github.com/wod-strategist/api/internal/wodeval"
)

// scoreBlockRegex matches ```score ... ``` fenced blocks in model output.
var scoreBlockRegex = regexp.MustCompile("(?is)```score\\s*(\\{.*?\\})\\s*```")

// SessionScore is the parsed structure of the score JSON block.
type SessionScore struct {
	Overall     int                       `json:"overall"`
	Form        int                       `json:"form"`
	Intensity   int                       `json:"intensity"`
	Consistency int                       `json:"consistency"`
	Movements   map[string]map[string]int `json:"movements"`
	Summary     string                    `json:"summary"`
}

// ParseSessionScore extracts the ```score {...} ``` JSON block from model output.
// Returns "{}" if no block is found or the JSON is malformed.
func ParseSessionScore(output string) string {
	match := scoreBlockRegex.FindStringSubmatch(output)
	if len(match) < 2 {
		return "{}"
	}
	raw := strings.TrimSpace(match[1])
	if score, ok := wodeval.Decode(raw); ok {
		encoded, _ := json.Marshal(score)
		return string(encoded)
	}
	// Validate it's parseable JSON with the expected structure
	var score SessionScore
	if err := json.Unmarshal([]byte(raw), &score); err != nil {
		return "{}"
	}
	for movement := range score.Movements {
		if video_analysis.IsNonExerciseMovement(movement) {
			delete(score.Movements, movement)
		}
	}
	// Re-marshal to ensure compact, consistent output
	out, err := json.Marshal(score)
	if err != nil {
		return "{}"
	}
	return string(out)
}
