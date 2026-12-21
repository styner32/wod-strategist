# Database Connection Budget & History Batching

## Cloud SQL connection budget (`db-f1-micro`)
- `wod-strategist-db-dev` runs on `db-f1-micro` (`max_connections = 25`, `superuser_reserved_connections = 3` → `~22` non-superuser connections).
- Total application connection budget stays capped at **`18`** (`DefaultMaxOpenConns = 18` in `api/internal/db/db.go`):
  - Cloud Run API (`google_cloud_run_v2_service.api`): `scaling.max_instance_count = 2` (`--max-instances=2` in `api/Makefile`) × `DB_MAX_OPEN_CONNS = "5"` = `10` max open connections (reduced from `DefaultServerMaxOpenConns = 6` for the Cloud Tasks pilot; verify `wait_count_delta` / `wait_duration_delta_ms` in pool stats before turning on routing).
  - Cloud Run Worker Pool (`google_cloud_run_v2_worker_pool.worker`): `scaling.manual_instance_count = 1` × `DefaultWorkerMaxOpenConns = 6` (`DB_MAX_OPEN_CONNS`) = `6` max open connections.
  - All six queues share `google_cloud_run_v2_service.worker_http` with `scaling.min_instance_count = 0`, `scaling.max_instance_count = 1`, `max_instance_request_concurrency = 2` and `DB_MAX_OPEN_CONNS = "2"`. Each queue has `max_concurrent_dispatches = 1`. Check pool wait metrics alongside `status=db_busy` and `retry_count` for [chunk preparation](recording-media-preparation.md#cloud-tasks-for-chunk-preparation).
  - Idle pool sizing: `DefaultMaxIdleConns = 2` (`DB_MAX_IDLE_CONNS`, `worker_http` uses `"1"`), `DefaultConnMaxIdleTime = 30s`, `DefaultConnMaxLifetime = 30m`.
- Never increase `DefaultServerMaxOpenConns`, `DefaultWorkerMaxOpenConns`, or Cloud Run `max_instance_count` unless the Cloud SQL tier (`max_connections`) is upgraded first and `max_instances × DB_MAX_OPEN_CONNS + worker_instances × DB_MAX_OPEN_CONNS + worker_http_max_instances × worker_http_db_conns <= usable_slots - 4`.

## Lock & external I/O rules
- Keep GCS RPCs, Gemini API calls, Cloud Tasks `CreateTask` and `GetTask` RPCs, and FFmpeg work outside `db.WithSessionAutomaticWork` and transactions holding `SELECT id FROM profiles WHERE id = ? FOR UPDATE`.
- `profiles FOR UPDATE` serializes per-profile mutations across `/chunk-complete`, `/merge-chunks`, `/activity-review/resume`, archive/unarchive, and worker `DispatchRecordingMedia`. Keep those transactions to pure SQL reads/writes (`< 20ms`).
- Initial `enqueueActivityReview`, delayed batch polls (`enqueueActivityReviewBatchPoll`), and `ResumeActivityReview` reserve `run_seq` / `queued_at` / `batch_poll_seq` in a short TX, commit, call `Enqueue` (`CreateTask`) outside any DB TX (bypassing `sessionWorkQueue` via `recordingBaseQueue`), and record the outcome in a second short TX guarded by `RunSeq` / `BatchPollSeq`.

## `GET /api/v1/history` payload & N+1 constraints
- `historyOmittedAnalysisColumns` in `api/internal/controllers/history_handlers.go` omits `sensor_timeline`, `agentic_highlight_analysis`, and `injury_output_alt` to avoid large TOAST reads on list loads, and clears `WorkoutProgress` to `nil` after deriving `InputStatus`.
- **Do NOT omit `sensor_processing`** in `GetHistory`: `normalizeHighlightResultsForResponseWithSchema` (`evaluateSensorSummaryFreshness`) reads `AnalysisResult.SensorProcessing` (`request_id`, `target_generation`, `calculation_inputs`) to validate `SensorSummary`.
- `GetHistory` embeds completed `highlights` (`status = 'COMPLETED'`, ordered `created_at DESC`) and compact `activity_summary` (`reviews: []`; `chunk_analysis_results` batch query MUST select `exercise_type` so `activity.Build` labels `Unassessed` gaps accurately).
- Mobile `HistoryList` passes `item.highlights` to `useHighlightResults` and `item.activity_summary` to `ActivitySummaryCard` to avoid per-card mount requests (`20 × 2 = 40` fan-out), falling back to per-session endpoints only when those fields are `undefined` or non-terminal (`provisional` / `queued` / `running`).
