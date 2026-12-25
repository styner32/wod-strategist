# Video Analysis Memory

For the local SDK v1.71 Static/Agentic experiment, see
[`video-mode-comparison.md`](video-mode-comparison.md). Production processing
modes and the 5 FPS segment-analysis path are unchanged.

## Active remediation plan

The source-level review and ordered implementation plan live in
[`docs/video-analysis-improvement/`](../video-analysis-improvement/README.md).
Read that plan before changing chunk finalization, timestamps, task state,
model routing, prompts, or video-analysis cost behavior.

Known correctness caveats that remain after the 2026-07-15 media/feedback work:

- Mobile `start_secs`/`end_secs` are capture wall-clock offsets. They include
  camera downtime and are not reliable offsets in concatenated `merged.mp4`.
- The stop callback currently skips upload of the final partial chunk, and
  merge has no authoritative expected chunk count.
- Chunk/full result writes are not fully idempotent and partial deep-analysis
  coverage can currently be reported as COMPLETED.

Resolved invariants:

- The production Asynq mux registers `chunk:analysis-with-session` to
  `HandleChunkAnalysisWithSessionTask` for Redis-owned sources. The HTTP worker claims Cloud-owned recording v1 receipts through `handleCloudChunkAnalysis`.
- Server-split offsets are cumulative actual chunk durations, so keyframe cuts
  cannot create `index * 10` overlaps or gaps.
- For indexed recordings, use the probed input duration when upload metadata
  reports its whole-second ceiling. A synthetic trailing gap under one second
  extends the final interval and invalidates the capture mapping.

Do not build new timestamp consumers on current `start_secs`/`end_secs`. The
current implementation keeps capture offsets and separately probed cumulative
media offsets; remaining manifest/coverage work must preserve this separation for merged-video analysis, subtitles, highlights, and playback.

## Architecture

### Original chunk failure recovery (2026-09-11)

- Both original chunk handlers and server-split chunk writers (`saveChunkResult`)
  persist terminal results through `persistChunkAnalysisResult`. A PostgreSQL
  transaction advisory lock keyed by `(profile_id, session_id, file_path)`
  serializes insert/update, including an absent row. A late success updates a
  failure while retaining its ID (and verified media offsets for original mobile
  chunks); terminal failure cannot overwrite success. No schema change is
  required. Existing duplicate rows remain for feedback references, while merge
  includes each GCS URI once and read/subtitle/Pass-1 paths filter redundant
  `split_chunk_*` rows via `db.FilterRedundantSplitChunks`.
- `NewMergeChunksTask` truncates `merge_requested_at` to whole minutes and uses
  `asynq.Timeout(mergeChunksTaskTimeout)` (`1h`) with
  `asynq.Unique(15 * time.Minute)`; `NewVideoAnalysisTask` uses
  `asynq.Timeout(videoAnalysisTaskTimeout)` and
  `asynq.Unique(videoAnalysisTaskTimeout)` (`1h`); `enqueueHardSub` uses
  `asynq.Unique(15 * time.Minute)`. HTTP/worker enqueue callers treat
  `asynq.ErrDuplicateTask` as an idempotent `202 Accepted` / no-op.
- Final status write failures return a retryable error, including after the
  analysis retry budget is exhausted. `SkipRetry` follows a successful failure
  write, not a failed DB write.
- **Hard analysis duration guardrail (`maxAnalysisVideoDuration = 90 * time.Minute` / `5400s`, `api/internal/worker/video_analysis.go`)**:
  - `HandleMergeChunksTask` still merges chunks, persists `media_start_secs`/`media_end_secs`, and uploads `videos/{profileId}/{sessionId}/merged.mp4` for playback, then when merged duration exceeds `90m` skips `runFFmpegAnalysisEncode` (`analysis.mp4`), marks opted-in `activity_summary` `ReviewState = "partial"` via `skipOverlongActivityReview` without enqueueing `activity:review`, skips `NewVideoAnalysisTask`, and writes a terminal `FAILED` `AnalysisResult` (`AvailableVideos: {"merged"}`, `Output: videoTooLongUserMessage`).
  - `HandleVideoAnalysisTask` (`handleVideoAnalysisTwoPass` and `handleVideoAnalysisLegacy`) ensures `merged.mp4` playback availability first, then rejects `probeVideoDuration > 5400s` before FFmpeg re-encode or Gemini upload (plus a post-`UploadVideo` fallback check on `upload.VideoDuration > 90m` that deletes the uploaded Gemini file before Pass 1/2), returning `asynq.SkipRetry` only after `persistVideoAnalysisFailed` succeeds.
  - `HandleActivityReviewTask` enforces `duration > 5400s` as defense-in-depth (e.g., late chunks), marking unreviewed batches failed and persisting `ReviewState = "partial"` without Gemini calls or retries.
- The production worker wires a real `QueueInspector` to Redis DB 5. Missing
  Redis-owned chunk results trigger inspection of the default queue's archived, pending,
  scheduled, retry, and active tasks. Live matching tasks keep merge waiting,
  regardless of merge retry count. Archived task payloads restore capture times.
- `merge_requested_at` is set when creating a merge task. A Redis-owned chunk absent from
  both DB terminal results and the queue is eligible for orphan recovery after
  35 minutes from that time. Old payloads fall back to GCS object `Created`.
  Queue/storage inspection failures remain retryable; they do not prove failure.
- Merge orders by capture timestamps when all are present. Missing timestamps
  allow only unambiguous numeric `chunk_<number>.mp4/.mov` ordering. Untimed native
  UUID filenames cause a persisted session failure instead of a guessed video
  order. This remains a legacy fallback, not an authoritative upload manifest.

Merged-video analysis uses a two-pass design to reduce timestamp hallucination.

Pipeline:
- chunk recording
- per-chunk analysis
- chunk merge
- merged-video deep analysis

## Pass 1: segment indexing
Preferred source of truth is verified `media_start_secs` and
`media_end_secs` on `chunk_analysis_results`. Capture-clock values are never
used as merged-video offsets. Rows without verified media offsets are skipped,
which causes model-based indexing to remain the safe fallback.

Barbell/dumbbell set detection uses grip and visible set continuity, not floor
contact: a pause between reps with the equipment gripped on the floor is still
exercise. Equipment setup/cleanup is distinct; occluded hands do not prove
release or rest. A pause alone adds no repetition event. Keep
`ChunkAnalysisPrompt`, `MovementEvidenceRulesPrompt`, `movementObservationPrompt`,
and the fallback indexing prompt in `buildIndexPrompt` aligned on this rule.

For standard WODs, Pass 1 reads chunks as one continuous sequence of the same
person (`chunk_continuity.go`, shared by `buildChunkSegments` and
`buildSessionDebugSegments`; since 2026-10-26):

- `classifyChunkActivity` combines tag, `observed_signals` and
  `movement_observations`. Visible cycles (complete or `incomplete_cycle`) and
  any non-`target_not_visible` `unassessed` intervals are exercise (`chunkActive`,
  using canonical/raw `gap.Movement` or `Unknown`) even under a `[NO_EXERCISE]`
  or rest label. Explicit rest (`chunkExplicitRest`) requires walking/rest/setup
  signals, a non-exercise movement, or `movement_observations`
  `target_state: identified` + `activity_state: rest` with empty `events` and no
  non-`target_not_visible` `unassessed` entries (`[NO_EXERCISE]` chunks store
  `observed_signals: {}`, matching `isPass1ExplicitRest` in `activity_review.go`).
  `ChunkAnalysisPrompt` and `movementObservationPrompt` also explicitly instruct
  rear/low-angle barbell movements (Deadlift/Clean/Snatch where the torso occludes
  the bar shaft) and wall-inverted Handstand Push-up / Wall Walk cycles to be
  counted from torso-hip-plate or heel-elbow vertical displacement rather than
  treated as rest/static holds, enforce purely kinematic takeoff classification
  between two-foot jump takeoff (`Box Jump` / `Box Jump Over`) and single-foot
  step ascent (`Box Step-up` / `Box Step-over`) regardless of WOD prescription,
  and record partial cycles cut off at clip start/end as `activity_state: exercise`
  with `unassessed` (`reason: incomplete_cycle`) rather than `[NO_EXERCISE]`/rest.
  `selectTrackingReferenceBox` prefers boxes inside `incomplete_cycle` spans when
  `events` is empty before falling back to the mid-chunk frame. An unlabelled chunk
  with exercise/unknown activity is observed as `Unknown`. A chunk with no evidence
  at all is unclassified (neither exercise nor rest).
- Hysteresis (`smoothChunkSequence`): state and label change only when the new
  state lasts two chunks. A **single** non-active chunk between two continuous
  active chunks is bridged, and **two** consecutive explicit rest chunks (20s)
  between continuous active chunks of the **same concrete movement** are also
  bridged; two consecutive rest chunks between different movements (e.g. station
  transitions), three or more consecutive rest chunks (30s+), and two or more
  consecutive unclassified (`not_visible`/empty) chunks remain split.
  A single deviating label between identical neighbours is treated as the
  neighbours' movement unless it has ≥2 complete cycles of its own. Saved user
  corrections are never smoothed. Continuity requires touching media
  (≤0.05 s) and no capture pause.
- Continuous active chunks form one bout regardless of label changes (Row →
  Burpee without rest is one bout). Type is the majority concrete label
  (`Unknown` → Helium only when every chunk is Unknown); several labels are
  listed as `청크 후보 종목: ...` at the start of `Description`. Only that
  label list reaches the Pass 2 prompt — chunk coaching text never does.
- Bouts are not padded into adjacent rest: skipped media stays skipped so
  coverage stays complete and no claimed repetition overlaps a skipped gap.

Recovery workouts retain low-motion/rest/setup chunks and exclude explicit walking; see [recovery-and-mobility.md](recovery-and-mobility.md).

Detailed analysis no longer adds observation windows between indexed sets
(`addBetweenObservationWindows` was removed 2026-10-19), so no rest between sets
is directly observed. Verified media of chunks that chunk analysis explicitly
classified as non-exercise (`activity_state` walking/rest_setup/not_exercise, or
a non-empty non-exercise movement such as `Rest`; recovery: walking only) is
recorded as a `skipped_non_exercise` media gap (`skippedNonExerciseGaps`). Media
nobody classified or observed (unlabelled chunks, missing media offsets, sets the
indexer missed) is filled as `not_analyzed` and keeps interior coverage incomplete.
Prefix waiting and post-workout tail are not automatically classified. Budget
omissions and failed windows remain explicitly unassessed. Production warmup
triage reserves early/late observations of repeated movements when the segment
budget permits a pair.

Fallback:
- if no usable verified chunk segments remain after split/recovery attempts, use model-based indexing
- inject real video duration into the prompt
- use high media resolution
- post-filter timestamps beyond real duration

## Pass 2: segment analysis
Analyze each continuous bout with `VideoMetadata` offsets (frame grids in
reanalysis). A bout up to `maxPass2WindowSecs = 150` is one call; a longer bout
(e.g. an AMRAP without rest) is split into equal cores with
`pass2OverlapSecs = 5` context on internal edges (`splitPass2Windows` /
`splitPass2WindowsWithRestContext`). Outer bout edges touching continuous
`skipped_non_exercise` media receive up to `pass2RestSpilloverSecs = 5.0`
spillover context (bisected at the midpoint when `< 10.0` seconds separates
adjacent bouts so spillover clips stay strictly disjoint, blocked across
`captureDiscontinuityPoints`, and clamped to `minClipStart` when `wodStart` is
confirmed), while core `Segment` bounds and non-split markdown headers
(`win.core()`) stay unpadded. `ownWindowObservations` keeps internal-split
repetitions in the core where they complete `(coreStart, coreEnd]`, allows outer
rest-spillover `exercise` intervals to extend up to verified `complete: true`
`reps` bounds while clipping spillover `rest`/`unassessed` to `[coreStart, coreEnd]`,
and `workoutprogress.NormalizeContinuity` stitches split windows back into one
interval. `secondsDuration` rounds fractional seconds (`math.Round`) so boundary
timestamps like `7:55.41` never truncate into `invalid_unassessed_bounds`.
Internal edges use `HardGapBoundary: false` for highlights.
`wod_evidence` may be an array (one entry per movement span in a bout); a
response without the block falls back to `wodEvidenceFromObservedIntervals` in
both production and reanalysis.

### Pass 2 missed-set recovery, natural boundary splitting, and media CPU slots (2026-11-06)
- **Natural chunk-boundary splitting (`pass2_split.go`, `chunk_continuity.go`):** Production loads timeline chunks via `loadSessionTimelineChunks`; session reanalysis retains them in `sessionDebugContext.TimelineChunks`. `splitPass2WindowsWithNaturalBoundaries` smooths those chunks and derives movement-transition and `BridgedRest` boundaries. For bouts exceeding `maxPass2WindowSecs` (`150s`), `choosePass2SubwindowBounds` prefers movement transitions, then bridged-rest boundaries nearest the equal-split target, while keeping cores within `minPass2NaturalSubwindowSecs=30s` and `150s`; without a usable natural boundary it divides the remaining span evenly. `subwindowSegmentFromChunks` recomputes each core's primary `Seg.Type` and `청크 후보 종목:` label list.
- **Mid-segment station/movement transition reference images (`tracking_handoff.go`):** `selectPass2TrackingObjects` attaches up to `2` additional non-ambiguous (`!Ambiguous && TargetConfidence >= 0.7`) active `TARGET` reference JPEGs when `station`, `frame_region`, or `movement` shifts mid-segment (`<= 4` total: `[near, transition_1, transition_2, anchor]`).
- **Guarded `"rest"` interval splitting (`workout_progress.go`):** Controlled by `PASS2_REST_FALLBACK_SPLIT_ENABLED` (default `true`). `mergeChunkFallbackObservationsWithOptions` can split a covering Pass 2 `"rest"` interval around missing complete Pass 1 events (`target_state == "identified"`, `activity_state == "exercise"`). `chunkPassingRestSplitTargetGuard` rejects known positive chunk/target-cue confidence below `0.7`, malformed supplied target cues, and ambiguous targets; confidence `0` and absent target cues remain allowed. `canSplitRestIntervalForChunkFallback` additionally requires compatible exercise touching the original rest boundary within `1.05s`, or at least `2` same-movement events across eligible continuous chunks. There is no separate minimum rest duration or `0.80` confidence threshold. Recovered bounds use the selected movement's first/last missing events, clipped to the rest interval and expanded to the minimum interval duration when possible; consecutive recovered chunks can bridge inter-rep gaps up to `3s`. WOD chunks ending at/before the earliest existing interval are skipped.
- **Guarded standalone Pass 1 fallback insertion (`workout_progress.go`):** When a chunk falls outside every Pass 2 interval (`appendStandalone` via `chunkFallbackMerger`), `canInsertStandaloneChunkFallback` blocks insertion if `chunkPassingRestSplitTargetGuard` fails (ambiguous or `< 0.7` confidence), if any original Pass 2 `clock == "media"` gap overlapping `[cStart, cEnd]` has reason `not_visible`, `target_not_visible`, or `skipped_non_exercise` (while preserving recovery over `unconfirmed_target_or_activity`), or if the chunk is isolated immediately after a continuous `out_of_frame`/`not_visible` chunk (`chunkReportsTargetOutOfFrame`) without verified complete reps in the following continuous chunk.
- **Worker media CPU slots & `-threads 1` (`media_cpu_slots.go`):** Controlled by `WORKER_MEDIA_CPU_SLOTS_ENABLED` (default `true`). `media:prepare_chunk` uses `1` dedicated live-chunk CPU slot and all other FFmpeg/FFprobe executions share `1` media CPU slot (released immediately before AI/GCS network calls), with `-threads 1` applied to heavy FFmpeg commands. `media_cpu_slot_wait_ms` is tracked separately without consuming `60s` frame-extraction timeouts or retry budgets.

Observer inputs follow a two-channel contract (user decision 2026-10-26):
movement assessment is independent per window (prior work must not enlarge
context or excuse a later form breakdown, which final assessment judges over
the long term), but following the one target person is continuous. The
**Tracking** channel (marked reference frames, appearance cues, frame region,
station, previous activity state and a non-authoritative movement hint) may be
passed forward; the **Assessment** channel (form/ROM/tempo observations, counts,
coaching text, fatigue, scores, previous assessments) never is. See
`tracking_handoff.go` and [live-activity-feedback.md](live-activity-feedback.md).
Constrain analysis to the exact time range.

- `NewVideoAnalysisTask` sets an explicit 1-hour Asynq timeout (`videoAnalysisTaskTimeout = time.Hour`).
- For a pinned recording input, `video_pass2.go` saves successful, nonempty observations after each Gemini batch or group of up to five synchronous requests. Reuse requires matching GCS generation, window and core bounds, prompt, model, thinking level, FPS, MIME type and reference images. A fresh Gemini upload URI is allowed. Direct legacy uploads run fresh.
- Append observations to `analysis_video_preparations.pass2_checkpoint` (migration `000069`) under the session and lease guard. Clear it in the transaction that publishes the final analysis. Count reused windows as skipped calls. Keep each original window index through grouping, retry and chronological aggregation.
- Pass 2 analyzes segments concurrently against the uploaded full-video URI (`maxConcurrentSegmentAnalyses = 5`), then aggregates token usage, `wodEvidence`, `workout_progress` intervals/gaps, highlights, and markdown output in chronological segment index order (`0..len(segments)-1`).
- Segments with `Type == "Unknown"` (case-insensitive, including `Unknown` chunk windows) use `gemini.DefaultLightModel` (`gemini-helium`) at 5 FPS outside warmups. All `WARMUP` Pass 2 segments use Helium at configurable `GEMINI_WARMUP_PASS2_FPS` (`""` defaults to `2.0`, valid `[1, 24]`, wired via `gemini.WithSegmentFPS`). Other `WOD` Pass 2 segments retain the configured model (default `gemini-4-carbon`) with adaptive 2/3/5 FPS. Whole-session reanalysis (`SessionReanalysisPanel` / `HandleSessionDebugReanalysisTask`) defaults to `gemini-4-carbon` and also offers `gemini-4-hydrogen` and `gemini-helium`. An explicit model applies to segment analysis even for `WARMUP` and `Unknown` windows.
- `GET /api/v1/sessions/:session_id/cost` returns `total_duration_ms` and `by_stage` (`[]StageDurationItem`) aggregated from `pipeline_stage_metrics` so the web UI (`SessionCostCard` and `SessionDetailPage`) can display total and per-stage analysis duration.

Current-window observation includes time-bounded complete-cycle/form/ROM/pace
evidence in `workout_observations`. Do not send history, previous assessments,
session fatigue aggregates, or score requests to any segment, including the last.
`workout_progress` assembles these observations before a separate text-only final
assessment. WOD version-1 eligibility alone controls onset trimming and version-1
scores in production; a new timeline never upgrades historical sessions. Only an
explicitly applied version-1 whole-session reanalysis promotes one (see
[`wod-training-load.md`](wod-training-load.md)). Warmup progression
is evaluated at final assessment, preserving controlled early/late ROM changes.
See [`workout-progress.md`](workout-progress.md) for storage, confirmation and
the one-way observation/timeline/assessment boundary.

Carbon and Helium use the same observation-only prompt. `ObservationOnlyRulesPrompt`
and the final `ObservationOnlyOutputCheckPrompt` apply to prose, coaching,
highlight reasons and every form/ROM/pace/rep JSON evidence string. Record visible
positions, trajectories, alignment, ranges and timed pauses; do not infer fatigue
presence/onset/cause, strength/power decline, muscle weakness/activation,
abdominal pressure or recovery, including hedged claims. Missing evidence does
not establish no fatigue or maintained strength. Ground reaction/force-transfer
efficiency and breathing intent are also interpretations, not direct video facts.
Keep complete timed repetitions when removing interpretation. Inspect the entire
claimed rest range for restarted exercise; missing frames are unassessed, not rest.
Agentic highlight and injury-focused supplementary video inspection use the same boundary.
Mobility `limited_*` labels describe the current movement only; new observer
output excludes muscle-tightness/stiffness labels while parsers retain historical
compatibility. Debug prompt versions are `chunk-debug-observations-v2` and
`session-continuous-observations-v4`; enrichment is `highlight-observation-v4`.

## File lifecycle
Upload once and reuse the same Gemini file URI across passes.
`gemini.Client.DeleteFile` caps cleanup at one minute, including background calls. Guarded cleanup can outlive a cancelled session and preserves a shorter live deadline.

Typical lifecycle:
- upload
- active polling
- index/analyze
- delete

Cleanup rule:
- on two-pass failure: video analysis attempts deletion
- injuries exist: the optimized injury path can reuse the file but does not guarantee deletion; final-owner cleanup remains COST-07 work
- successful no-injury analysis currently retains file metadata and relies on
  Files API expiration; bounded explicit cleanup is part of COST-07 in the
  remediation plan

## `chunk_analysis_results` schema

| Column | Type | Purpose |
|---|---|---|
| `session_id` | TEXT | Links chunks to a session |
| `file_path` | TEXT | GCS URI of the individual chunk video |
| `exercise_type` | TEXT | Detected movement (e.g. "Snatch", "Pull-up") |
| `start_secs` | REAL | Legacy start: mobile capture-clock offset or server-split source offset; not a universal merged-media contract |
| `end_secs` | REAL | Legacy end with the same source-dependent meaning as `start_secs` |
| `media_start_secs` | DOUBLE PRECISION | Verified media-relative start offset; nullable for legacy/unverified rows |
| `media_end_secs` | DOUBLE PRECISION | Verified media-relative end offset; nullable for legacy/unverified rows |
| `output` | TEXT | Short coaching feedback from chunk analysis |
| `status` | TEXT | PENDING / COMPLETED / FAILED |

Do not interpret app-recorded capture offsets as merged-media truth. Debug
playback and re-analysis may use `media_start_secs`/`media_end_secs` only after
they were written from server-split offsets, probed concat durations, or a
verified legacy reconstruction.

Highlight confidence filtering uses each non-null, increasing `media_*`
interval independently. Equal capture/media endpoints are valid: migration
`000038` backfilled only `split_chunk` rows, leaving unmapped mobile rows NULL.
Do not disable the filter based on session drift or missing capture offsets.

## Key helpers and concepts
- `buildSegmentsFromChunks`
- `buildIndexPrompt`
- `buildSegmentAnalysisPrompt`
- `parseSegments`
- `filterSegments`
- `mergeSegmentsByMovement`
- `convertToSeconds`
- `formatDuration`

## Gemini API gotchas
- `File.VideoMetadata` is `map[string]any` (not a struct). Extract duration via `file.VideoMetadata["videoDuration"].(string)` and parse with `time.ParseDuration`.
- **NEVER** use the `CachedContent` API with `VideoMetadata` — they are incompatible. The Files API upload serves as the cache layer.

## Single-chunk debug re-analysis

- Feature flag: `ENABLE_CHUNK_REANALYSIS=true` on the API server. It is disabled by default.
- Queue task: `chunk:debug-reanalysis`; its payload contains only `run_id`.
- Persistence: `chunk_reanalysis_runs`. Debug candidates must never be inserted into
  `chunk_analysis_results`, because mobile polling treats those rows as production output.
- The server resolves the GCS source. Never accept a GCS URI, Gemini model, prompt, or retry
  count from the browser.
- When `media_start_secs` and `media_end_secs` are verified, analyze that exact interval from
  the GCS session video. Never apply legacy capture-clock offsets to `merged.mp4`.
- For a legacy row without verified merged-media offsets, first reconstruct the concat timeline
  from the ordered retained chunks and their probed durations. If that is impossible, the retained
  `file_path` chunk may be analyzed as its own `0..duration` video. This is an exact-source
  fallback, not a mapping of `start_secs` onto the merged video.
- Reuse an unexpired Gemini Files upload only when a current or prior debug run
  records the exact same `source_gcs_uri` and the Files object still exists.
  Otherwise download the server-resolved GCS object, upload it once, and retain
  exact-source cache metadata for later debug runs. Do not infer source identity
  from an `analysis_results` session/profile match alone.
- Applying a candidate is always an explicit feedback action. Re-analysis does not rewrite
  the original chunk, final analysis, highlights, subtitles, hardsubs, or TTS.
- The pinned `google.golang.org/genai` SDK rounds `VideoMetadata` offsets to whole seconds.
  `internal/gemini.exactSegmentOffsetsTransport` restores the exact context-scoped offsets
  as canonical protobuf Duration JSON immediately before `AnalyzeSegment` sends the request.
  Keep the fractional-offset wire tests when upgrading the SDK; remove the workaround only
  after the SDK preserves fractional offsets itself.

## Whole-session debug re-analysis

- Explicit selected-video reanalysis is available to authenticated owners,
  including legacy and warmup sessions. The legacy `ENABLE_SESSION_REANALYSIS`
  setting no longer blocks these owned requests; source readiness, quota and
  active-run checks still apply. Chunk debugging has its separate switch.
- Queue task: `session:debug-reanalysis`; its payload contains only `run_id`.
- Persistence: `session_reanalysis_runs`. Candidate generation never replaces the unique
  production `analysis_results` row and never enqueues highlights, hardsubs,
  subtitles, injury analysis, or TTS. The separate explicit `/apply` action can replace the production result (see below).
- Owner APIs are `POST /sessions/:session_id/reanalyses`,
  `GET /sessions/:session_id/reanalyses`, and
  `GET /sessions/:session_id/reanalyses/:run_id`. POST requires
  `client_request_id` and accepts optional `appearance_hints`, `model`, `wod_description`, and `wod_start_secs` (`session_reanalysis_dto.go`). `wod_start_secs` is allowed for all WOD sessions (including legacy `wod_evaluation_version == 0` sessions). It enforces one active run per session, blocks while any
  chunk debug run is active, and limits each profile to 20 runs per rolling 24h (`sessionReanalysisDailyQuota = 20`). `SESSION_REANALYSIS_DAILY_QUOTA` overrides it; `config.InitServer` rejects a non-positive or non-integer value at startup and passes it as `controllers.Config.SessionReanalysisDailyQuota` (0 = default).
- The API resolves and snapshots the exact GCS session source. The worker may
  reuse a still-valid Gemini Files object only from a chunk or session debug run
  with the same `source_gcs_uri`; an authoritative source duration and local `.mp4` copy are
  prepared so segment analysis can run via Frame-Grid contact sheets (`AnalyzeVideoIntervalWithFrameGrids`).
- Workout type (`loadSessionDebugContext`): `sessions.workout_type`; without a sessions row, the
  session-ID type prefix of a current or legacy `P{id}-` ID (`workoutTypeFromSessionID`).
  `analysis_results` has no workout type. Only an unprefixed ID defaults to WOD. Only a WOD enters
  the version-1 WOD path (start detection, trimming, `wod_evaluation_version = 1` on Apply).
- Segment resolution order:
  1. Verified `media_start_secs`/`media_end_secs` on `chunk_analysis_results` (`buildSessionDebugSegments`). When a completed original chunk's object has no verified interval on any row (`sessionDebugTimelineIncomplete`), `reconstructSessionDebugMediaIntervals` rebuilds the **whole** concat timeline with `retainedChunkTimeline` (shared with chunk debug). Each retained URI is probed once (duplicate rows share it, like merge). Any unavailable object writes nothing, and rebuilt offsets that disagree with verified ones by >0.05s abort. Unmapped chunks stay unobserved (`not_analyzed`). Duplicate rows are observed once; corrections on any duplicate row apply. A failed rebuild records `sessionDebugTimelineFingerprint(chunks)` (id, file_path, status, media offsets) as `source_context_snapshot.timeline_rebuild_failed` on the run; later runs skip the rebuild (no chunk downloads) while a run within `sessionDebugTimelineRebuildRetryAfter = 24h` recorded the same fingerprint. A skipped rebuild does not re-record it.
  2. Only when no chunk has a verified interval: stored `analysis_results.workout_progress` intervals (`storedProgressSegments`), and only if `MediaSourceID` equals `progressMediaSource` of this run's Files URI or local file. `analysis_results.output` headers are never parsed: legacy headers can carry capture-clock offsets.
  3. `IndexVideo`, filtered to the source duration before `filterExerciseAndUnknownSegments(segments, workoutType)` merges.
- Selection keeps exercise and `Unknown` segments (`Unknown` defaults to `gemini-helium` on the Gemini route without a model override; an unlabelled index segment becomes `Unknown`). Explicit non-exercise (`[NO_EXERCISE]`, `Rest`, `Walking`, `Setup`) is skipped and recorded as `skipped_non_exercise`; recovery workouts keep rest/setup and skip only walking (same as `includeChunkInDeepAnalysis`). No between-set `Unknown` windows are inserted and `maxSegmentsForDuration` does not truncate session reanalysis.
- Completed-segment checkpoints and terminal/retry state writes use `sessionDebugPersistContext` (`context.WithoutCancel` + 30s timeout), so a task deadline cannot leave a run `RUNNING` or lose finished segments; retries reuse checkpointed segments.
- Only the latest active, non-retracted structured chunk corrections are
  included. Free-text notes and unconfirmed re-analysis candidates are never
  prompt context. Corrections carry `media_start_secs`/`media_end_secs`, remain
  non-authoritative labels, and must be revalidated from visible evidence.
- Movement/activity/time corrections are non-authoritative hints for independent
  video observers. Fatigue/evaluation corrections go only to the separate final
  evaluator and cannot create or suppress original visual observations. Final
  corrections never alter the new `workout_progress` source or repetitions.
- Status values are `QUEUED`, `RUNNING`, `COMPLETED`, `FAILED`,
  `VIDEO_UNAVAILABLE`, and `CONTEXT_UNAVAILABLE`.

## Highlight playback-event contract (v2)

- `analysis_results.highlight_segments` remains a JSON-encoded array; no schema
  migration or bulk backfill is required. New entries set `version: 2` and keep
  the legacy parent fields `start`, `end`, `type`, `movement`, and `reason`.
- A parent is a playback event. Its `observations` keep exact visual-evidence
  ranges. New observer prompts emit `positive_form`, `form_issue`, or
  `technique_event`, with an optional `confidence`; pauses/tempo changes are
  technique events, not fatigue diagnoses. Historical `fatigue_onset` input is
  still accepted by the normalizer. Never lengthen an exact
  observation merely to meet the playback duration.
- Merge observations for the same movement when they overlap or are at most
  `1.5` seconds apart. Pad the parent symmetrically to at least `5` seconds,
  bounded by its analyzed media segment and full video. Split a chain longer
  than `20` seconds at the largest observation gap, recursively if necessary.
- Rest, setup/preparation, `Unknown`, a movement change, or an intervening
  source segment is a hard merge boundary. Different movements may share a
  parent only when the source analysis segment explicitly names a compound
  movement.
- Parent type is derived from retained observations: positive only is
  `best_form`, form issue is `worst_form`, fatigue only is `fatigue_point`,
  positive plus issue/fatigue is `mixed_form`, and standalone technique is
  `key_moment`. A technique observation merged with evaluation evidence adds
  the `key_moment` tag instead of creating a duplicate card.
- Select at most one positive, one improvement/fatigue, and one independent
  technique event per normalized movement (maximum three parent cards).
- Treat legacy flat arrays as input to the same deterministic normalizer at API
  read, verification, and reel-generation boundaries. Preserve unknown legacy
  shapes rather than silently erasing them. Normalizing v2 output must be
  idempotent.
- Some old API rows have no stored video duration. For those read-only responses,
  never pad past the last exact observation; use preceding context and allow a
  shorter parent near media start. Verification and reel generation must instead
  use the processed/probed video duration and apply normal bounded padding.
- Verification operates on each exact observation. After rejected or omitted
  observations are removed, recompute the parent type, tag, summary, and padded
  range. A parent with no retained observations is removed.
- Reel generation cuts each selected parent once from
  `videos/{profileId}/{sessionId}/merged.mp4`, then reuses that clip across Full,
  Best, Improvement, and Key outputs. Use only merged-media timestamps; never
  apply capture-clock chunk offsets to the merged video.

## Anti-hallucination rules
1. Prefer chunk data over model indexing.
2. Inject exact video duration.
3. Require visual evidence in prompts.
4. Post-filter invalid timestamps.
5. Include profile context to reduce person confusion.

## Uploaded video split analysis

Uploaded videos are split into ~10s chunks and analyzed via Gemini API.
Chunks are processed in parallel with bounded concurrency.

### Key constants (`split_video.go`)
| Constant | Value | Purpose |
|---|---|---|
| `splitChunkDurationSecs` | 10 | Target chunk length (matches real-time recording interval) |
| `splitAnalysisConcurrency` | 10 | Max parallel Gemini API calls during split analysis |

### Timeout risk
- There is no measured supported video-length limit recorded here. A previous estimate of ~27 minutes incorrectly treated concurrency 10 as serial processing.
- Illustrative split-only arithmetic: `ceil(chunk_count / 10) × per_chunk_seconds`; this excludes splitting, upload/poll variance, rate limits, and sequential deep calls. It cannot establish an end-to-end timeout guarantee.
- Pass 1 completeness check (`shouldSplitVideoForPass1` + `queryMaxChunkEndSecs`) compares `db.MaxCompletedChunkMediaEndSecs` (verified `media_end_secs` on `COMPLETED` chunks, with legacy `end_secs` fallback only for `split_chunk_*` rows — never capture-clock mobile `end_secs`) against probed `videoDuration`, and treats verified non-exercise chunks (`len(skippedSegments) > 0`) as indexed chunk coverage so rest-only or `Pause`-shifted mobile sessions do not falsely trigger `splitAndAnalyzeChunks`.

### Idempotent skip & read-path filtering
- `splitAndAnalyzeChunks` preloads completed session chunks (`loadCompletedSessionChunks`) and skips any split interval `[startSecs, endSecs)` where `db.IntervalCoveredByChunks` finds ≥50% union coverage on the merged media clock (covering both `Pause`-shifted mobile chunks via `media_start_secs`/`media_end_secs` and prior partial `split_chunk_*` runs).
- `db.FilterRedundantSplitChunks` deduplicates per-file rows (`COMPLETED` first, then lowest ID) and omits `split_chunk_*` rows (`heart_rate_bpm = 0`) that overlap `COMPLETED` original mobile chunks (or exceed a fully mapped original concat timeline), while retaining uploaded-video-only `split_chunk_*` sessions and genuine gap-filling `split_chunk_*` rows where an original mobile chunk `FAILED`. Applied across `FindChunksBySessionID`, `GetSessionAnalysis`, `GetSensorTimeline`, `HandleGenerateHardSubTask`, and `buildChunkSegments`.

## Gemini Model & Thinking Configuration
- Worker and bare-client deep video analysis default: `gemini-4-carbon` (Carbon 4; updated from `gemini-4-argon`). General session segments, chunk/session reanalysis, injury follow-ups, and legacy whole-video analysis inherit it.
- Config env vars:
  - `GEMINI_MODEL`: Deep video model name (default `gemini-4-carbon`). Set an explicit old model ID to roll back; existing Terraform variable overrides take precedence over defaults.
  - `GEMINI_THINKING_LEVEL`: Full video / deep segment analysis thinking level (default `HIGH` in Go config; `MEDIUM` in Terraform `variables.tf`). Valid: `HIGH`, `MEDIUM`, `LOW`.
  - `GEMINI_THINKING_CHUNK`: Short video (~10s chunk) analysis thinking level (default `LOW` in Go config and Terraform `variables.tf`). Valid: `HIGH`, `MEDIUM`, `LOW`. Minimizes response latency and thinking token costs for real-time coaching feedback.
  - `GEMINI_THINKING_ACTIVITY_REVIEW`: Post-recording `activity:review` rep counting thinking level (default `LOW`; valid `HIGH`, `MEDIUM`, `LOW`), wired to `Worker.ActivityReviewThinkingLevel` for both frame-grid calls and video fallback calls.
  - `GEMINI_CHUNK_FPS`: Short chunk video sampling frame rate (default `2.0`; `0` omits explicit `VideoMetadata.FPS` so Gemini uses its default; otherwise `[1, 24]`, parsed via `parseFPS` at worker startup). When `> 0`, attaches `VideoMetadata.FPS` exclusively to `AnalyzeChunkVideo` so ~2s cycles (`Box Step-up`, fast lifts) are sampled reliably. Never attached to full-video `AnalyzeVideo` / `AnalyzeVideoWithModel` or frame-grid calls.
  - `GEMINI_WARMUP_PASS2_FPS`: `WARMUP` Pass 2 lightweight segment sampling frame rate (default `2.0`; valid `[1, 24]`, parsed via `parseFPS`). Routes `WARMUP` Pass 2 segments to `gemini-helium` at `WarmupPass2FPS`.
- Stage-specific thinking levels and Pass 2 adaptive FPS:
  - Short video / chunk analysis: Uses `AnalyzeChunkVideo`, which resolves to `GEMINI_THINKING_CHUNK` (`LOW` by default). Shared worker settings accept only `LOW`, `MEDIUM` and `HIGH`.
  - Activity review (`activity:review`): Resolves to `GEMINI_THINKING_ACTIVITY_REVIEW` (`LOW` by default).
  - Full video / deep segment analysis: Uses `AnalyzeSegmentWithModel` / `AnalyzeVideo`, which resolves to `GEMINI_THINKING_LEVEL` (`HIGH` by default in Go, `MEDIUM` in Terraform) to maximize accuracy and temporal grounding.
  - WOD / non-WARMUP Pass 2 adaptive FPS (`resolvePass2SegmentOptions` / `adaptivePass2FPS`): inspects canonical movements from both `Segment.Type` (resolving `movement.Canonical` before splitting compound delimiters `,`, `/`, `+`, `|`) and any `청크 후보 종목:` list in `Segment.Description`. Uses `2.0 FPS` (`wodCyclicPass2FPS`) when all movements are cyclic/carry/Yoga (`Row`, `Echo Bike`, `Bike Erg`, `Skierg`, `Run`, `Shuttle Run`, `Farmer's Carry`, `Yoga` category), `3.0 FPS` (`wodSlowPass2FPS`) when slow/step movements (`Wall Walk`, `Handstand Walk`, `*Box Step-up`, `*Box Step-over`) are included without fast movements, and keeps default `5.0 FPS` (`0`) for all explosive/fast, mixed-fast, `Unknown`/`Full Video`, ambiguous, or unrecognized bouts. Preserve `hasUnknownMovement` through smoothing and recompute it per split core. A core containing active `Unknown` evidence retains 5 FPS even if only cyclic labels appear in the candidate list. Whole-session reanalysis (`session_debug_reanalysis.go`) does not apply Pass 2 adaptive downgrades.
- `gemini-helium` (no `4-` prefix) supports the shared `LOW`, `MEDIUM` and `HIGH` thinking levels. The client strips `ThinkingBudget` for Gemini 4 and Helium. Only Carbon and Neon default to `HIGH` with bare client options.
- Use `staticVideoPart` for ordinary video inputs, including indexing, queries and Batch segments. Explicit `mediaProcessing=STATIC` preserves FPS and clip offsets on Helium. JPEG grids and tracking images omit the field. Agentic highlights and video mode comparison set their modes separately.
- Carbon and Neon `GenerateContent` calls use `frontier4MaxOutputTokens=32768` and a 20-minute context deadline (`frontier4RequestTimeout=20m`), bounded by any earlier caller/task deadline. SDK remains `google.golang.org/genai v1.71.0`; no automatic continuation. `MAX_TOKENS` or a `continuationToken` returns an incomplete-output error with retained usage before any analysis parsing.
- `resolveReanalysisModelWithDefault` accepts `helium` and `gemini-helium` alongside existing Carbon, Neon and Hydrogen aliases. Unrecognized names (including `gemini-4-helium`) resolve to the configured default. Stored IDs remain unchanged.
- `SessionReanalysisPanel` sends the selected model for whole-session reanalysis. Deploy both workers before exposing Helium in the web UI. The segment cache key includes model, mode, interval and prompt. Compare runs on the same source before applying a result, accounting for reused segments.
- `gemini.DefaultLightModel = gemini.ModelHelium` applies to new Gemini chunk calls, indexing, triage, WOD start, verification, activity review, image and text parsing. `GEMINI_MODEL` controls deep analysis. `OPENAI_FRAME_GRID_TASKS` and `PREFERRED_CLIENT` still control OpenAI routing. The chunk creation endpoint has no model field.
- Persist the submitted model for Activity Review Batch jobs and poll with `job.Model`, including jobs submitted to Hydrogen before deployment. New Agentic runs also select `DefaultLightModel` and pin their model per run. See [analysis-enrichment.md](analysis-enrichment.md).

## Gemini Batch API
- Controlled by `GEMINI_BATCH_ENABLED` (config `Worker.GeminiBatchEnabled`, default `false` in Go, `true` in Terraform `enable_gemini_batch`), `GEMINI_BATCH_ENABLED_TASKS` (`Worker.GeminiBatchEnabledTasks`, Terraform `gemini_batch_enabled_tasks`, allowed comma-separated values `video:segment`, `activity:review`, or `none`; unset/empty enables both eligible tasks and unsupported values such as `chunk:analysis` fail startup validation), and `GEMINI_BATCH_TIMEOUT` (`Worker.GeminiBatchTimeout`, Terraform `gemini_batch_timeout`, Go duration `> 0` and `<= 24h`, default `20m`).
- When enabled for the corresponding task on `*gemini.Client`, the worker submits inline Batch API jobs (`Batches.Create` + `Batches.Get` polling) for a 50% token discount:
  - **Pass 2 segment analysis** groups windows by model and partitions by inline request size (8 MiB, 25 items, 14 MiB single-item cap). Each request carries exact fractional offsets, FPS and tracking images. At most four remote jobs run at once. The batch deadline reserves 10 minutes for synchronous fallback.
    - Pinned v1 recordings use `SubmitSegmentsBatch` and `PollBatchJob` in `recording_pass2.go`. Migration `000071` adds `analysis_video_preparations.pass2_batch` for the upload, source digest, Pass 1 plan, job names, deadlines and original window indices. Save the Create intent before each paid request. A lost Create response requires manual retry through `/retry-analysis`. Duplicate merge receipts leave the failed analysis stopped.
    - Migration `000073` splits v1 [recording stages](recording-media-preparation.md#resuming-long-media-tasks). Persist `PASS2_POLL` or `PASS2_CLOUD_POLL` with the first Create intent according to [poll routing](recording-media-preparation.md#cloud-tasks-for-recording-v1-pass-2-polls). Advance `dispatch_version`, release the lease and commit the next stage before enqueueing. Delayed polls use `next_attempt_at` and `ProcessAt` (15/30/45/60 seconds). Only initial analysis increments `analysis_attempts`. A poll checks up to four remote jobs and hands off new Creates to a separate submission task on the initial analysis backend. The remote budget starts at the original analysis start and spans deliveries.
    - In `PASS2_SEGMENTS` (Redis) or `PASS2_CLOUD_SEGMENTS` (Cloud Tasks), dispatch up to five pending `Sync` windows per run. Persist each claim in `pass2_batch.StartedSegments` before its call. Merge successful texts into `pass2_checkpoint` under the session lock. A lost claim expires after 10 minutes plus a 1-minute grace period. Stop new claims and let active siblings finish before cleanup and manual retry. The last successful handoff reserves one `FINALIZING` or `CLOUD_FINALIZING` delivery, which folds observations in original window order.
    - Poll the original model at the deadline and collect late successes. A cancellation request requires a later terminal GET before synchronous fallback. After three unconfirmed cancellation checks, fail for manual recovery. Keep known job names, window keys and upload identities in `pass2_cleanup` until GET confirms termination or disappearance. A lost DB acknowledgement triggers reconciliation by job name before attempting cancellation.
    - Save each completed job and its successful texts atomically. Charge each batch item by job name and index. Cleanup can recover late observations for a failed recording while leaving the retry decision to the user. Oversized windows, confirmed failed jobs and transient item errors use synchronous analysis. Final publication clears the plan and observation checkpoint.
    - Legacy uploads use the blocking `AnalyzeSegmentsBatch` path. Disabling `video:segment` sends fresh windows through synchronous analysis.
  - **Post-recording activity review (`activity_review_retry.go`)**: extracts frame grids locally, chunks eligible windows into inline sub-batches bounded by `activityReviewBatchMaxRawBytes` (`8 MiB`) and `activityReviewBatchMaxItems` (`10`) (single windows up to `14 MiB` raw still batch as 1 item; larger windows fall back to sync), and runs a non-blocking **Submit → `asynq.ProcessAt` delayed Poll/Finalize** lifecycle (`SubmitFrameGridsBatch`, `PollBatchJob`, `CancelBatchJob`) when `QueueClient` is configured:
    - Pending batch jobs (`batch_jobs`, `batch_poll_seq`), pending obsolete cancellations (`pending_cancel_jobs`), and window bindings (`batch_job_name`, `sync_only`) are persisted in `sessions.activity_review_attempts` JSONB (no extra DB migration).
    - Poll results retain their original positions. Only a pending window matching the claimed `lease_token` and `batch_job_name` may consume its result or enter synchronous fallback. Ignore detached windows on replay.
    - Coalesce the earliest external lease wakeup and batch poll into one absolute `next_poll_at` per turn. Dispatch before synchronous retries. If preparation consumed the delay, dispatch immediately and advance the recorded time to the actual schedule.
    - Keep the latest committed poll sequence and deadline together. A failed reservation leaves the previous pair intact. An error before the queue call can recover that reservation once when no automatic retries remain or retries are skipped. Check the active run and session fence, propagate cancellation for remote batch cleanup, and never repeat an actual enqueue attempt in the same delivery.
    - Delayed `TypeActivityReview` polls (`TaskID` `activity-poll:...`, backoff `15s` / `30s` / `45s` / `60s`, poll lease `activityReviewBatchPollLeaseDuration = 60s`) release the worker concurrency slot between polls, skip downloading `merged.mp4` on poll turns until sync fallback is actually needed, fail fast to sync on non-retryable poll errors (e.g., HTTP `404`), mark windows `sync_only: true` once switched to sync fallback so restarts never re-submit them to Batch API, reschedule a delayed poll after `LeaseExpiresAt + 1s` whenever any active external lease holds pending work (even if this worker claimed other windows in the same turn), persist obsolete remote batch IDs in `pending_cancel_jobs` when a newer `merged.mp4` generation / `SourceVersion` replaces the ledger, drain `pending_cancel_jobs` non-blockingly during live review turns (so failed old-job cancellation never stalls a newer generation's review), retain failed cancel IDs from timeout, non-retryable non-404 poll error, or unrecorded-submit paths in `pending_cancel_jobs` (treating only `404`/`410`/nil via `isTerminalBatchCancelError` as resolved so `403`/`401`/`400`/`409`/`429`/`5xx` still retry), schedule a delayed cleanup poll (`schedulePendingBatchCancelCleanup`, returning DB/queue errors after summary finalization so Asynq retries enqueueing instead of stranding `pending_cancel_jobs`) when a review completes synchronously with unresolved cancellations remaining, and continue draining in-flight batch jobs via `activityReviewBatchPoller()` even if `GEMINI_BATCH_ENABLED` is later toggled off. Archiving/cancelling the session cancels pending `batch_jobs` and `pending_cancel_jobs` (`cancelActivityReviewBatchJobs`) while retaining unresolved job IDs on non-terminal cancel errors for Asynq retry. Records usage as `activity:review:batch`.
- Each batch job uses the configured timeout (`Worker.geminiBatchTimeout()`, default `20m`); `waitInlineBatchJob` waits with a context-aware `10s → 15s → 30s` polling backoff schedule (`defaultBatchPollSchedule`, overridable via `Options.BatchPollInterval` or test `Options.PollInterval`; `c.pollInterval` remains `2s` for `Files.Get`), and `evaluateBatchJobStatus` treats `genai.JobStatePartiallySucceeded` alongside `genai.JobStateSucceeded` so partial results and per-item `*gemini.BatchItemError`s decode without polling to timeout. On context cancellation, timeout, or terminal poll failure in `waitInlineBatchJob`, the worker cancels the remote job (`CancelBatchJob` / `Batches.Cancel`), classifies item-level HTTP/gRPC codes (`*gemini.BatchItemError`) via `gemini.HTTPStatusCode` so transient failures trigger retry/sync fallback, and falls back to the synchronous concurrent path (`video:segment` / `activity:review`), reusing pre-extracted frame grids when still on a submit turn.
- Real-time / order-sensitive tasks (`chunk:analysis`, `live_feedback`, `video:wod-start`) are intentionally excluded from Batch API and remain synchronous.
- `cost.IsBatchTaskType` automatically applies the 50% discount to `*:batch` task types.

## Optional OpenAI credentials & Frame-Grid routing

Terraform uses Gemini alone when `openai_api_key` is absent, blank or null. With a key, the API, worker pool and HTTP worker use a shared Secret Manager version for `OPENAI_API_KEY` and honor `preferred_client`. Protect Terraform state and its backups because they retain the secret payload. Removing the input on a subsequent apply removes the managed secret. Rotate previously deployed plaintext keys.

### OpenAI Frame-Grid switch (`OPENAI_FRAME_GRID_TASKS`, 2026-12-16)
- Worker env vars (wired to both `worker` and `worker_http` in Terraform, defaulting to Gemini-only):
  - `OPENAI_FRAME_GRID_TASKS`: comma-separated subset of `activity:review`, `reanalysis`, `chunk:analysis:warmup`, `chunk:analysis`, or `none` (default empty/`none`, keeping 100% Gemini behavior).
  - `OPENAI_FRAME_GRID_MODEL`: default `"gpt-6.2-sol"` (accepts OpenAI vision/reasoning models such as `gpt-6-luna`, `gpt-6.2-sol`, `gpt-6.2-astra`, `gpt-6.3-astra`).
  - `OPENAI_FRAME_GRID_REASONING_EFFORT`: default `"low"` (allowed: `low`, `medium`, `high`, `xhigh`, `max`; rejects `"none"`). Attached only for `sol`/`astra` models (`isReasoningModel`); `gpt-6-luna` omits `reasoning`.
- **Client & strict JSON Schema (`internal/openai/client.go`, `internal/openai/schema.go`)**:
  - `Client.AnalyzeFrameGrids` calls `POST /v1/responses` synchronously with explicit `"detail": "high"` on every `input_image` (preventing GPT-6 `original`-resolution patch blowup), `max_output_tokens`, and optional `text.format` (`type: "json_schema"`, `strict: true`).
  - `ConvertGenAISchemaToOpenAI` translates `*genai.Schema` to OpenAI strict mode by stripping Gemini-only/strict-rejected keywords (`minimum`, `maximum`, `nullable`, `propertyOrdering`), wrapping nullable nodes in `anyOf: [<schema>, {"type": "null"}]`, and setting `additionalProperties: false` + sorted complete `required` on every object.
- **Task behavior & automatic Gemini fallback**:
  - With Gemini fallback available, `openAIPrimaryCallContext` caps the live chunk primary at `min(20s, remaining/2)`. Server-split chunks and post-processing keep `min(90s, remaining/2)`. Live OpenAI prompts cache one standalone-frame tracking instruction in the developer prefix. Gemini fallback receives the original video prompt and parent context.
  - In `Chunk analysis completed`, `prepare_ms` includes `download_ms` and `inference_ms` includes `frame_prep_ms` and `openai_ms`. Compare `receipt_to_worker_ms` and `receipt_to_result_ms` using the original recording receipt. Join `recording_chunk_id` and `chunk_result_id` with optional mobile timing events.
  - `activity:review`: when enabled in `OPENAI_FRAME_GRID_TASKS` with a non-nil `OpenAIClient`, `frameGridBatchClient()` returns `(nil, false)` so new windows bypass Gemini Batch and route synchronously via `AnalyzePreparedFrameGrids` to OpenAI (eligible for synchronous/free daily tokens), falling back to Gemini on non-cancelled errors — and switching retry to Gemini (`forceGeminiFallback`) if an OpenAI output passes JSON Schema yet fails `activity.Decode` semantic validation — while `activityReviewBatchPoller()` continues draining any in-flight Gemini Batch jobs.
  - `reanalysis` (`chunk:debug-reanalysis` / `session:debug-reanalysis`): activates only when `run.Model` is unspecified and `debugAnalysisModeFrameGrid` is active; explicit Gemini model selections (including `gemini-helium`) always stay on Gemini for segment analysis. `reanalysisModelMatches` matches dated snapshot model IDs against requested base names during `reuse_previous` lookups.
  - `chunk:analysis:warmup` / `chunk:analysis` (`chunk_frame_grid.go`, `chunk_analysis.go`, `split_video.go`): extracts a `5x4` (`ChunkFPS` clamped `>= 2.0`, `FormatSecondsBadge: true`, `0.00s` chunk-local offset) Contact Sheet plus a `512px` (`chunkKeyframeExtractTimeout = 15s`) mid-chunk standalone keyframe at `t = duration / 2` (prompted as the sole coordinate reference for `target_person.boxes[].box_2d`, or empty `[]` if keyframe extraction failed, so `SaveTrackingReference` coordinates stay accurate), attaches `BuildChunkResponseSchema()` + `ChunkMaxOutputTokens` (`4096`), reuses `probedDuration` to avoid duplicate `ffprobe`, and falls back automatically to `GeminiClient.AnalyzeChunkVideo` on extraction failure, empty output, or non-cancelled upstream error (recording any failed primary token usage to `token_usages`).

### Phase 1 English Master Prompts, Output Language & Prefix Caching (2026-12-17)
- High-frequency chunk and activity-review prompts (`api/internal/modules/prompt/{constants.go,chunk.go}`, `api/internal/modules/video_analysis/tracking.go`, `api/internal/worker/{frame_grid.go,chunk_frame_grid.go,tracking_handoff.go,activity_review_retry.go,chunk_debug_reanalysis.go}`) use concise multiline English rules as the single master source.
- **Three-tier `OutputLanguage` contract (`ChunkOutputLanguageContract`, `ChunkAnalysisInput.OutputLanguage`, `NormalizeOutputLanguage`, default `"ko"`)**:
  - Canonical/machine fields (`exercise_type`, `movement`, `target_state`, `activity_state`, `unit`, `reason`, `issue`, `frame_region`, `station`): ALWAYS Standard English / enum values.
  - Observation evidence (`movement_observations.events[].evidence`): ALWAYS concise English phrases (`4-8` words max; never full sentences or Korean prose) to curb token bloat and `4096` degeneration loops on dense sets (e.g., `Double-under`).
  - User-facing prose (`coaching_feedback`, `observed_signals.form_issues_seen`, `capture_assessment.evidence`): strictly governed by `OutputLanguage` (`"ko"` -> polite Korean `~요`/`~세요`/`~습니다`; `"en"` -> concise English with zero Korean prose), while `capture_assessment.advice` keeps both `"ko"` and `"en"`.
- **OpenAI Prompt Caching (`prompt_cache_key`, GPT-6 Explicit Breakpoints)**:
  - GPT-6 (`gpt-6.2-sol`, `gpt-6.3-astra`) uses `prompt_cache_breakpoint`-based caching rather than legacy automatic 128-token prefix matching; top-level `instructions` on `gpt-6.2+` is turn-scoped and uncached, so reusable prefixes must live in a leading `role: "developer"` `input_text` block with `"prompt_cache_breakpoint": {"mode": "explicit"}` paired with top-level `"prompt_cache_options": {"mode": "explicit"}` (`input_tokens_details.cache_write_tokens` logged in `AnalyzeFrameGrids`).
  - `prompt.BuildChunkAnalysisSplit` (`chunk_frame_grid.go`, `chunk_analysis.go`, `split_video.go`) and `buildActivityReviewWindowPromptSplit` (`activity_review_retry.go`) place session-stable rules, WOD/hints, profile, and appearance cues in `DeveloperPrompt`, while dynamic HR, tracking text, window bounds, and `input_image` parts stay in `role: "user"`. When `DeveloperPrompt` is set, Gemini fallback still receives the combined full prompt.
  - `openai.Client.AnalyzeFrameGrids` appends any non-empty `user` `input_text` at index `0` BEFORE all `input_image` parts when sending user messages.
  - OpenAI Responses requests attach top-level `prompt_cache_key` (strict `<= 64` chars; normalized via SHA-256 hex digest when longer) from `openai.FrameGridOptions.PromptCacheKey` with `openai.WithPromptCacheKey(ctx, key)` context fallback. Worker Frame-Grid call sites populate session-scoped keys via `openai.BuildPromptCacheKey(scope, sessionID)`: `"chunk:<sid>"`, `"review:<sid>"`, `"reanalysis:<sid>"`, and `"chunk-reanalysis:<sid>"`.
- **`highlight:agentic` Occluded Apparatus & Session Context (`analysis_enrichment.go`, `enrichmentPromptVersion = "highlight-observation-v4"`)**:
  - Focus intervals and evidence use numeric seconds on the full video clock. Prompt and validation share the two-second context bounds. Completed responses rejected by the validator record a fixed `validation_code` on the item and in the worker log. Existing items may have only a generic error. A partial run can still produce a summary from its successful items.
  - `scheduleEnrichment` snapshots canonical `SessionMovements` extracted from `NormalizedWorkout` + `Session.MovementHints` (strictly omitting rep/load prescriptions and Pass-2 highlight labels). `agenticHighlightPrompt` instructs the observer not to guess specific machine variants (e.g., Seated Row vs Row) when rear/distant framing hides the apparatus and uses `SessionMovements` only as non-exclusive naming context when motion is compatible.

## Cloud Tasks and Zero Redis

- `CLOUD_TASKS_ENABLED_TYPES` selects producers in `cmd/server` and `cmd/worker`. With `REDIS_URL` configured, empty or `none` sends new runs to Redis. For Zero Redis, set `enable_redis_fallback = false`, `merge_job_enabled = true`, `prepare_analysis_job_enabled = true` and enable all 14 task types in `cloud_tasks_enabled_types`. The API and HTTP worker then omit `REDIS_URL`. Terraform scales the Asynq worker pool to zero.
- The required task types are `activity:review`, `sensor:telemetry`, `analysis:summary`, `analysis:enrichment`, `hardsub:generate`, `injury:analysis`, `media:prepare_chunk`, `media:prepare_analysis`, `media:coordinate`, `chunk:analysis-with-session`, `video:analysis`, `video:pass2_poll`, `video:pass2_segment` and `video:finalize`. See `allCloudTasksTypes` in `api/internal/config/config.go`.
- `local.cloud_tasks_queue_env` in `infra/tasks_pilot.tf` maps the corresponding paths to `CLOUD_TASKS_QUEUE_PATH`, `CLOUD_TASKS_SENSOR_QUEUE_PATH`, `CLOUD_TASKS_SUMMARY_QUEUE_PATH`, `CLOUD_TASKS_ENRICHMENT_QUEUE_PATH`, `CLOUD_TASKS_HARDSUB_QUEUE_PATH`, `CLOUD_TASKS_INJURY_ANALYSIS_QUEUE_PATH`, `CLOUD_TASKS_PREPARE_CHUNK_QUEUE_PATH`, `CLOUD_TASKS_PREPARE_ANALYSIS_QUEUE_PATH`, `CLOUD_TASKS_COORDINATE_QUEUE_PATH`, `CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH`, `CLOUD_TASKS_VIDEO_ANALYSIS_QUEUE_PATH`, `CLOUD_TASKS_PASS2_POLL_QUEUE_PATH`, `CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH` and `CLOUD_TASKS_FINALIZE_QUEUE_PATH`. All target `CLOUD_TASKS_TARGET_URL` with OIDC from `CLOUD_TASKS_SERVICE_ACCOUNT`. The shared runtime service account needs `cloudtasks.tasks.get` on each queue for delivery checks. See [chunk AI](recording-media-preparation.md#cloud-tasks-for-recording-v1-chunk-analysis), [chunk preparation](recording-media-preparation.md#cloud-tasks-for-chunk-preparation), [initial analysis and batch submission](recording-media-preparation.md#cloud-tasks-for-recording-v1-analysis), [Pass 2 polls](recording-media-preparation.md#cloud-tasks-for-recording-v1-pass-2-polls), [Pass 2 segments](recording-media-preparation.md#cloud-tasks-for-recording-v1-pass-2-segments) and [finalization](recording-media-preparation.md#cloud-tasks-for-recording-v1-finalization) for rollout order.
  - The envelope defaults to `MaxRetry=0` and `Timeout=20m` and honors `Enqueue`-level options (`MaxRetry`, `Timeout`, `Deadline`, `ProcessIn`, `ProcessAt`, `TaskID`, `Queue`). `DispatchDeadline` is clamped to `[15s, 1800s]`. Terraform allows six HTTP deliveries including the first for all 14 queues (`min_backoff=10s`, `max_backoff=120s`, `max_doublings=3`). Any non-2xx or missing response can trigger redelivery. Use the persisted reservation to authorize execution.
  - `sanitizeCloudTaskID` maps arbitrary Asynq task IDs (`activity:...`, `activity-poll:...`) onto `[A-Za-z0-9_-]{1,500}` with a 12-hex SHA-256 suffix so `"a:b"` and `"a_b"` never collide.
  - **Cloud Tasks dispatch errors**. HTTP `409 Conflict` / `ALREADY_EXISTS` returns `asynq.ErrTaskIDConflict`. Incomplete config (`ErrCloudTasksConfigIncomplete`) and all other errors return directly without calling Redis fallback. `IsUncertainEnqueueError` separates ambiguous timeouts/EOF/resets/`408`/`504` (recorded as `enqueue_status: "uncertain"` while keeping `review_state: "queued"`) from definitive rejections (recorded as `"failed"`).
- **Lock-Free Enqueue, `RunSeq` Fencing & Merge Isolation (`activity_review.go`, `activity_review_retry.go`)**:
  - After GCS metadata lookup, `enqueueActivityReview` derives the source fingerprint from the current chunks under the session lock and rejects superseded media generations. Both initial dispatch and `enqueueActivityReviewBatchPoll` reserve `run_seq` / `queued_at` / `batch_poll_seq` / `next_poll_at` in a short TX (`ReviewWindowLedger.Planned` distinguishes reserved-only ledgers from planned window ledgers), commit BEFORE calling `recordingBaseQueue(w.QueueClient).Enqueue` outside `profiles FOR UPDATE`, and record the result in a second short TX guarded by `RunSeq`/`BatchPollSeq`.
  - For the same source, media generation, and review version, a missing `run_seq` denotes a legacy delivery with sequence zero. It may process legacy work until a positive sequence is reserved. Worker entry and result publication must both check for a newer sequence.
  - Initial Cloud Tasks requests and polls share a payload. An initial delivery can start once per `run_seq` while `started_at` is empty. With `next_poll_at` set, require `X-CloudTasks-TaskName` to match the sanitized poll ID for the current `batch_poll_seq`. Manual resume clears both timestamps and advances `run_seq`. Cloud review execution uses `MaxRetry=0` even on a retried delivery.
  - `coordinateRecordingAnalysis` (`recording_media.go`) and chunk refresh (`live_feedback.go`) catch `errActivityReviewEnqueueFailed` as non-fatal so review enqueue failures never stall `MERGED -> PREPARING_ANALYSIS` main video analysis.
- **HTTP Worker (`internal/worker/http_server.go`, `cmd/worker/main.go`)**: Setting `WORKER_MODE=http` starts an HTTP server on `PORT` (default `"8080"`; `WriteTimeout = 35m`) serving `GET /health` and `POST /tasks`.
  - `worker_http` (`min_instance_count = 0`, `max_instance_count = 2`, `max_instance_request_concurrency = 4`, `DB_MAX_OPEN_CONNS = "2"`) omits `CLOUD_TASKS_TARGET_URL` to avoid a Terraform self-reference cycle. `NewHTTPTaskHandler` derives `TargetURL` from `r.Host` (or `X-Forwarded-Host`) and injects `WithRetryCount` and `WithMaxRetry`.
  - HTTP task handlers use `withTaskClaim` for the initial DB reads and claim. Checkout timeout (2s) or SQLSTATE `53300` at checkout returns `503` with `Retry-After: 30` and log status `db_busy`. Release the connection before external calls. Return `200` for completed work, duplicates, skips and recorded execution failures. Other handler errors, including failed publication transactions, return `500`. Check durable state for business outcomes. Review failures preserve completed windows and active batch jobs.
  - Phase 1B rollout on the six-queue deployment: verify schema version 69 (`dirty=false`), drain in-flight work, deploy both worker modes and wait for the previous HTTP revision to drain before applying the five expanded retry policies. Resume traffic after verifying the queues. For rollback, restore those five policies before deploying older handlers.
- **Zero Redis recovery**. Cloud Scheduler calls `POST /internal/recover` every minute. A `RoutingQueueClient` with no Redis fallback enables retirement of unfinished Redis work. A missing queue client or inspector alone is insufficient. The 45-second sweep covers five Cloud domains and closes queued or running Redis-only chunk reanalysis, session reanalysis and recognition review runs in a separate legacy_redis step.
  - Sensor attempts without `sensor_processing.cloud_task_id` become `FAILED` with `last_error_code=REDIS_QUEUE_DISABLED`. Use `sensor-reprocess` to retry the retained upload. Pending or running hardsub and injury runs with empty or Redis `queue_backend` fail with `safe_error=REDIS_QUEUE_DISABLED`. Resume via `POST /generate-hardsub` or `POST /sessions/:session_id/injury-analysis/resume`.
  - Recording v1 checks the current stage and unfinished inputs under lock. During capture it fails affected Redis inputs and allows the phone to complete the manifest. A sealed run blocked on Redis records `failed_stage=redis`. Explicit `POST /retry-analysis` reassigns work to Cloud after outstanding batch and cleanup work settles. A duplicate merge cannot restart the failed run.
  - The authenticated `GET /api/v1/processing-capabilities` returns `legacy_processing_enabled=false`. Direct uploads, legacy analysis retries, debug reanalysis, recognition reviews and legacy highlight generation or verification return `409 FEATURE_PAUSED` on creation.
- **Manual Resume API & Web UI (`internal/activity/review_state.go`, `controllers/activity_handlers.go`, `ActivitySummaryPanel.tsx`)**:
  - `GET /api/v1/sessions/:session_id/activity-summary` computes transient `can_resume` and `resume_reason`. A stale `running` review can resume to publish its final summary even if every window has completed or exhausted its attempts. Finalization uses the existing ledger and preserves attempt counts. Archived, cancelled, and overlong sessions remain ineligible.
  - Activity review stores no queue owner. Both backends share `run_seq` and task IDs, including legacy sequence zero. A Cloud Tasks lookup returning `404` only establishes that a named delivery is absent. Use manual resume for stalled reviews.
  - For a sequenced review with a configured Cloud Tasks queue, the `2m` queue timeout, `next_poll_at + 90s` poll grace period and stalled execution checks trigger a lookup of the latest poll and initial task. An existing task blocks resume (`409`). A lookup error suppresses the button and returns `503` on POST. After a `404`, recheck the ledger under lock. Definite enqueue failures and legacy reviews without an identifiable task keep their local eligibility rules.
  - Owner-only `POST /api/v1/sessions/:session_id/activity-review/resume` evaluates the same persisted summary and ledger as GET under `db.WithSessionAutomaticWork`. For an eligible legacy review that needs a GCS generation lookup, release the lock before the lookup and recheck eligibility before reserving. Store the current source and `queued` summary with the new `run_seq`, preserve matching window results and batch jobs, then enqueue after commit.
- **Sensor dispatch**. Both `sensor-complete` and `sensor-reprocess` reserve a new `sensor_processing.cloud_task_id` before enqueue. The worker must match it alongside request ID and version. A missing ID denotes a Redis-owned attempt, including rows created before rollout. A Cloud Tasks dispatch has a 3-minute deadline and the sensor execution timeout is 120 seconds.
  - A definitive rejection, execution failure or expired lease sets `sensor_state=FAILED`. Use the web session's sensor reprocess action to retry the uploaded generation. Recovery checks overdue Cloud Tasks reservations after 2 minutes. A missing task becomes `FAILED`, while a queued task or lookup error defers the check by 2 minutes. Automatic Redis re-enqueue requires an active Redis fallback.
- **Summary dispatch**. Base and Agentic summaries use the `analysis:summary` HTTP task when enabled. Highlight preparation, per-highlight observations, cleanup and legacy Redis summaries use `analysis:enrichment`. A new Cloud Tasks run stores `analysis_summary.cloud_task_id` in the existing JSON outbox. Under the row lock the first publisher sets `cloud_task_check_at`, commits, then issues one named task with a 12-minute deadline. The handler checks the route, run ID, pending state and fingerprint before recording `execution_backend`.
  - The recovery loop checks a pending reservation every two minutes outside the transaction, including after a producer rollback. A definitive rejection or a missing task makes the current pending run `failed`. A queued task or lookup error defers the next check. A running generation expires after 13 minutes as `interrupted`. Regenerate in the web session to reserve a fresh run and retain the last successful result.
- **Agentic dispatch**. The presence of `agentic_highlight_analysis.cloud_dispatch` pins a run to Cloud Tasks across `prepare`, up to two concurrent `highlight` items and owned-upload `cleanup`. See [analysis-enrichment.md](analysis-enrichment.md) for the per-item claim and save rules. While a Redis fallback is configured, rows without this field and summaries without `cloud_task_id` stay on Asynq. The HTTP route rejects the `summary` phase on `analysis:enrichment`. Reserve `enrichment-<run_id>-<phase>-<index>` under the row lock, commit, then create once with a 12-minute deadline. The worker checks the transport and current reservation before recording `execution_backend`. Look up uncertain deliveries after two minutes plus the cleanup delay. A missing or rejected generation fails the affected item or preparation, allowing a manual Agentic rerun.
  - Reserve Summary and Agentic deliveries separately. After the Summary RPC, recheck the Agentic phase under lock immediately before reserving its task. If cancellation interrupts Summary creation, retain its reservation for lookup and let the next sweep create the unattempted Agentic task.
  - In Zero Redis, reconciliation and scheduling mark unfinished Redis summaries and Agentic runs `failed` with `error_code=REDIS_QUEUE_DISABLED`, preserving successful results. Only owned-upload cleanup transfers automatically to Cloud Tasks. Use `POST /sessions/:session_id/analysis-summary` and `POST /sessions/:session_id/agentic-highlights` to start each generation explicitly. Agentic retry returns `409` while cleanup is pending.
  - Cleanup also runs for archived sessions and disabled producers. The retry delay equals the attempt index in minutes. A claimed deletion gets two minutes to finish. Stop after five attempts including lost deliveries, set `cleanup_failed` on abandonment and release `cleanup_pending` so users can rerun. The public GET omits dispatch metadata and upload identifiers.
- **Guided video generation**. `POST /generate-hardsub` is manual on-demand only (no longer auto-dispatched on WOD completion) and tracks the latest run in `analysis_results.hardsub_processing` (JSONB). Manual generation requires a completed WOD analysis. An owned session awaiting analysis returns `409 HARDSUB_ANALYSIS_NOT_READY`. The queue receives the run ID after commit. A duplicate request returns the current ID, and changing TTS during an active run returns 409. The worker checks the transport and run ID before claiming the 20-minute encode. It checks the analysis input before upload and commits video availability and completion together. State transitions preserve the analysis timestamp.
  - `GET /sessions/:session_id/hardsub-status?profile_id=...` reports the actual execution backend and the latest status. Recovery checks named pending tasks after two minutes and defers on lookup errors. A missing delivery, interrupted encode or publication failure permits manual retry from the session video card. A retry uses a fresh run ID and retains the requested TTS mode. Subtitle content (`api/internal/subtitle/` `FormatMixedSRT`) remains unchanged for now.
- **Historical hardsub pilot with Redis enabled**. Apply migration 67 and verify completion before deploying either backend. Provision the new queue and lookup grant with the existing four producer types enabled. Drain older WOD and hardsub jobs, deploy the HTTP worker and Asynq worker, and wait for the old workers to stop before deploying the API and web changes. Old Redis consumers ignore run IDs. Enable `cloud_tasks_enabled_types = "activity:review,sensor:telemetry,analysis:summary,analysis:enrichment,hardsub:generate"` only after the previous revisions drain.
  - Each HTTP worker shares two CPUs, 8 GiB and two DB connections across up to four requests. See the [connection budget](db-connection-budget.md) for per-queue limits. Have the user run `LIVE_TEST_HARDSUB_BACKEND=cloud_tasks LIVE_TEST_SUMMARY_BACKEND=cloud_tasks LIVE_TEST_ENRICHMENT_BACKEND=cloud_tasks make test-live WOD=grace`. Check dispatch logs, FFmpeg memory use, pool waits and final DB states. For rollback remove `hardsub:generate` from the producer list and retain the queue, workers and permissions until existing runs finish.

Deployment acceptance still requires matched, annotated-video comparison of Helium against Hydrogen for evidence quality, counts/timestamps, complete output, latency, and tokens. Transport tests do not establish model accuracy or deployed settings.

## Whole-Workout Re-Analysis & Apply Workflow
- **Re-analysis with custom WOD description**: When an athlete updates their workout description or appearance hints in the web app, a new `session_reanalysis_runs` record is created with `wod_description`.
- **Worker Execution**: `session_debug_reanalysis.go` overrides the target WOD description with the run's `wod_description` for both indexing and segment prompts.
- **Candidate Apply**: `POST /api/v1/sessions/:session_id/reanalyses/:run_id/apply` atomically updates `analysis_results` (output, session_score, highlight_segments, wod_description, status) and `sessions` (`wod_description`, `workout_type`) using an atomic DB transaction.

### Web status polling (2026-10-01)
- `web/src/history/historyPolling.ts` bounds each pending work identity to 40 successful refreshes (4 for provisional activity). `dataUpdateCount` is cumulative cache state: subtract the baseline for the current run IDs/source, never use its absolute value as the limit. QUEUED -> RUNNING retains the budget; new IDs, terminal completion, or explicit status refresh reset it.
- The UI displays paused polling and offers status-only resumption without creating another AI request. Reset the relevant budgets before invalidating after a newly submitted job. Preserve background polling suppression and capped backoff (8 seconds for reanalysis, 10 seconds for enrichment/activity).

## AI Cost & Token Tracking
- Repository estimate constants in `internal/cost/cost.go` (not a verified current vendor quote):
  - `gemini-4-hydrogen` and `gemini-helium` each cost an estimated $1.50 / 1M input tokens and $7.50 / 1M output tokens.
  - `gemini-4-neon`: $3.00 / 1M prompt tokens, $15.00 / 1M candidate tokens.
  - `gemini-4-carbon` & historical `gemini-4-argon`: $4.00 / 1M prompt tokens, $20.00 / 1M candidate tokens.
  - Historical ledger rates retained for existing `token_usages` rows: `gemini-3.8-flash` ($1.50/$9.00), `gemini-3.5-flash-lite` ($0.25/$1.50), `gemini-3.1-pro-preview` ($1.25/$5.00).
  - Exchange rate: 1,380 KRW / USD.
- Calculation includes prompt + tool input and candidate + thinking output with the fixed exchange rate. Cache discounts, service tiers, and invoice reconciliation remain outside these estimates; see [token-usage.md](token-usage.md).
- Endpoints:
  - `GET /api/v1/sessions/:session_id/cost`: Cost breakdown for a single session.
  - `GET /api/v1/analytics/cost`: Cumulative token/cost totals for owned profiles (optionally one `profile_id`); task/model breakdown arrays are on the session-cost response only.

## Movement Catalog Matching & Unassessed Movement Preservation
- `movement.NormalizeKey(raw)` normalizes `&` to ` and ` (in addition to trimming, lowercasing, converting hyphens to spaces, and collapsing whitespace). This ensures `Clean and Jerk` matches `Clean & Jerk`.
- `movement.Canonical(raw)` maps raw exercise names, common aliases (e.g. `Rowing` -> `Row`, `Double Unders` -> `Double-under`, `DU` -> `Double-under`, `C&J` -> `Clean & Jerk`), and regular English plurals (`-es`, `-s`) to the official catalog name. `activity.CanonicalMovement` delegates to `movement.Canonical`.
- Unspecified variants/implements (`Snatch`, `Muscle-up`, `Dip`, `Squat`, generic press names, `Jump Rope`, `GHD`, including plurals) remain unconfirmed; never infer Power, Bar, Ring, Air, Strict, or Single-under from these names. Preserve the raw name in unassessed evidence. `fatigue.GetMovementWeights` may use an existing exact generic weight (`snatch`), but `movement.IsAmbiguous` blocks subtype substring fallback for the other unspecified names.
- Jump rope cycle observation (`Double-under`, `Single-under`): The movement observation prompt instructs Gemini to count each observable takeoff-to-landing jump cycle as 1 rep cycle, rather than attempting to isolate high-speed rope rotations or dropping them into `unassessed`.
- Unassessed intervals (`activity.Interval` and `activity.Gap`) include a `Movement string `json:"movement,omitempty"`` field.
- When an interval is unassessed due to `unassessable_target_or_activity`, `unsupported_movement_or_unit`, `incomplete_cycle`, or `analysis_incomplete`:
  - `Decode` extracts the detected movement from events or unassessed entries.
  - `Build` falls back to `row.ExerciseType` if the observation's movement field is empty.
  - The UI (`ActivitySummaryPanel` and `ActivitySummaryCard`) displays the recognized movement next to the gap reason (e.g. `The athlete or movement is unclear (Clean and Jerk)`).
- **Lunge variants, `Burpee Broad Jump`, distance normalization, and zero-impact isolation (2026-10-30)**:
  - Stationary lunge variants (`Lunge`, `Reverse Lunge`, `Jumping Lunge`, `DB`/`KB` `Lunge`/`Overhead Lunge`/`Front Rack Lunge`/`Farmer's Lunge`/`Goblet Lunge` + `DB Reverse Lunge`, `Barbell Lunge`, `Front Rack Lunge`, `Back Rack Lunge`, `Overhead Lunge`, `Sandbag Lunge`) register `unit: "reps"` (`Traveling: false`).
  - Walking lunge variants (`Walking Lunge`, `DB`/`KB` `Walking Lunge`/`Overhead Walking Lunge`/`Front Rack Walking Lunge`/`Farmer's Walking Lunge`/`Goblet Walking Lunge`, `Barbell Walking Lunge`, `Front Rack Walking Lunge`, `Back Rack Walking Lunge`, `Overhead Walking Lunge`, `Sandbag Walking Lunge`) register `unit: "seconds"` (`Traveling: true`). `Burpee Broad Jump` registers `unit: "reps"` (`Traveling: true`, with composite fallback upgrade from `Burpee` or `Broad Jump`).
  - Distance-prescribed lunge normalization (`movement.SplitWorkoutClauses`, `movement.PromoteDistanceLunge`, `movement.PromoteDistanceLungeInWOD`, OCR `normalizeParsedWorkoutMovements`, worker `splitCombinedNormalizedMovements` / `promoteDistanceLungesInNormalizedMovements`, and shared TS `normalizeDistanceLungeClauses` in `shared/lungePrescription.ts`) associates a distance only with its adjacent full lunge name. A preceding/following rep prescription, another movement between the distance and lunge, or a quantity ambiguously shared with a neighboring movement blocks promotion (`Run (400m) 20 DB Lunges`, `Run 400m DB Lunge`, `DB Lunge 400m Run`). Reverse/jumping variants and stretches never fall through to generic `Lunge`.
  - Clause separators remain `/`, `+`, `,`, `·`, `|`, `→`, `->` outside parentheses, preserving numeric ratios (`50/35lb`, `200/150ft`). A movement's colon prescription stays attached (`DB Lunge:20m`); header separators (`AMRAP 10m:`) stay distinct, and minute headers (`AMRAP:10m`, `EMOM 12m`, `Time Cap 15m`, `Every 2m`, `Rest 2m`) cannot supply lunge distance. Local parenthesized distances are preserved as `reps` prescription text; distance ratios never become `weight_raw`.
  - `PromoteDistanceLungeInWOD(rawMovement, texts...)` treats texts in priority order: corrected WOD description first, raw OCR only when the earlier source has no explicit matching prescription. Bare movement-name lines are unknown, not rep evidence, so raw `200ft\nDB Lunge` cannot veto corrected `200ft DB Lunge`. Explicit rep and distance prescriptions for the same variant within one source suppress a global promotion. Structured normalized rows use their own non-empty `Reps` before WOD fallback; explicit counts never inherit another row's distance.
  - **Strict zero-impact isolation on stationary movements**: Base shared prompts (`ChunkAnalysisPrompt`, `movementObservationPrompt`, `workoutObservationPrompt`, `MovementEvidenceRulesPrompt`, `ObservationOnlyRulesPrompt`) remain untouched. `buildTrackingHandoff` clears `FrameRegion` (`""`) and sets `Station = "moving"` **only** when `movement.IsTraveling` is true on the prior active chunk. `TravelingMovementPolicyPrompt` is injected **only** when `movement.IsTravelingPolicyMovement` / `movement.HasTravelingPolicyContext` / `hasSegmentTravelingPolicyContext` detects a `* Walking Lunge` or `Burpee Broad Jump` in that chunk or specific Pass-2 segment, keeping stationary prompts byte-for-byte identical.
- **Boundary alignment, timed `seconds` normalization, burpee variants, coverage alignment, and 12 MiB review batching (2026-12-02)**:
  - `activity.Decode` (`observations.go`): `alignToWindow` absorbs small boundary drift (`boundaryRoundingTolerance = 0.02`, matching `%.2fs` frame badges and IEEE-754 float64 offsets) with an explicit `s >= 0` guard so negative timestamps remain rejected, then validates and promotes `doc.Unassessed` in one pass (preventing unaligned promoted events from dropping at `prevEnd` and preventing out-of-tolerance gaps from bypassing validation). Events validated with `event.Unit == "seconds"` and `!event.Complete` normalize `event.Complete = true` and rely on `Own` clipping per chunk (`reps` still emits `incomplete_cycle`).
  - `Bar-Facing Burpee` and `Burpee Over Bar` are added to the static catalog (`movement/catalog.go`, EN/KR aliases, `fatigue.go`, `isUnweightedMovement`, and `shared/workoutProgress.ts`), with `IsTraveling == false` and `unit == "reps"`.
  - `progressCoverageComplete` (`workout_progress.go`) treats `unit_mismatch` and `unsupported_movement_or_unit` media gaps as complete when fully covered by an observed `exercise` interval (`gapCoveredByObservedExercise`), aligning with `countOnlyGap` in `workoutprogress/benchmarks.go`, and `workoutObservationPrompt` instructs continuous timed movements (`Row`, `Run`, `Echo Bike`, `Bike Erg`, `Skierg`, `Farmer's Carry`, `Handstand Walk`, `Yoga` holds) to use `unit: "seconds"`.
  - `activityReviewBatchMaxRawBytes` (`activity_review_retry.go`) is `12 * 1024 * 1024` (~16 MiB base64 JSON under the 20 MB inline batch limit) so 2–3 50s frame-grid windows pack into a single batch job.

## Analysis Value Reuse, Bounded Parallelism, and Batch API (2026-10-14)
- **Previous-value & checkpoint reuse**:
  - `detectWODStart` (`wod_evaluation.go`): When `len(request) == 0`, reuses `s.WODStart` from `analysis_results.session_score` if `s.WODStart.Status == "confirmed"` and either `s.WODStart.Source == "manual"` or `startCoveredBySegment(*s.WODStart.Seconds, segments)` is true.
  - `normalizeWorkout` (`normalize_workout.go`): Reuses `existing.NormalizedWorkout` from `analysis_results` without calling Gemini when `strings.TrimSpace(existing.WODDescription) == strings.TrimSpace(wodDescription)` and `NormalizedWorkout` is non-empty (`<> ''` and `<> '[]'`).
  - `chunk_debug_reanalysis.go`: Supports `reuse_previous: true` in `SourceContextSnapshot` (reusing a matching `COMPLETED` `ChunkReanalysisRun` with identical `(chunk_analysis_result_id, model, source_gcs_uri, media_start_secs, media_end_secs, schema_version)` and a `prompt_hash` of either analysis mode, `chunkDebugPromptHash`) and checks both `ChunkReanalysisRun` and `SessionReanalysisRun` when reusing active Gemini Files uploads.
  - `session_debug_reanalysis.go` saves successful windows after each group of up to five in `source_context_snapshot.completed_segments`. Read the snapshot returned by the claim and retain later windows until final publication. Also reuse prior `COMPLETED` runs for the same `(session_id, profile_id, source_gcs_uri)`. Hash model, mode, bounds, segment-specific prompt and ordered tracking image digests. Image-free observations keep their original keys.
- **Bounded parallelism (`maxConcurrentSegmentAnalyses = 5`)**:
  - Applied across `video_pass2.go` (Pass 2), `session_debug_reanalysis.go` (Pass 2 + `Unknown` defaulting to Helium for Gemini calls), `activity_review.go` (rows loop with mutex-protected DB checkpointing), `injury_analysis.go` (intervals loop), and `generate_hardsub.go` (TTS chunks loop).
- **Batch chunk re-analysis API**:
  - `POST /api/v1/sessions/:session_id/chunks/batch-reanalyses` (`CreateBatchChunkReanalysis`) accepts `chunk_ids` (1..50), `client_request_id`, and optional `reuse_previous` (default `true`), enforcing profile quota and enqueueing `chunk:debug-reanalysis` tasks in one request.
- **Gemini Batch API & 50% cost discount**:
  - `Client.AnalyzeSegmentsBatch` (`internal/gemini/client.go`) submits `InlinedRequests` via `c.client.Batches.Create` with exact fractional `videoMetadata` offsets (`replaceBatchVideoMetadataOffsets` in `exactSegmentOffsetsTransport`) and polls `c.client.Batches.Get`.
  - `cost.IsBatchTaskType` (`internal/cost/cost.go`) applies a 50% discount (`BatchDiscountMultiplier = 0.5`) to any `token_usages.task_type` ending in `:batch` (e.g., `video:analysis:batch`, `session:reanalysis:batch`).

## Frame-Grid Contact Sheet Reanalysis (2026-10-19)
- **FFmpeg + Go Contact Sheet Generation (`internal/worker/frame_grid.go`)**:
  - `GenerateFrameGrids(ctx, videoPath, start, end, opts)`: Extracts frames via FFmpeg (`-vf fps=...,scale=...`), burns top-left `HH:MM:SS.mmm` timestamps (`inconsolata.Bold8x16` on semi-transparent dark badge) in pure Go (no `libfreetype`/`drawtext` requirement), and tiles into `[]FrameGridSheet` JPEG contact sheets.
  - Default `FrameGridOptions`: `FPS=4.0`, `Cols=8`, `Rows=4` (32 frames / 8s per sheet), `MaxSheets=12` (384 frames max per call), `TileWidth=240`, `JPEGQuality=85`, `defaultFrameGridBorderPx=2`. Intervals exceeding 32 frames automatically split into multiple chronological sheets; `GenerateFrameGrids` itself can scale `FPS` down to `minFrameGridFPS=0.25` and subsample.
  - Reanalysis uses frame grids only when `frameGridEligible`: the interval fits the sheet budget at `minReanalysisFrameGridFPS = 2.0` or faster (≤192s at defaults). `AnalyzeVideoIntervalWithFrameGrids` returns `errFrameGridIntervalTooLong` with no sheets otherwise, and callers use `AnalyzeSegmentWithModel` (VideoMetadata). At most `maxConcurrentFrameGridExtractions = 2` extractions decode frames at once.
  - `TimestampOffset *time.Duration`: Optional base timestamp override when extracting `[0, duration]` from a standalone chunk file that maps to a known merged-media offset.
  - `FormatSecondsBadge bool`: When `true` (used by `activity:review`), burns decimal media seconds (`%.2fs`, e.g. `124.25s`) instead of `HH:MM:SS.mmm` onto each tile and emits decimal-second prompt instructions in `buildFrameGridPromptContext`.
  - `ThinkingLevel string`: Optional per-call thinking level override (e.g. `"LOW"` default or `"MEDIUM"` via `GEMINI_THINKING_ACTIVITY_REVIEW`), passed via `gemini.WithThinkingLevel(ctx, opts.ThinkingLevel)` to `AnalyzeFrameGridsWithModel`.
- **Gemini Inline Frame-Grid Analysis (`internal/gemini/client.go`)**:
  - `Client.AnalyzeFrameGrids` and `Client.AnalyzeFrameGridsWithModel(ctx, images, mimeType, prompt, model)` send one or more contact-sheet images inline (`InlineData`) with `MediaResolutionHigh` and configured thinking (`HIGH` default, overridable per call via `gemini.WithThinkingLevel`), excluding `Thought` parts from the returned text.
  - `(w *Worker) AnalyzeVideoIntervalWithFrameGrids(ctx, videoPath, start, end, prompt, model, opts)` combines `GenerateFrameGrids`, frame-grid reading prompt instructions, and `(*gemini.Client).AnalyzeFrameGridsWithModel`.
  - `HandleActivityReviewTask` (`activity_review.go` / `activity_review_retry.go`) uses `AnalyzeVideoIntervalWithFrameGrids` (`FormatSecondsBadge: true`, `ThinkingLevel` from `GEMINI_THINKING_ACTIVITY_REVIEW`, default `"LOW"`, `gemini-helium`) for each 30s sliding window when `probeVideoDuration` succeeds on the downloaded merged video, skipping `UploadVideo` and avoiding Gemini gateway HTTP 504 `DEADLINE_EXCEEDED` timeouts on concurrent `VideoMetadata` calls (lazily uploading and falling back to `AnalyzeSegmentWithModel` only if local probing/extraction fails). Every `activity:review` path — Batch (`SubmitFrameGridsBatch` / `AnalyzeFrameGridsBatch`), Sync (`AnalyzePreparedFrameGrids` / `AnalyzeSegmentWithModel*`), and legacy — attaches `video_analysis.BuildMovementObservationsSchema(video_analysis.ActivityReviewMaxTimestampSecs)` (`86400.0`) and `video_analysis.ActivityReviewMaxOutputTokens` (`8192`). On an attempt-1 `parse` error, `activity_review_retry.go` logs detailed `activity.Decode` diagnostics plus a UTF-8-safe `raw_snippet` (`200` runes) and allows 1 synchronous retry (`activityReviewMaxParseAttempts = 2`, `activityReviewParseRetryDelay = 1s`) before finalizing the window as failed (`partial`). For future cost reduction via multi-chunk Frame-Grid batching (Option 2: Batch-2 windows), see [`live-activity-feedback.md`](live-activity-feedback.md#review-lifecycle).
  - Both `HandleSessionDebugReanalysisTask` and `HandleChunkDebugReanalysisTask` may retain the downloaded local `.mp4` for the duration of the task and analyze eligible segments/chunks via `AnalyzeVideoIntervalWithFrameGrids` (with fallback to `AnalyzeSegmentWithModel` if a local video file is unavailable, the interval is too long, or FFmpeg cannot decode it). The worker's temp dir is memory-backed on Cloud Run, so a copy is kept only while it fits `maxRetainedReanalysisMediaBytes = 1 GiB`, a budget shared by all concurrent runs (`keepLocalForFrameGrids` / `retainReanalysisMedia`). A copy that does not fit is deleted right after upload or duration probe, and that run uses VideoMetadata. Clean up with `defer file.removeLocal()` (deletes the file and returns the budget), never a bare `os.Remove(file.LocalPath)`. A chunk run on a session video that reuses a cached Files object has no local media and deliberately uses VideoMetadata, avoiding a second download of the whole session video.
  - The analysis mode (`debugAnalysisModeFrameGrid = "frame-grid-v2"` or `debugAnalysisModeVideo = "video"`) is part of the reuse identity in `sessionDebugSegmentCacheKey(model, mode, start, end, prompt)` and `chunkDebugPromptHash(prompt, mode)`. The v2 key excludes cached grids sampled between badge times. `reuse_previous` accepts a completed candidate of either current mode and keeps that candidate's own `prompt_hash`.

## Gemini Structured Output (response_schema) Rules (2026-12-07)
Apply these invariants whenever authoring or modifying `genai.Schema` (`ResponseSchema` / `ResponseJsonSchema`) definitions or callers (established after the 400 `INVALID_ARGUMENT` and `WOD-20261207-01M97QHGW69XGT4VGAJ33ZEMKM` repetition-collapse incidents):

- **Never put `""` in `Enum`:** Gemini rejects empty enum strings with `400 INVALID_ARGUMENT`. For optional/empty-equivalent enum fields (`target_person.frame_region`, `capture_assessment.issue`), list only non-empty values and set `Nullable: genai.Ptr(true)` (plus matching prompt wording for `null`).
- **Always set matching, independent `Required` and `PropertyOrdering` on every `TypeObject`:** Go `map[string]*genai.Schema` keys serialize alphabetically on the wire. If `Required` or `PropertyOrdering` is missing and prompt examples put a late-alphabet key first (e.g., `version` or `matched_cues`), constrained decoding can let the model skip earlier properties, jump straight to the trailing property, suppress `,`, and trap the model into closing the object early (`invalid_observations`) or repeating tokens until max output length. Keep `Required` and `PropertyOrdering` 1-to-1 with `Properties` (cloning slices via `cloneSchemaKeys` in `api/internal/modules/video_analysis/schema.go`) and aligned with prompt key order.
- **Never emit constant version numbers via LLM schema; always bound numerics:** Constant persistence fields such as `movement_observations.version` (`1`) belong in storage/API contracts (`activity.Observations`), not `BuildChunkResponseSchema` / `BuildMovementObservationsSchema` (`schema.go`) or `MovementObservationPrompt`. `activity.Decode` defaults an omitted `"version"` field to `activity.Version` (`1`) while rejecting explicit non-`1` versions (`0`, `2`, etc.) with cause-specific error details (`invalid interval`, `malformed json`, `invalid version field`, `missing required arrays`, `unsupported version`). Set explicit `Minimum` and `Maximum` (`*Minimum <= *Maximum`) on every `TypeInteger` and `TypeNumber` schema field (`set_duration_s`, `rep_count`, `avg_cadence_s`, `confidence`, `t`, `box_2d[]`, `start_secs`, `end_secs`), using `ChunkMaxTimestampSecs` (`600.0`) for chunk-local outputs and `ActivityReviewMaxTimestampSecs` (`86400.0`) for absolute-media `activity:review` outputs.
- **Always bound `MaxOutputTokens` and reject `FinishReasonMaxTokens`:** Remember Gemini 4 counts thinking tokens plus candidate tokens together against `MaxOutputTokens`. Attach `gemini.WithMaxOutputTokens(ctx, video_analysis.ChunkMaxOutputTokens)` (`4096`) to LOW-thinking chunk calls (`AnalyzeChunkVideo`, `analyzeChunkInline`) where normal ~2K p95 totals fit safely under `4096`, and `video_analysis.ActivityReviewMaxOutputTokens` (`8192`) to `activity:review` Batch/Sync/legacy calls. `AnalyzeHighlightAgentic` (`highlight:agentic`) fixes `ThinkingLevel: MEDIUM` and passes `gemini.HighlightAgenticMaxOutputTokens` (`12288`) via `StreamComparisonOptions.MaxOutputTokens` (preventing runaway thinking loops on ambiguous clips, with `FinishReason == "MAX_TOKENS"` surfaced by `generateAgenticHighlight` as a non-retried failure reason). For `HandleChunkDebugReanalysisTask` (which runs `AnalyzeFrameGridsWithModel` / `AnalyzeSegmentWithModel` at `ThinkingLevel: HIGH`), leave `frontier4` (`ModelCarbon4`/`ModelNeon4`) uncapped by context override so it keeps `frontier4MaxOutputTokens` (`32768`), and cap non-frontier4 models (e.g. `ModelHelium`) at `chunkDebugMaxOutputTokens` (`16384`). `gemini.generateContent` rejects `FinishReasonMaxTokens` whenever `frontier4`, `ResponseSchema`, or positive `MaxOutputTokens` is active, and `gemini.parseBatchInlinedResponse` rejects `FinishReasonMaxTokens` on all models.
- **Parse structured chunk responses strictly:** Call `video_analysis.ParseChunkResponseStrict` at all structured chunk worker call sites (`processChunkAnalysis`, `analyzeChunkInline`, `HandleChunkDebugReanalysisTask`) so truncated or malformed structured JSON outputs (`{...`, `[...`, `null`, or single/multi-line json fences) return `ErrMalformedStructuredChunkResponse` for retry rather than falling back to legacy plain-text extraction and persisting raw JSON into `chunk_analysis_results.output`, Pass 1 segments, and hardsub SRTs.
- **Keep schema invariant specs updated:** Recursive checks in `api/internal/modules/video_analysis/schema_test.go` verify zero empty enum entries, exact `Required`/`PropertyOrdering` parity with `Properties` without backing-array aliasing, `structuredChunkResponse` reflection parity, and valid `Minimum`/`Maximum` bounds across every `ChunkAnalysisOptions` combination.
