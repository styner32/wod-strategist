---
name: live-verification
description: >-
  Run end-to-end live verification after backend, worker, or infrastructure
  changes by deploying affected dev Cloud Run services, executing make test-live,
  and auditing token_usages and Cloud Logging for actual provider routing and
  fallback warnings. Use whenever backend/worker changes must be verified live.
---

# Live Verification Workflow

Follow these steps whenever `api/` server/worker code or `infra/` runtime configuration changes and requires live dev verification (`make test-live`). See also [live-replay.md](../../../docs/agent-memory/live-replay.md).

## 1. Local Pre-Checks
- Run local Go tests (with DB/Redis where available): `cd api && go test -p 1 ./...`
- If `infra/` changed, run `terraform -chdir=infra validate && terraform -chdir=infra plan`.
- If `api/internal/worker/merge_chunks.go` trim/concat bounds changed, confirm `api/cmd/live-replay/validate.go` and `validate_test.go` are updated and run `cd api && go test -race ./cmd/live-replay -count=1`.

## 2. Deploy Affected Dev Targets Before `make test-live`
- **Worker / Pipeline changes (`api/internal/worker/`, `api/cmd/worker/`, `api/internal/openai/`, etc.)**:
  Deploy **both** worker targets because `activity:review` runs on `worker_http` via Cloud Tasks while chunk/merge tasks run on `worker`:
  - `make -C api update-image-worker`
  - `make -C api deploy-worker`
  - `make -C api deploy-worker-http` (requires `WORKER_HTTP_SERVICE_NAME`)
- **API Server changes (`api/cmd/server/`, handlers, etc.)**:
  - `make -C api update-image-api`
  - `make -C api deploy-api`
- **Terraform env/secret/config changes (`infra/*.tf`, `terraform.tfvars`)**:
  - `terraform -chdir=infra apply`
- *(Skip Cloud Run redeploy only when exclusively modifying the local `api/cmd/live-replay/` client itself.)*

## 3. Execute `make test-live`
- Check prepared fixtures with `make test-live-list` (e.g., `grace` ~5m, `diane` ~7m).
- Ensure `api/.env.live.local` has valid `LIVE_TEST_API_URL` and credentials for profile 10, and `ffmpeg`/`ffprobe` are installed.
- Note that `make test-live` always creates `workout_type: "wod"` sessions (`WOD-...`):
  - If verifying `chunk:analysis:warmup`-only routing via `make test-live`, either temporarily set `openai_frame_grid_tasks` to include `chunk:analysis` during the test and revert afterward, or verify `chunk:analysis:warmup` with a real `WARMUP` session in the app.
- Run: `make test-live WOD=grace`

## 4. Audit Provider Usage, Fallbacks & Logs (Mandatory)
- `make test-live` only checks pipeline completion and data integrity; inspect telemetry by `session_id` after completion:
  1. **Cloud SQL (`token_usages`)**: verify `task_type`, `model`, token counts, and absence of unexpected `*:fallback-primary` rows.
  2. **Cloud Logging (`worker`, `worker_http`)**: check for `severity >= WARNING` or `"falling back"` / schema `400` errors around the run timestamp.
  3. **Output Quality**: inspect `activity_summary`, `analysis_results`, `target_cues` (`box_2d`), and `api/tmp/live-replay/runs/{session_id}/report.json`.
