---
name: live-verification
description: >-
  Prepare dev Cloud Run deployments for user-executed make test-live verification
  after backend, worker, or infrastructure changes, and audit token_usages and
  Cloud Logging for actual provider routing and fallback warnings after the user
  runs the live replay. Never run make test-live autonomously.
---

# Live Verification Workflow

Follow these steps whenever `api/` server/worker code or `infra/` runtime configuration changes and requires live dev verification (`make test-live`). See also [live-replay.md](../../../docs/agent-memory/live-replay.md).

> **Cost Guardrail:** `make test-live` / `make live-test` / `go run ./cmd/live-replay run` triggers real paid Gemini/OpenAI API calls and persists profile-10 records. **NEVER execute it autonomously.** Always prepare/deploy and let the user run it manually unless the user explicitly asks you to execute it in the current request.

## 1. Local Pre-Checks
- Run local Go tests (with DB/Redis where available): `cd api && go test -p 1 ./...`
- If `infra/` changed, run `terraform -chdir=infra validate && terraform -chdir=infra plan`.
- If `api/internal/worker/merge_chunks.go` trim/concat bounds changed, confirm `api/cmd/live-replay/validate.go` and `validate_test.go` are updated and run `cd api && go test -race ./cmd/live-replay -count=1`.

## 2. Deploy Affected Dev Targets Before User Runs `make test-live`
- **Worker / Pipeline changes (`api/internal/worker/`, `api/cmd/worker/`, `api/internal/openai/`, etc.)**:
  Deploy `worker_http` (all Cloud Tasks run on `worker_http` under Zero-Redis; update media Cloud Run Jobs if merge/prepare-analysis job code changed):
  - `make -C api update-image-worker`
  - `make -C api deploy-worker-http` (requires `WORKER_HTTP_SERVICE_NAME`)
  - If merge or prepare-analysis job code changed, refresh the Cloud Run Jobs (`wod-strategist-media-merge-dev`, `wod-strategist-media-prepare-analysis-dev`) with `worker:latest`.
  - **Do NOT run `make -C api deploy-worker` or `gcloud beta run worker-pools deploy`** — the legacy `wod-strategist-worker-dev` Worker Pool is retired and `worker-pools deploy` silently recreates an unconfigured crash-looping pool.
- **API Server changes (`api/cmd/server/`, handlers, etc.)**:
  - `make -C api update-image-api`
  - `make -C api deploy-api`
- **Terraform env/secret/config changes (`infra/*.tf`, `terraform.tfvars`)**:
  - `terraform -chdir=infra apply`
- *(Skip Cloud Run redeploy only when exclusively modifying the local `api/cmd/live-replay/` client itself.)*

## 3. Hand Off `make test-live` to the User (Do NOT Execute Autonomously)
- Free read-only inspection is allowed (`make -C api test-live-list`, `cd api && go test ./cmd/live-replay -count=1`).
- Report the deployed Cloud Run revision names and provide the exact command for the user to run when ready (e.g., `make -C api test-live WOD=grace`), along with any caveat:
  - `make test-live` always creates `workout_type: "wod"` sessions (`WOD-...`). To verify `chunk:analysis:warmup`-only routing, note whether a temporary `openai_frame_grid_tasks` override or a real `WARMUP` session in the app is needed.
- Stop and wait for the user to run the test and share the resulting `session_id` (unless the user explicitly instructed you to run `make test-live` in that turn).

## 4. Audit Provider Usage, Fallbacks & Logs (After User Runs `make test-live`)
- `make test-live` only checks pipeline completion and data integrity. Once the user completes the run and shares the `session_id` (or asks to inspect the latest run), audit telemetry by `session_id`:
  1. **Cloud SQL (`token_usages`)**: verify `task_type`, `model`, token counts, cached tokens, and absence of unexpected `*:fallback-primary` rows.
  2. **Cloud Logging (`worker_http`, media Cloud Run Jobs)**: check for `severity >= WARNING` or `"falling back"` / schema `400` errors around the run timestamp.
  3. **Output Quality**: inspect `activity_summary`, `analysis_results`, `target_cues` (`box_2d`), and `api/tmp/live-replay/runs/{session_id}/report.json`.
