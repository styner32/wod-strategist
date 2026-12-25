# Repository Instructions

## Working principles
- Plan explicitly before modifying code.
- Prefer small, reviewable diffs.
- Follow existing project patterns before introducing new abstractions.
- Documented rules (this file and scoped `AGENTS.md` files) override patterns in nearby code. Code that contradicts a rule is not precedent; follow the rule.
- Avoid unrelated refactors.
- Do not rename unrelated symbols or reformat unrelated files.
- Reuse existing helpers, clients, and package boundaries.

## Live verification & deployment
- Backend and worker changes that need live verification target the deployed dev Cloud Run environment via `make test-live`. Deploy affected dev targets first (`worker_http` — plus media Cloud Run Jobs when merge/prepare-analysis job code changes — for worker/pipeline changes, `api` for server changes, `terraform -chdir=infra apply` for env/config changes), then hand off the `make test-live` command to the user to run manually. Only local-only CLI edits under `api/cmd/live-replay/` skip Cloud Run redeployment.
- **User-executed live replay:** `make test-live` / `make live-test` / `go run ./cmd/live-replay run` incurs real paid AI API costs. Do **NOT** execute it autonomously; wait for the user to run it and share the `session_id` (or explicitly instruct you to run it in the current request) before auditing `token_usages` and Cloud Logging.
- When changing media merge/trim rules in `api/internal/worker/merge_chunks.go`, update `api/cmd/live-replay/validate.go` in the same change so `make test-live` stays in sync.

## Commit protection
- Run `make install-hooks` once per clone to enable `.githooks/pre-commit` (requires Node.js). The Git config is shared with linked worktrees; each checkout needs these hook files.
- The hook blocks known private agent settings, MCP configs, credentials, and history paths in the commit index. The path list is in `scripts/check-private-files.cjs`; shared rules and templates remain allowed.
- GUI Git clients (Cursor commit UI) often omit interactive-shell PATH. `.githooks/pre-commit` loads `NVM_DIR` / `~/.nvm/nvm.sh` (then common Homebrew node paths) before failing closed.
- This is a local path check, not secret-content scanning; hooks can be bypassed. Installation refuses to hide existing hooks.

## Output requirements
- When running `gcloud` commands (via MCP or otherwise), always show the exact command in the response.
- When finishing a task, report:
  - files changed
  - tests added or updated
  - commands run
  - risks or follow-up work

## Session ID format
- **Current:** `{TYPE}-YYYYMMDD-{ULID}` (`TYPE`: `WOD`, `WARMUP`, `ACCESSORY`, `COOLDOWN`) (e.g., `WOD-20260407-01JQXYZ3K4M5N6P7Q8R9ABCDEF`)
- **Generation:** Client-side using the `ulid` npm package.
- **Backward compatibility:** Must always handle the old format (`P{id}-WOD-YYYY-MM-DD-HH-MM`).

## GCS storage layout
- **Permanent session assets:** `videos/{profileId}/{sessionId}/{filename}` (no lifecycle expiry; `merged.mp4`, `hardsubbed.mp4`, `hl_*`, `sensor_telemetry*`, `apple_ai_*`, `environment_*`, `h10_memory_*`, `tracking/*`, non-chunk uploads).
- **Ephemeral recording/media intermediates:** `tmp/{profileId}/{sessionId}/` (7-day GCS Lifecycle auto-delete via `matches_prefix = ["tmp/"]`; `chunk_*.{mp4,mov}`, `derived/chunks/*`, `derived/merge/*`, `derived/analysis/*`).
- **Backward compatibility:** Validators accept both `tmp/{pid}/{sid}/` and legacy `videos/{pid}/{sid}/`.
- **API `profile_id` requirements:**
  - Must be included in JSON body for `POST /upload-url`, `POST /chunk-complete`, `POST /merge-chunks`.
  - Must be included as a query parameter for `GET /video-download/:session_id`.

## Scope control
Never do these unless explicitly requested:
- broad refactors
- changing schema or migrations outside the requested task
- changing dependency versions
- modifying CI/linter/tooling config
- adding new generic frameworks, helper layers, or policy engines

## 🚫 CRITICAL CONSTRAINTS
- **NEVER** embed the `profile_id` directly inside the Session ID string — use it only as a GCS path prefix.
- **NEVER** place permanent assets under `tmp/` and **NEVER** add any top-level prefix other than `videos/{pid}/{sid}/` (permanent) and `tmp/{pid}/{sid}/` (7-day ephemeral recording chunks and `derived/*` intermediates).
- **NEVER** write Go tests in `api/` as `func TestXxx(t *testing.T)`. Use Ginkgo/Gomega specs; only the `RunSpecs` runner in `*_suite_test.go` is allowed. See [api/AGENTS.md](api/AGENTS.md#testing-philosophy).
- **NEVER** run `make test-live`, `make live-test`, or `go run ./cmd/live-replay run` autonomously (it incurs real paid AI API costs). Always let the user execute live replay manually unless explicitly instructed to run it in the current request.
- **NEVER** run `make -C api deploy-worker` or `gcloud beta run worker-pools deploy`. The legacy `wod-strategist-worker-dev` Cloud Run Worker Pool is retired under Zero-Redis; `worker-pools deploy` silently recreates a missing pool with empty env vars and `manualInstanceCount=1`, causing a 2-second crash loop and runaway instance-based billing.

## Scoped rules
- [api/AGENTS.md](api/AGENTS.md) — Backend Go rules (testing, migrations, error handling, video analysis)
- [app/AGENTS.md](app/AGENTS.md) — Frontend React Native rules (Android perf, BLE, pose detection, i18n)

## Documentation scope
- [docs/documentation-review.md](docs/documentation-review.md) records the documentation reconciliation and remaining decisions.
- `docs/agent-memory/` describes current implementation and constraints; `docs/video-analysis-improvement/` describes target work, with a dated baseline in `01-current-pipeline.md`.
- `.agents/skills/` contains installed agent skills (such as `find-skills` and `security-audit`). Skill files are reference guidance and workflows, not repository architecture or an instruction to add dependencies, repository interfaces, or CI. Apply the scoped repository rules when using those examples.
- `.jules/sentinel.md` is a historical incident journal; its old API-key and path-sanitization notes do not override current auth or validation code.

## Project memory docs
When introducing a new integration, architectural pattern, non-obvious gotcha, or platform-specific workaround, create or update a memory doc in [docs/agent-memory/](docs/agent-memory/). Each doc should be concise and rule-oriented — include exact param names, default values, schema columns, and constraints that a future agent would need to make correct edits.

Consult these when working on the relevant domain:
- [docs/agent-memory/backend-testing.md](docs/agent-memory/backend-testing.md) — Test tiers (pure vs I/O), controller and worker integration patterns, helpers
- [docs/agent-memory/migrations.md](docs/agent-memory/migrations.md) — `golang-migrate` workflow, authoring rules
- [docs/agent-memory/video-analysis.md](docs/agent-memory/video-analysis.md) — Two-pass architecture, anti-hallucination rules
- [docs/agent-memory/storage-and-session-format.md](docs/agent-memory/storage-and-session-format.md) — GCS layout details, backward compatibility
- [docs/agent-memory/mobile-runtime.md](docs/agent-memory/mobile-runtime.md) — Android performance flags, BLE heart rate, i18n
- [docs/agent-memory/auth.md](docs/agent-memory/auth.md) — JWT auth, ownership model, account deletion, hardening TODO
- [docs/agent-memory/go-conventions.md](docs/agent-memory/go-conventions.md) — Interface rules, testing philosophy, function signatures
- [docs/agent-memory/web-media-playback.md](docs/agent-memory/web-media-playback.md) — `<video>` seek-loop gotcha, convergence rules for media event handlers
- [docs/agent-memory/movement-catalog.md](docs/agent-memory/movement-catalog.md) — Static movement catalog touchpoints and dynamic Web catalog TODO
- [docs/agent-memory/live-replay.md](docs/agent-memory/live-replay.md) — Live dev replay (`make test-live`) workflow, fixture preparation, validation contracts
- [train/README.md](train/README.md) and [docs/agent-memory/local-motion.md](docs/agent-memory/local-motion.md) — Local motion training. Start with `python3 train/run.py status`. Keep all private samples, annotations and models in ignored `train/data/`.
