# Historical Analysis: WOD Descriptor + Session Scoring

## Session scoring

- `prompt.BuildWODContext` in `internal/modules/prompt/chunk.go` treats the
  supplied WOD description and movement candidates as planning context.
  Only directly observed movements count as evidence.
- `buildSegmentAnalysisPrompt` observes each segment independently. Keep
  score requests and historical comparisons out of segment and chunk prompts.
- After collecting observations, both two-pass analysis and session
  re-analysis build workout progress and call `synthesizeWODWithProgress`
  or `assessWorkoutProgress`. The worker appends a fenced score block to
  the output. Production writes `analysis_results.session_score`.
  Re-analysis stores the score on its own run until the owner applies it.
- For completed rows with a blank or `{}` score, `populateSessionFatigueWithSchema`
  falls back to `worker.ParseSessionScore` in `internal/worker/history.go`.
  The parser handles versioned scores and legacy blocks. Missing or invalid
  blocks return `{}`.

## Legacy `session_score` example

```json
{
  "overall": 73,
  "form": 68,
  "intensity": 82,
  "consistency": 72,
  "movements": {
    "Snatch": {"form": 65, "intensity": 80}
  },
  "summary": "스내치 풀 익스텐션이 개선되었으나 팔꿈치 조기 굽힘이 관찰됩니다."
}
```

## Migrations

| # | Column | Type | Default |
|---|---|---|---|
| 000028 | `wod_description` | TEXT NOT NULL | `''` |
| 000029 | `session_score` | TEXT NOT NULL | `'{}'` |

Run after adding migrations:
```bash
make migrate-test-up
```

---

## Whiteboard Image Parsing (`POST /parse-workout-image`)

### Flow
```
Mobile captures whiteboard photo
  → POST /api/v1/parse-workout-image (multipart: image)
  → Server: DetectImageMIME → NormalizeImage (max 1024px, JPEG q85)
  → Gemini 4 Hydrogen (gemini-4-hydrogen) with inline InlineData part
  → Parse ```workout { ... } ``` block
  → Response: { wod_description, movements[], raw_text }
```

### Key Design Decisions
- **Inline, not file upload**: Images are small (<10MB). Uses `genai.Blob{InlineData}` — no upload/poll/delete cycle needed.
- **Flash model**: Image OCR doesn't need Pro. Uses the `flashModel` const already in `client.go`.
- **Server-side resize**: `NormalizeImage()` in `gemini/image.go` resizes to max 1024px longest side, re-encodes as JPEG quality 85. Reduces token cost and latency.
- **Bilingual prompt**: Korean + English support since gym whiteboards may use either language.
- **Typo correction**: Prompt includes a comprehensive abbreviation/typo table (DL→Deadlift, PU→Pull-up, etc.)
- **No persistence**: Image is NOT stored; sent to Gemini and discarded.

### Files
| File | Purpose |
|---|---|
| `gemini/image.go` | `NormalizeImage()`, `DetectImageMIME()`, `resizeToFit()` |
| `gemini/client.go` | `ParseImage()` method |
| `controllers/handlers.go` | `ParseWorkoutImage` handler, `parseWorkoutBlock()`, `wodParsePrompt` |
| `controllers/dto.go` | `ParseWorkoutImageResponse` |
| `controllers/controller.go` | `ImageParser` interface |
| `config/config.go` | `GeminiAPIKey` on `Server` config |
| `cmd/server/main.go` | Gemini client initialization for API server |
| `server/router.go` | Route registration |

### Response → Session Setup Mapping
- `response.wod_description` → `CompleteUploadRequest.wod_description`
- `response.movements` → pre-select in movement picker UI
- `response.raw_text` → display for user review (optional)
