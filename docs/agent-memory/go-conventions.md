# Go Coding Conventions

## Interfaces

- **Do not create interfaces unless they will have multiple implementations.**
  If only one struct implements it, use the concrete type directly.
  Go interfaces exist for polymorphism, not for mocking.
- **Accept interfaces only at the consumer boundary** (e.g. `io.Reader`), not
  at the definition site. Follow the Go proverb: "Accept interfaces, return
  structs" — but only when an interface already exists or is genuinely needed.
- **Never create an interface solely for testing.** If you need to test code
  that depends on a concrete type, pass the real type with nil or stub
  dependencies. See [backend-testing.md](backend-testing.md) for the
  real-client testing strategy.
- **Outbound HTTP work fencing lives at the `RoundTripper` layer.**
  `internal/workfence` (`WrapTransport` installed in `storage.NewClient`,
  `gemini.NewClientWithOptions`, and `openai.NewClient`, with
  `workfence.AllowCleanup` on `DeleteFile`, `CancelBatchJob`, and
  `DeleteObject`) enforces session cancellation via `context.Context`. Because
  cross-cutting fencing does not require wrapper structs, `worker` and
  `modules/video_analysis` take concrete `*storage.Client`, `*gemini.Client`,
  and `*openai.Client` directly instead of single-implementation interfaces.
- **Example of what NOT to do:**
  ```go
  // ❌ Bad — interface mirrors a single struct 1:1, exists only for mock-seam
  type Handlers interface {
      Health(*gin.Context)
      GetHistory(*gin.Context)
      // ... 30+ methods
  }
  ```
  ```go
  // ✅ Good — use the concrete type directly
  func SetupRouter(ctl *controllers.Controller) { ... }
  ```

## Testing

- **Ginkgo/Gomega only:** All tests in `api/` must be written as Ginkgo v2 specs (`Describe`, `Context`, `It`, `DescribeTable` + `Entry`) using Gomega matchers (`Expect(...).To(...)`).
- **No `func TestXxx(t *testing.T)`:** Standalone `testing.T` functions are strictly forbidden in `api/`. The only allowed `testing.T` function is the package suite runner (`RunSpecs`) in `*_suite_test.go`.
- Prefer integration-style tests that exercise multiple layers (middleware →
  handler → DB) over isolated unit tests with mocks.
- Use real dependencies with minimal config for route-level tests. Test helpers
  must supply required constructor dependencies, such as `StorageClient`, even
  when the route under test does not use them.
- When the real handler returns 400 (missing body) instead of 401 (middleware
  blocked), that proves the request reached the handler — no mock needed.
- **Spec structure and shared clients:** Use one `Describe` per function or route, test one behavior per `It`, keep pure-function `Describe` blocks outside DB containers, share `*Worker` + `MockTransport` via `BeforeAll` (`DeferCleanup(sqlDB.Close)`) and `transport.Reset()` in `BeforeEach`, and format struct/JSON fixtures across multiple lines. See [backend-testing.md](backend-testing.md#spec-structure--readability) for details and examples.

## Function Signatures

- Accept concrete types unless you genuinely need polymorphism.
- When adding a new handler, register it directly in `SetupRouter`
  (`api.GET("/path", ctl.Method)`) — no route-definition tables, no
  interface methods to declare.

## Formatting & Readability

- **Multiline structs and JSON literals:** Format multi-field struct literals across multiple lines and embedded JSON strings as indented multiline raw string literals (`` `...` ``) instead of cramped single lines.
- **Decompose long multi-stage functions:** Split long functions that mix validation, DB lookup, external API calls, and post-processing into small, single-purpose helpers with clear names.
- **Normalize at external boundaries only:** Keep defensive string normalization (trimming, casing, alias matching) and range coercion at untrusted input boundaries (AI responses, user inputs, external APIs). Inside internal Go code, rely on typed constants and existing invariants rather than redundant normalization.

## Initialization errors

- Constructors in reusable packages return errors for missing or invalid
  dependencies; they do not call `panic`, `log.Fatal`, or `os.Exit`.
- Process termination decisions belong in `cmd/server` and `cmd/worker`, after
  constructor errors have propagated to the command boundary.

## Handler organization

- Split handler files by domain. `handlers.go` is a legacy catch-all
  (~1500 lines) and should not grow. New endpoints go in their own file
  (`session_handlers.go`, `upload_handlers.go`, etc.).
- When touching an existing handler in `handlers.go`, pull it into a
  domain-named file as part of the change.
- Methods on `*Controller` stay in `controllers/`; route registration
  stays in `server.SetupRouter`.

## Data access — no repository pattern

- Handlers call `ctl.db` (gorm) directly. Do not introduce repository
  interfaces (`AnalysisResultRepository`, `ProfileRepository`, etc.) —
  the existing ones are being removed.
- A repository abstraction over a single gorm-backed implementation adds
  a layer of mocks and parallel test paths without paying for itself.
  Integration tests against a real PostgreSQL test DB cover the same
  ground more honestly.
- When removing a repository, also remove the "broken repo returns 500"
  test cases — they exist only to exercise the abstraction.
