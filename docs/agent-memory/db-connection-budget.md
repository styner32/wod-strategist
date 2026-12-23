# Database Connection Budget & History Batching

## Cloud SQL connection budget
- The default `db-g1-small` tier provides 50 connections, about 47 after PostgreSQL reserves 3. The smaller `db-f1-micro` tier provides 25, about 22 usable.
- To downsize, wait for the previous HTTP revision to drain, then set `cloud_sql_tier = "db-f1-micro"` in `terraform.tfvars` and apply during an idle period. The tier change can restart PostgreSQL.
- Steady-state application use is budgeted at **18** (API 10 + HTTP 4 + Jobs 4). Even the smaller tier leaves four connections for startup and shutdown overlap, migrations, and Data API.
  - The API has at most two instances with `DB_MAX_OPEN_CONNS = "5"` each. With `enable_redis_fallback = true`, the API pool drops to 3 per instance, leaving room for the Redis worker. With media Jobs provisioned the total is 6 API + 4 HTTP + 4 Redis + 4 Jobs = 18. With no Jobs the Redis worker uses 6 and the total is 16.
  - Each media Job (`media_merge` or `media_prepare_analysis`) has one connection and one task. The unique index on active `merge_job_slot` values (`state IN ('MERGING', 'PREPARING_ANALYSIS') AND merge_job_slot > 0`, `CHECK (merge_job_slot BETWEEN 0 AND 4)` via migration `000083`, `maxMergeJobSlots = 4`) shares four reserved or running slots across both Job types and executions (`4 × 1 = 4`).
  - All fourteen queues share `google_cloud_run_v2_service.worker_http`. Each revision scales from 0 to 2 instances with 2 vCPU, 8 GiB, 4 concurrent HTTP requests and `DB_MAX_OPEN_CONNS = "2"` per instance. Activity review and video analysis can each hold a full video in memory-backed `/tmp`.
  - Each worker has one live FFmpeg lane. `media_prepare_chunk`, `hardsub_generate` and `injury_analysis` each allow 2 concurrent deliveries. `pass2_segment` allows 5 to match the per-session window limit. The other ten queues, including `chunk_analysis`, each allow 4. The queues share 8 HTTP request slots at steady state. Compare pool waits against `status=db_busy` and `retry_count` by `task_type` and `task_id`.
  - `withTaskClaim` limits HTTP connection checkout to 2s. Keep the task context for queries and locks on the acquired connection. Use the original pool for later session checks and publication. During checkout pressure return `503` with `Retry-After: 30` and let Cloud Tasks redeliver the same task.
  - Cloud Scheduler `worker_recovery` calls `POST /internal/recover` on `worker_http` every minute with OIDC. Release the 2s `withTaskClaim` probe connection before processing. Saturation returns `503 db_busy` with `Retry-After: 30`. Overlapping calls on the same instance return `200 already_running`.
  - Run recovery domains sequentially. Divide the remaining 45s request budget among the remaining domains before each one starts. Release page reads and row locks before Cloud Tasks RPCs and propagate the domain deadline. Report failed or unfinished domains in `failed_domains` with HTTP 500. With `retry_count = 0`, the next scheduled pass handles outstanding work.
  - Idle pool sizing: `DefaultMaxIdleConns = 2` (`DB_MAX_IDLE_CONNS`, `worker_http` uses `"1"`), `DefaultConnMaxIdleTime = 30s`, `DefaultConnMaxLifetime = 30m`.
- Never increase `DefaultServerMaxOpenConns`, `DB_MAX_OPEN_CONNS`, `maxMergeJobSlots`, or Cloud Run `max_instance_count` unless `max_instances × DB_MAX_OPEN_CONNS + worker_http_max_instances × worker_http_db_conns + merge_slots × merge_job_db_conns + redis_worker_db_conns <= usable_slots - 4` (upgrade the Cloud SQL tier or `max_connections` first if exceeded).

## Database startup

- API and worker processes create one pool with `DisableAutomaticPing: true`. Use `PingContext` with a 30s total budget and 5s per attempt. Keep startup deadlines out of the DSN so later connections use the configured timeout.
- Retry transient failures, including pgx's `driver.ErrBadConn`, after 1s, 2s, then 4s until the budget expires. A zero `ConnectRetryBudget` gives CLI callers one attempt.
- Keep the HTTP worker's `/health` startup probe window above the DB budget. The 5s interval and 12 failures allow 60s for DB and client initialization.

## Lock & external I/O rules
- Keep GCS RPCs, Gemini API calls, Cloud Tasks `CreateTask` and `GetTask` RPCs, and FFmpeg work outside `db.WithSessionAutomaticWork` and transactions holding `SELECT id FROM profiles WHERE id = ? FOR UPDATE`.
- The final generation-conditional copy to `merged.mp4` serializes with archive. Read destination metadata before taking the lock and bound the combined metadata and copy work to 30 seconds. Pass the publication transaction through `sessionPublicationTransactionKey` to both session and lease checks in the storage transport. A second pool checkout here deadlocks a single-connection Job.
- `profiles FOR UPDATE` serializes per-profile mutations across `/chunk-complete`, `/merge-chunks`, `/activity-review/resume`, archive/unarchive, and worker `DispatchRecordingMedia`. Keep those transactions to pure SQL reads/writes (`< 20ms`).
- Initial `enqueueActivityReview`, delayed batch polls (`enqueueActivityReviewBatchPoll`), and `ResumeActivityReview` reserve `run_seq` / `queued_at` / `batch_poll_seq` in a short TX, commit, call `Enqueue` (`CreateTask`) outside any DB TX (bypassing `sessionWorkQueue` via `recordingBaseQueue`), and record the outcome in a second short TX guarded by `RunSeq` / `BatchPollSeq`.

## `GET /api/v1/history` payload & N+1 constraints
- `historyOmittedAnalysisColumns` in `api/internal/controllers/history_handlers.go` omits `sensor_timeline`, `agentic_highlight_analysis`, and `injury_output_alt` to avoid large TOAST reads on list loads, and clears `WorkoutProgress` to `nil` after deriving `InputStatus`.
- **Do NOT omit `sensor_processing`** in `GetHistory`: `normalizeHighlightResultsForResponseWithSchema` (`evaluateSensorSummaryFreshness`) reads `AnalysisResult.SensorProcessing` (`request_id`, `target_generation`, `calculation_inputs`) to validate `SensorSummary`.
- `GetHistory` embeds completed `highlights` (`status = 'COMPLETED'`, ordered `created_at DESC`) and compact `activity_summary` (`reviews: []`; `chunk_analysis_results` batch query MUST select `exercise_type` so `activity.Build` labels `Unassessed` gaps accurately).
- Mobile `HistoryList` passes `item.highlights` to `useHighlightResults` and `item.activity_summary` to `ActivitySummaryCard` to avoid per-card mount requests (`20 × 2 = 40` fan-out), falling back to per-session endpoints only when those fields are `undefined` or non-terminal (`provisional` / `queued` / `running`).
