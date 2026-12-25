# WOD Strategist - Backend API Rules

You are a Senior Go Backend Engineer. These rules apply to all code under the `api/` directory.

For detailed patterns see:
- [../docs/agent-memory/go-conventions.md](../docs/agent-memory/go-conventions.md)
- [../docs/agent-memory/backend-testing.md](../docs/agent-memory/backend-testing.md)
- [../docs/agent-memory/migrations.md](../docs/agent-memory/migrations.md)
- [../docs/agent-memory/video-analysis.md](../docs/agent-memory/video-analysis.md)
- [../docs/agent-memory/storage-and-session-format.md](../docs/agent-memory/storage-and-session-format.md)
- [../docs/agent-memory/live-replay.md](../docs/agent-memory/live-replay.md)

## Architecture direction (apply when writing or touching code)
* **Schema lives in migrations, not gorm tags.** `NOT NULL`, defaults, `UNIQUE`, FKs, and indexes go in `.up.sql`. Gorm structs are Go-side row shapes only. See [migrations.md](../docs/agent-memory/migrations.md#schema-authority--migrations-not-struct-tags).
* **Split handler files by domain.** `handlers.go` is legacy and should not grow. New endpoints get their own file (`session_handlers.go`, etc.). Pull existing handlers out when touched.
* **No repository pattern.** Handlers call `ctl.db` directly. Existing `*Repository` interfaces are being removed; don't add new ones.
* **One `Describe` per route or function**, named after the route or function under test (`Describe("POST /api/v1/sessions")`, `Describe("detectWODStart")`). No omnibus `Describe` blocks or flat `It`-only files.
* **Use factories in `testhelpers/factory.go`** (`CreateUser`, `CreateProfile`, ...) for test setup. No inline `dbConn.Create(&db.Foo{...})`.
* **Code readability:** Format long struct literals and embedded JSON strings across multiple lines (indented raw strings `` `...` ``), decompose multi-stage functions into small focused helpers, and restrict defensive string/number normalization to external boundaries (AI responses, user input) rather than internal typed constants.

## Testing Philosophy
* **Framework:** Every test is a Ginkgo spec (`Describe` / `It`, or `DescribeTable` + `Entry` for table-driven cases) with Gomega assertions (`Expect(...)`), including pure-function unit tests. The only `func TestXxx(t *testing.T)` allowed is the `RunSpecs` suite runner in `*_suite_test.go`; `Benchmark...` functions are the only other exception.
* **Existing `testing.T` tests are violations, not precedent.** Some test files still use `func TestXxx(t *testing.T)`. When adding or changing a test in such a file, convert that file to Ginkgo in the same change. This is in scope, not an unrelated refactor (same rule as pulling handlers out of `handlers.go`). Never append another `TestXxx` or mix both styles in one file.
* **Running specs:** From `api/`: `go test ./internal/<pkg> -count=1 -ginkgo.focus='<Describe text>'` (add `-p 1` for multiple packages). A package's `BeforeSuite` may need PostgreSQL/Redis even when the focused spec is pure. If the suite cannot run locally, report that the tests were not run. Never rewrite a test as `testing.T` to get a run that skips the suite.
* **Package Init:** Add a `*_suite_test.go` file with `RunSpecs(...)` when adding tests to a new package.
* **Mocking:** Do **NOT** create `fake*` structs for interfaces (e.g., `fakeStorage`). Use real clients backed by `api/internal/testhelpers.MockTransport`.
* **Outbound HTTP unit tests:** Prefer `testhelpers.MockTransport` at the transport layer before falling back to ad-hoc servers.
* **Single-purpose `It` & pure/integration split:** Test **one behavior per `It`** (split multi-case specs into separate `It` blocks under `Context`, or use `DescribeTable` + `Entry` for pure/tabular cases). Keep pure-function `Describe` blocks at top level outside DB-backed containers so they do not trigger `InitDB()` / `CleanupDB`.
* **Share `*Worker` & `MockTransport` via `BeforeAll` + `Reset`:** In DB/HTTP integration `Describe` blocks, use `Ordered, ContinueOnFailure` with `BeforeAll` to initialize DB (`DeferCleanup(sqlDB.Close)`), `MockTransport`, clients, and `*Worker` once, and reset state in `BeforeEach` with `testhelpers.CleanupDB(conn)` + `transport.Reset()`. Do not recreate `InitDB()`, `NewMockTransport()`, or `&Worker{}` inside individual `It` blocks.
* **Multiline fixtures & helper reuse:** Format long struct literals and JSON fixtures across multiple lines; reuse existing package helpers (`mockGeminiTextSuccess`, `ptr`, `testhelpers.Create*`, Gomega `HaveValue`) and keep wire-parsing helpers scoped to the `Describe` that uses them.

```go
// ❌ Don't
func TestEscapeLikePattern(t *testing.T) {
	if got := escapeLikePattern("dead_lift"); got != `dead\_lift` {
		t.Errorf("got %q", got)
	}
}

// ✅ Do
var _ = Describe("escapeLikePattern", func() {
	DescribeTable("escapes LIKE wildcards",
		func(input, want string) {
			Expect(escapeLikePattern(input)).To(Equal(want))
		},
		Entry("percent", "50% snatch", `50\% snatch`),
		Entry("underscore", "dead_lift", `dead\_lift`),
	)
})
```

## Worker Task Integration Testing (`internal/worker/*_test.go`)
Follow the **4-layer real-client strategy** (see [backend-testing.md](../docs/agent-memory/backend-testing.md)):
1. **Database:** Use real PostgreSQL (`wod_test`) via `testhelpers.InitDB()` once in `BeforeSuite` or `Ordered` `BeforeAll` (`DeferCleanup(sqlDB.Close)`), and truncate via `CleanupDB` in `BeforeEach`.
2. **Gemini API:** Use real client + shared `MockTransport` reset via `transport.Reset()` in `BeforeEach` (verify the upload/poll/generation/cleanup behavior of the specific path, not a universal request count).
3. **GCS Storage:** Use real client + `testhelpers.NewStorageClient` and `MockGCS*` helpers.
4. **Queue:** Use real asynq client (Redis DB 15) + `QueueInspector`.
* *Note: Wrap ffmpeg-dependent tests with `if !hasFfmpeg() { Skip(...) }`.*

## Live Verification & Deployment
* **Deploy dev targets, hand off `make test-live` to the user:** `make test-live` targets the deployed dev environment (`LIVE_TEST_API_URL`, profile 10) and incurs real Gemini/OpenAI API costs. After changing `api/` server or worker code, run local tests, deploy affected dev targets (`make -C api update-image-worker` and `deploy-worker-http` for worker/pipeline changes — plus updating `wod-strategist-media-merge-dev` / `wod-strategist-media-prepare-analysis-dev` Cloud Run Jobs when merge or prepare-analysis job code changes; `update-image-api` and `deploy-api` for API server changes; `terraform -chdir=infra apply` for env/variable changes), and hand off the exact `make test-live` command for the user to execute manually. Local unit tests (`go test ./cmd/live-replay -count=1`) and `make -C api test-live-list` remain free and safe to run.
* **Keep `live-replay` validator in sync:** Whenever `merge_chunks.go` changes concat/trimming tolerances (e.g., leading black-flash trim bounds), update `api/cmd/live-replay/validate.go` and `validate_test.go` in the same change.
* **Post-run telemetry check (after user runs live replay):** `make test-live` always creates `workout_type: "wod"` sessions and verifies completion/integrity, not which AI model/provider ran. Once the user runs live replay and shares the `session_id`, audit `token_usages` and Cloud Run logs (`worker_http` and media Cloud Run Jobs) for actual model usage and fallback warnings; `warmup`-only switches require either a temporary override or a real `WARMUP` session.

## Database Migrations
* Use `golang-migrate`. Files live in `internal/db/migrations/`, named `000NNN_description.{up,down}.sql`.
* Commands (from `api/`): `make migrate-create NAME=...`, `make migrate-up`, `make migrate-down`, `make migrate-up-remote`, `make migrate-test-redo`.
* When adding or modifying a column, always create a matching migration pair. Use `ALTER TABLE ... ADD COLUMN ... DEFAULT`; `down.sql` must use `DROP COLUMN IF EXISTS`.

## Video Analysis Architecture (Two-Pass)
* **Pass 1 (Indexing):** Prefer verified `media_start_secs` and `media_end_secs` from `chunk_analysis_results`. Never apply capture-clock `start_secs`/`end_secs` to merged media. If no usable verified segments remain, fallback to `IndexVideo` with strict video duration constraints.
* **Pass 2 (Deep Analysis):** Analyze segments independently using `VideoMetadata` (Start/End offset) to prevent hallucination. Exception: owner-requested chunk/session **reanalysis** may analyze an interval as timestamped frame-grid contact sheets (`AnalyzeVideoIntervalWithFrameGrids`) only when local media exists and the interval keeps at least `minReanalysisFrameGridFPS` (2 FPS); otherwise it uses `VideoMetadata`. The production two-pass pipeline always uses `VideoMetadata`. See [video-analysis.md](../docs/agent-memory/video-analysis.md#frame-grid-contact-sheet-reanalysis-2026-10-19).
* **File Lifecycle:** Two-pass analysis uploads once and reuses the file URI. Current success paths retain file metadata for reuse; explicit cleanup is not guaranteed on every success/injury path. Follow the current lifecycle and remaining COST-07 work in [video-analysis.md](../docs/agent-memory/video-analysis.md#file-lifecycle).
* **Structured Chunk Output (`response_schema`):** Never include `""` in `genai.Schema.Enum` (use `Nullable: genai.Ptr(true)`), keep `Required` and `PropertyOrdering` 1-to-1 with `Properties` (without sharing slice backing arrays) on every object, bound every integer/number with `Minimum`/`Maximum`, omit constant `"version"` fields from LLM schemas, cap LOW-thinking chunk output with `gemini.WithMaxOutputTokens(..., video_analysis.ChunkMaxOutputTokens)` (`4096`) and non-frontier4 HIGH-thinking chunk debug reanalysis with `chunkDebugMaxOutputTokens` (`16384`; `frontier4` keeps `32768`), and parse structured chunk responses with `video_analysis.ParseChunkResponseStrict`. See [video-analysis.md](../docs/agent-memory/video-analysis.md#gemini-structured-output-response_schema-rules-2026-12-07).

## Error Handling & Initialization
* Validate runtime environment variables in `internal/config` during startup, NOT lazily.
* Return `error` values in `internal/` packages. Process termination (`panic` / `os.Exit`) belongs only in `cmd/server` and `cmd/worker`.

## 🚫 CRITICAL CONSTRAINTS (Never do these)
* **NEVER use `db.AutoMigrate()`**. All schema changes must go through versioned `golang-migrate` SQL files (`up.sql`/`down.sql`).
* **NEVER** drop columns without `IF EXISTS` in `down.sql`. Use `ALTER TABLE ... ADD COLUMN ... DEFAULT` to protect existing rows.
* **NEVER** use the Gemini `CachedContent` API with `VideoMetadata` (they are incompatible). Use the Files API upload as the cache layer.
* **NEVER** write `func TestXxx(t *testing.T)` test functions. Write Ginkgo specs with Gomega `Expect`. The only exceptions are the `RunSpecs` suite runner in `*_suite_test.go` and `Benchmark...` functions.
* **NEVER** run `make test-live`, `make live-test`, or `go run ./cmd/live-replay run` autonomously without an explicit per-request instruction from the user (paid AI API calls). Hand off the command to the user instead.
* **NEVER** run `make -C api deploy-worker` or `gcloud beta run worker-pools deploy`. The legacy Asynq Worker Pool (`wod-strategist-worker-dev`) is retired under Zero-Redis; running `worker-pools deploy` recreates an unconfigured crash-looping pool.
