# Backend Testing Memory

## Core testing philosophy
- Prefer real clients over interface-only fakes.
- Use `api/internal/testhelpers.MockTransport` for outbound HTTP tests.
- Reuse existing test harnesses and helpers before inventing new ones.
- Use factories in `testhelpers/factory.go` for entity setup
  (`CreateUser`, `CreateProfile`, ...). Don't inline `dbConn.Create(&db.Foo{...})`
  in tests — add a factory and call it.

**Why no `fake*` structs:** IDE "Go to Definition" lands on the interface, not the fake, which slows debugging. Fakes also drift from real client behavior silently (URI parsing, retries, encoding). Real client + `MockTransport` tests the actual code path.

**One exception:** faking a *stdlib* interface (e.g. `multipart.File`) is fine; faking internal clients/wrappers is not.

## Test tiers (what goes where)
- **Pure functions** (validators, sanitizers, parsers): table-driven
  Ginkgo/Gomega unit tests using `DescribeTable` + `Entry`, no DB/Redis/transport. See `handlers_test.go`. Mock-free unit
  tests of pure logic are encouraged — the "no mocks" rule bans *layer
  isolation via fakes*, not fast tests of pure code.
- **Running specs without a database**: Pure unit specs can be run directly without PostgreSQL or Redis by focusing on the spec:
  ```bash
  TEST_DATABASE_URL='postgres://x:x@127.0.0.1:1/nope_test?sslmode=disable&connect_timeout=2' go test ./internal/controllers -count=1 -ginkgo.focus='validation helpers'
  ```
  The controllers suite uses lazy database initialization (`ensureTestDB()` wrapped in `sync.Once`), so integration specs only connect to the database when executed. Specs that do not hit the database will succeed even when PostgreSQL is unreachable.
- **Everything with I/O**: sociable tests through the real entry point
  (router `ServeHTTP` / worker handler) per the 4-layer strategy below.

## Local test dependencies & setup
- PostgreSQL default: `localhost:5432/wod_test`
- Redis default: `localhost:6379`, DB 15
- Overrides: `TEST_DATABASE_URL`, `TEST_REDIS_URL`
- `testhelpers.LoadTestEnv()` resolves `api/.env.test` relative to its source file via `runtime.Caller(0)`, so `go test` picks up `TEST_DATABASE_URL` and `TEST_REDIS_URL` from any package depth without manual `POSTGRES_PORT` or `REDIS_PORT` env overrides.

Run from `api/`:
- `make migrate-test-up` — applies all pending migrations (also bootstraps a fresh test database).
- `make migrate-test-redo` — rolls back one **applied** migration, then applies pending migrations. Use it for deliberate latest-pair rollback/reapply testing, not bootstrap or the first application of a new pair.

See also: [migrations.md](migrations.md).

## Parallelism & isolation (load-bearing!)
- `make test` uses `go test -p 1` because ALL packages share one
  `wod_test` DB and Redis DB 15, and `CleanupDB` truncates every table.
- Never run two test invocations concurrently (IDE runners, second
  worktree) — they will corrupt each other's state.
- DB connections are **suite-scoped**: opened lazily on first integration test and closed in `AfterSuite` (`ensureWorkerTestDB()` / `EnsureWorkerTestDB()` in `api/internal/worker/worker_suite_test.go`, `ensureTestDB()` in `api/internal/controllers/`), cleaned with `CleanupDB` in `BeforeEach`. Do not call `testhelpers.InitDB()` directly or close the shared `sqlDB` pool inside individual test files — each `InitDB()` call opens a new GORM pool, and closing the shared pool breaks subsequent specs in the suite.

## Spec structure & readability
- **One `Describe` per function (or route) + pure/integration split:**
  - Group specs by function under test (`Describe("detectWODStart")`, `Describe("synthesizeWODWithProgress")`, etc.) so fixtures, wire parsers, and `BeforeEach` setup stay scoped to that function.
  - Use `Context` blocks for sub-scenarios (invalid input, boundary tolerance, upstream errors).
  - Keep pure-function `Describe` blocks (`trimWODSegments`, `decodeWODEvidenceList`) at top level outside DB-backed containers so they run without opening PostgreSQL or allocating a `MockTransport`.
- **One behavior per `It`:**
  - Do not bundle multiple independent cases (`Case 1`, `Case 2`, ...) inside a single `It`. Split each case into its own `It` (or `DescribeTable` + `Entry` for tabular pure cases).
- **Sharing `*Worker` and `MockTransport` across `It` specs:**
  - When multiple `It` blocks share a DB connection and Gemini client, put `Ordered, ContinueOnFailure` on the outer `Describe`, grab `conn = ensureWorkerTestDB()`, `transport := testhelpers.NewMockTransport()`, `newTestGeminiClient(transport)`, and `w := &Worker{...}` (or `NewWorker(...)`) once in `BeforeAll`, close only per-container clients such as `queueClient`/`inspector` in `AfterAll` (never `conn`), and wipe state in `BeforeEach`:
    ```go
    var _ = Describe("Feature group", Ordered, ContinueOnFailure, func() {
        var (
            conn      *gorm.DB
            transport *testhelpers.MockTransport
            w         *Worker
        )

        BeforeAll(func() {
            conn = ensureWorkerTestDB()
            transport = testhelpers.NewMockTransport()
            client := newTestGeminiClient(transport)
            w = &Worker{DB: conn, GeminiClient: client, logger: zap.NewNop()}
        })

        BeforeEach(func() {
            testhelpers.CleanupDB(conn)
            transport.Reset()
        })
    })
    ```
  - Because `http.Client` holds the `*MockTransport` pointer, `transport.Reset()` clears both `Expectations` and captured `requests` between specs without recreating `MockTransport`, `gemini.Client`, or `Worker` inside individual `It` blocks. (If a `BeforeEach` creates a fresh `*Worker`, share `client` from `BeforeAll` unless the spec needs a custom `RoundTripper` wrapper.)
  - Always pair `ContinueOnFailure` with `Ordered` when `Ordered` is used solely for `BeforeAll`; without it, a single failing `It` skips all remaining independent specs in the container.
- **Multiline structs & JSON fixtures:**
  - Format multi-field struct literals across multiple lines (one field per line) and JSON payloads/responses as indented multiline raw string literals (`` `...` ``) rather than cramped single-line strings.
- **Helper reuse & scoping:**
  - Reuse shared helpers in `api/internal/worker/worker_test_helpers_test.go` (`testGeminiBaseURL`, `newTestGeminiClient`, `mockGeminiFileUpload`, `mockGeminiFileDelete`, `mockGeminiGenerateContent`, `mockGeminiTextSuccess`, `ptr`, `testhelpers.Create*` factories, Gomega `HaveValue(...)`) instead of repeating client setup, upload chains, or nested `map[string]any{"candidates": ...}` boilerplate.
  - Keep request/wire parsing helpers scoped to the `Describe` that matches that wire shape (e.g., text-only `extractTextPrompt` inside `synthesizeWODWithProgress` vs `VideoMetadata`-asserting `parseWODStartWire` inside `detectWODStart`).

## Controller (route) tests

Integration tests for HTTP routes live in
`internal/controllers/handlers_integration_test.go`.

- **One `Describe` block per route**, named after the route
  (`Describe("POST /api/v1/sessions")`, `Describe("GET /api/v1/analysis/:session_id")`).
  Do not group multiple routes under an omnibus `Describe` like
  "Controller handlers" or "session_id handlers" — those are legacy.
- Setup inside `BeforeEach` uses factories from `testhelpers/`. Avoid
  inline `dbConn.Create(...)` for entities a factory exists for.
- Use the real `controllers.Controller` wired to the test DB
  (`config.DB = dbConn`) — no repository fakes. Requests go through
  `server.SetupRouter` + `router.ServeHTTP`, so middleware (auth,
  ownership) is exercised too.
- Never leave `FDescribe` / `FIt` / `FContext` in committed code; they
  cause Ginkgo to silently skip every non-focused spec in the file, and
  `go test` does **not** fail on focused specs — check the diff before
  committing.

## Worker integration testing
Worker handler tests in `internal/worker/*_test.go` follow a **4-layer real-client** strategy:
1. **Database** — real PostgreSQL test DB
2. **Gemini API** — real client + `MockTransport`
3. **GCS storage** — real client + `MockTransport`
4. **Queue** — real asynq client (Redis DB 15) + `QueueInspector`

Do not introduce:
- SQL mocking
- in-memory queue substitutes
- ad-hoc HTTP servers unless existing helpers cannot cover the case

## Layer 1 — Database
Lazy suite-scoped connections (`ensureTestDB()` in `controllers`, `ensureWorkerTestDB()` / `EnsureWorkerTestDB()` in `api/internal/worker/worker_suite_test.go`, closed in `AfterSuite`), with per-spec cleanup in `BeforeEach`:

```go
var dbConn *gorm.DB

BeforeAll(func() {
    dbConn = ensureWorkerTestDB() // or EnsureWorkerTestDB() in package worker_test
})

BeforeEach(func() {
    testhelpers.CleanupDB(dbConn) // panics if DB name doesn't end in "_test"
})
```

## Layer 2 — Gemini API
For a single-call path that owns deletion, wire a real `gemini.Client` via `newTestGeminiClient(transport)` and register the expected lifecycle requests using helpers from `api/internal/worker/worker_test_helpers_test.go` (`testGeminiBaseURL`, `mockGeminiFileUpload`, `mockGeminiFileDelete`, `mockGeminiGenerateContent` — matching is unordered, see
[Assertions on outbound HTTP](#assertions-on-outbound-http)):

```go
transport := testhelpers.NewMockTransport()
w.GeminiClient = newTestGeminiClient(transport)

fileURI := mockGeminiFileUpload(transport, "files/mock-file", "60s")
mockGeminiFileDelete(transport, "files/mock-file")

// Match on the request body where the wire contract matters — e.g. the
// generateContent call must reference the URI returned by the upload chain:
mockGeminiGenerateContent(transport, gemini.ModelCarbon4, "...").
    MatchBodyContains(`"fileUri":"` + fileURI + `"`)

Expect(w.HandleVideoAnalysisTask(ctx, task)).To(Succeed())
Expect(transport.Verify()).To(Succeed())

// Assert on captured bodies for payload-specific content (prompt text etc.):
var genBody string
for _, r := range transport.Requests() {
    if strings.Contains(r.URL, ":generateContent") {
        genBody = string(r.Body)
    }
}
Expect(genBody).To(ContainSubstring("## 운동 종목: Burpee, Pull-up"))
```

**Two-pass variant:** seed usable completed chunks with verified media offsets to avoid `IndexVideo`; merely having chunk rows is insufficient. Match the model configured on the test client, and register triage/segment calls according to the fixture. Successful two-pass output currently retains file metadata; do not assume it always sends `deleteFile`. See [video-analysis.md](video-analysis.md#file-lifecycle). Use the existing `CreateChunkAnalysisResult` factory.

**Important:** for paths that own deletion, register the deferred `DeleteFile` expectation before invoking the handler. Verify retained-file paths separately; a passing transport test is not proof of a universal cleanup guarantee.

## Layer 3 — GCS storage
```go
storageTransport = testhelpers.NewMockTransport()
storageClient, _ := testhelpers.NewStorageClient("my-bucket", storageTransport)
w.StorageClient = storageClient

testhelpers.MockGCSDownload(storageTransport, "gs://my-bucket/videos/session/chunk.mp4")
testhelpers.MockGCSListObjects(storageTransport, "my-bucket", "videos/session", []string{"chunk_001.mp4"})

// When ffmpeg needs a real mp4 file on disk:
mp4Bytes, _ := os.ReadFile(createTinyMP4(GinkgoT()))
testhelpers.MockGCSDownloadWithBody(storageTransport, "gs://my-bucket/chunk.mp4", mp4Bytes)
```

Helpers:
- `MockGCSDownload` — 1-byte sentinel response
- `MockGCSDownloadWithBody` — custom body (for ffmpeg tests)
- `MockGCSListObjects` — list-objects response
- `MockGCSUpload` — upload response

## Layer 4 — Queue (asynq / Redis)
Uses Redis **DB 15** (app uses DB 5) so tests don't collide with the running
local app. Concurrent test runs still collide — see
[Parallelism & isolation](#parallelism--isolation-load-bearing).

- `testhelpers.FlushRedis()` runs
  `FLUSHDB` on Redis **DB 15** and re-registers `"asynq:queues"` (`"default"` plus
  any previously published queues). Full flush is required because
  `inspector.DeleteAllPendingTasks` in `hibiken/asynq` does **not** remove
  `asynq.Unique` lock keys (`asynq:{<queue>}:unique:*`), which would otherwise
  survive across specs/runs with a 1-hour TTL and return `asynq.ErrDuplicateTask`.

```go
BeforeEach(func() {
    queueClient = testhelpers.NewQueueClient()
    inspector   = testhelpers.NewQueueInspector()
    testhelpers.FlushRedis()
    w.QueueClient = queueClient
})

It("enqueues an injury follow-up task", func() {
    Expect(w.HandleVideoAnalysisTask(ctx, task)).To(Succeed())

    pending, err := inspector.ListPendingTasks("default")
    Expect(err).NotTo(HaveOccurred())
    Expect(pending).To(HaveLen(1))
    Expect(pending[0].Type).To(Equal(TypeInjuryAnalysis))

    // Always unmarshal with the CONSUMER's payload struct — a type-only
    // assertion misses producer/consumer contract breaks.
    var injPayload InjuryAnalysisPayload
    Expect(json.Unmarshal(pending[0].Payload, &injPayload)).To(Succeed())
    Expect(injPayload.SessionID).To(Equal("sess-injury-001"))
})
```

## Assertions on outbound HTTP
- Rely on `transport.Verify()` (every registered expectation consumed) +
  the transport's built-in failure on unexpected requests.
- Do NOT assert exact request counts (`Requests()` + `HaveLen(n)`) —
  retries and extra polls are behavior-neutral and must not break tests.
- Expectation matching is **unordered**; ordering is not verified.
- Verify request bodies where the wire contract matters: use
  `MatchBodyContains(substr)` on the expectation, or assert on
  `transport.Requests()[i].Body` after the call. Substrings must be
  single-line (JSON escapes newlines/quotes).

## Shared helpers
Shared worker test utilities live in `worker_test_helpers_test.go` (plus suite DB accessors in `worker_suite_test.go`):

| Symbol | Purpose |
|---|---|
| `ensureWorkerTestDB()` / `EnsureWorkerTestDB()` | Lazily initializes and returns the suite-shared test `*gorm.DB` (`worker_suite_test.go`, closed in `AfterSuite`) |
| `testGeminiBaseURL` | Shared `"https://generativelanguage.googleapis.com"` constant for `MockTransport` stubs |
| `newTestGeminiClient(rt, customize...)` | Builds a real `*gemini.Client` backed by `rt` with `PollInterval: time.Millisecond` and no-op `Sleep` |
| `mockGeminiFileUpload(t, fileName, dur)` | Registers 3-step resumable upload + `ACTIVE` status stubs and returns the file URI |
| `mockGeminiFileDelete(t, fileName)` | Registers `DELETE /v1beta/<fileName>` -> `200 {}` |
| `mockGeminiGenerateContent(t, model, text)` | Stubs a `POST /v1beta/models/<model>:generateContent` single-text candidate reply (chainable) |
| `makeVideoAnalysisTask(p)` | Marshals a payload into `*asynq.Task` |
| `ptr[T](v)` | Returns a pointer to literal/value `v` (`worker_test_helpers_test.go`) |
| `mockGeminiTextSuccess(t, text)` | Stubs a `gemini-helium` `:generateContent` text reply on `MockTransport` (`preferred_client_test.go`) |
| `hasFfmpeg()` | Returns true if `ffmpeg` is in `PATH` |
| `createTinyMP4(t)` | Creates a 1-second black mp4 via ffmpeg; skips the test if unavailable |

## FFmpeg-dependent tests
Guard ffmpeg-dependent `It` blocks behind a `Context` with a skip:

```go
Context("when ffmpeg is available", func() {
    BeforeEach(func() {
        if !hasFfmpeg() {
            Skip("ffmpeg not found in PATH")
        }
    })
    It("merges and enqueues", func() { ... })
})
```

Skips are a false green: a machine without ffmpeg silently never runs these
specs. Once a CI pipeline exists, `Fail` instead of `Skip` when `CI` is set.

## Known blind spots (accepted trade-offs)
- **No CI pipeline yet** — the suite runs only on developer machines.
  Nothing enforces a pinned PostgreSQL version (so "catch DB upgrade
  breaks" is aspirational), `--fail-on-focused`, or `-race`.
- Canned responses can drift from the real Gemini/GCS APIs; the real
  client only protects the decode path. Proposed mitigation (not yet
  built): nightly live smoke test against the real Gemini API.
- Transport-level failures (timeouts, resets) are untestable until
  `MockTransport` grows `ReplyError` — retry paths are NOT covered.
- Queue tests cover the producer + direct handler calls; asynq server
  wiring (mux registration, retry config) is not exercised.
- GCS sentinel bodies skip content-handling code outside ffmpeg tests.
