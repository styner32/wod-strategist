# WOD Strategist API

All commands below run from `api/` unless stated otherwise.

## Get started

Configure `.env` from [`.env.example`](.env.example), start PostgreSQL and provide credentials for GCS, Cloud Tasks and Cloud Run. Install `ffmpeg`/`ffprobe` for worker media processing. Apply pending local migrations with `make migrate-up`. In separate terminals run:

```bash
PORT=8088 make run
```

```bash
make run-worker
```

## Configuration

The API and worker load `.env` via `internal/config` during startup and fail fast if required environment variables are missing.

- Both processes require `DATABASE_URL`, `GCS_BUCKET_NAME`, `CLOUD_TASKS_SERVICE_ACCOUNT`, all 14 core types in `CLOUD_TASKS_ENABLED_TYPES` and a distinct queue path for each enabled type. `chunk:debug-reanalysis` is optional.
- `cmd/server` also requires `JWT_SIGNING_SECRET` and `CLOUD_TASKS_TARGET_URL` pointing to the HTTP worker's `/tasks` endpoint.
- `cmd/worker` defaults to `WORKER_MODE=http`. Set `GEMINI_API_KEY`, `MERGE_JOB_ENABLED=true` and `PREPARE_ANALYSIS_JOB_ENABLED=true`. Supply full Cloud Run Job resource paths in `MERGE_JOB_NAME` and `PREPARE_ANALYSIS_JOB_NAME`. The worker can derive its task URL from incoming requests.
- Both HTTP processes default to `PORT=8080`. The local example runs the API on port 8088.
- Runtime packages under `internal/` should return `error` values to the caller instead of calling `panic` or exiting the process. Startup failure handling belongs in `cmd/server` and `cmd/worker`.
- Application auth is JWT-only. There is no `API_SECRET` / `X-API-Key` gate. Gemini credentials (`GEMINI_API_KEY`) are separate.

## Database

```bash
brew install cloud-sql-proxy
```

```bash
terraform -chdir=../infra output db_instance_connection_name
```

```bash
cloud-sql-proxy --port 5433 <db_instance_connection_name>
```

- Access to database from local machine

```bash
psql "postgres://DB_USER:DB_PASS@localhost:5433/wod_dev?sslmode=disable"
```

- Run migration remotely

```bash
make migrate-up-remote
```

## API Documentation (Swagger UI)

This project uses `swaggo` to automatically generate OpenAPI documentation from the Go source code comments. 

To view and interact with the Swagger docs:

1. Start the API server:
   ```bash
   PORT=8088 go run cmd/server/main.go
   ```
2. Navigate to the generated Swagger UI in your browser:
   **[http://localhost:8088/swagger/index.html](http://localhost:8088/swagger/index.html)**
   *(The examples set `PORT=8088` to match the mobile default and Vite proxy. Without an override, the server defaults to `8080`.)*

To update the Swagger schema specs after modifying structs or handler comments, run:
```bash
swag init -g cmd/server/main.go
```

## Upload and live replay QA

Use the mobile app for recording and chunk-finalization QA against the configured GCS bucket. Direct saved-video uploads are paused. Check processing capabilities at `GET /api/v1/processing-capabilities`.

For retained benchmark video/H10 replays through authenticated APIs, use [`cmd/live-replay`](cmd/live-replay) via `make live-test-prepare`, `make live-test-list`, and `make live-test` (`WOD=<name>` or interactive selection) from the repository root. Live analysis incurs model costs and retains the resulting profile 10 session. See the [live replay guide](../docs/agent-memory/live-replay.md) for fixture setup, credentials, and result checks.

## Tests and migrations

```bash
make migrate-test-up
make test
```

`make migrate-test-up` applies every pending test migration. `make migrate-test-redo` rolls back one applied migration and reapplies pending migrations; use it only when deliberately testing the latest pair's rollback. Do not run backend test invocations concurrently. See [backend-testing.md](../docs/agent-memory/backend-testing.md).
