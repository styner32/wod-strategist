ENV_FILE ?= .env
ifeq (,$(filter test-live test-live-prepare test-live-list live-test live-test-prepare live-test-list,$(MAKECMDGOALS)))
ifneq (,$(wildcard $(ENV_FILE)))
  include $(ENV_FILE)
  export
endif
endif

POSTGRES_PORT ?= 5432
REDIS_PORT ?= 6379
DATABASE_URL ?= postgresql://sunjinlee@localhost:$(POSTGRES_PORT)/wod_dev?sslmode=disable
TEST_DATABASE_URL ?= postgresql://sunjinlee@localhost:$(POSTGRES_PORT)/wod_test?sslmode=disable
TEST_REDIS_URL ?= localhost:$(REDIS_PORT)
MIGRATIONS_DIR ?= internal/db/migrations
IMAGE_REPO ?= $(REGION)-docker.pkg.dev/$(PROJECT_ID)/$(REPO_NAME)
CMD_DIR ?= cmd
TEST_DIR ?= ./cmd/... ./internal/...
GINKGO_FLAGS ?= -ginkgo.succinct -ginkgo.silence-skips

GIT_SHA := $(shell git rev-parse --short HEAD)

.PHONY: run run-worker migrate-create migrate-up migrate-down get-ip update-image-api update-image-worker update-image-migrate deploy-api deploy-worker deploy-worker-http migrate-up-remote test-live-prepare test-live test-live-list live-test-prepare live-test live-test-list help test tf-apply

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-20s\033[0m %s\n", $1, $2}'

run: ## Run API server locally
	go run ./cmd/server/main.go

run-worker: ## Run worker locally
	go run ./cmd/worker/main.go

run-admin: ## Run admin CLI. Usage: make run-admin CMD="reparse-highlights --dry-run"
	go run ./cmd/admin/main.go $(CMD)

run-backfill: ## Run workout_at backfill CLI. Usage: make run-backfill ARGS="--dry-run"
	go run ./cmd/backfill-workout-at/main.go $(ARGS)

migrate-create: ## Create new migration files. Usage: make migrate-create NAME=your_desc
ifndef NAME
	$(error NAME is not set)
endif
	migrate create -ext sql -dir $(MIGRATIONS_DIR) -seq ${NAME}

migrate-up: ## Run up migrations
	migrate -path $(MIGRATIONS_DIR) -database "$(DATABASE_URL)" -verbose up

migrate-down: ## Run down migration (step 1)
	migrate -path $(MIGRATIONS_DIR) -database "$(DATABASE_URL)" -verbose down 1

get-ip: ## Get local IP (macOS)
	ipconfig getifaddr en0

update-image-api: ## Build and push API image
	docker build --platform linux/amd64 -t $(IMAGE_REPO)/api:latest -t $(IMAGE_REPO)/api:$(GIT_SHA) -f Dockerfile_api --build-arg GIT_COMMIT=$(GIT_SHA) .
	docker push $(IMAGE_REPO)/api:latest
	docker push $(IMAGE_REPO)/api:$(GIT_SHA)

update-image-worker: ## Build and push Worker image
	docker build --platform linux/amd64 -t $(IMAGE_REPO)/worker:latest -t $(IMAGE_REPO)/worker:$(GIT_SHA) -f Dockerfile_worker --build-arg GIT_COMMIT=$(GIT_SHA) .
	docker push $(IMAGE_REPO)/worker:latest
	docker push $(IMAGE_REPO)/worker:$(GIT_SHA)

update-image-migrate: ## Build and push Migration image
	docker build --platform linux/amd64 -t $(IMAGE_REPO)/migrate:latest -t $(IMAGE_REPO)/migrate:$(GIT_SHA) -f Dockerfile_migrate .
	docker push $(IMAGE_REPO)/migrate:latest
	docker push $(IMAGE_REPO)/migrate:$(GIT_SHA)

update-image-backfill: ## Build and push Backfill CLI image
	docker build --platform linux/amd64 -t $(IMAGE_REPO)/backfill:latest -t $(IMAGE_REPO)/backfill:$(GIT_SHA) -f Dockerfile_backfill .
	docker push $(IMAGE_REPO)/backfill:latest
	docker push $(IMAGE_REPO)/backfill:$(GIT_SHA)

deploy-api: ## Deploy API to Cloud Run
	gcloud run deploy $(API_SERVICE_NAME) --image $(IMAGE_REPO)/api:latest --max-instances=2 --concurrency=20 --memory=512Mi --region $(REGION) --project $(PROJECT_ID)

deploy-worker: ## Deploy Worker to Cloud Run Worker Pools
	gcloud beta run worker-pools deploy $(WORKER_SERVICE_NAME) --image $(IMAGE_REPO)/worker:latest --region $(REGION) --project $(PROJECT_ID)

deploy-worker-http: ## Deploy HTTP Worker (Cloud Tasks pilot) to Cloud Run
ifndef WORKER_HTTP_SERVICE_NAME
	$(error WORKER_HTTP_SERVICE_NAME is not set)
endif
	gcloud run deploy $(WORKER_HTTP_SERVICE_NAME) --image $(IMAGE_REPO)/worker:latest --region $(REGION) --project $(PROJECT_ID)

migrate-up-remote: ## Run up migrations remotely
	gcloud run jobs execute $(MIGRATE_SERVICE_NAME) --region $(REGION) --project $(PROJECT_ID)

deploy-web: ## Deploy React web frontend to GCS and Cloudflare Worker proxy
	../scripts/deploy-web.sh

LIVE_PREPARE_FLAGS = $(if $(WOD),--wod="$(WOD)") $(if $(FIXTURE),--fixture="$(FIXTURE)") $(if $(SESSION),--source-session="$(SESSION)") $(if $(PROFILE),--source-profile="$(PROFILE)") $(if $(START),--start="$(START)") $(if $(END),--end="$(END)") $(ARGS)
LIVE_RUN_FLAGS = $(if $(WOD),--wod="$(WOD)") $(if $(FIXTURE),--fixture="$(FIXTURE)") $(ARGS)

test-live-prepare: ## Prepare benchmark video/H10 fixture (SESSION=WOD-... START=4:50 [WOD=name] [END=auto])
	@mkdir -p tmp/go-build tmp/go-tmp
	GOCACHE=$(CURDIR)/tmp/go-build GOTMPDIR=$(CURDIR)/tmp/go-tmp go run ./cmd/live-replay prepare $(LIVE_PREPARE_FLAGS)

test-live: ## Replay benchmark fixture against live profile 10 (prompts or WOD=<name>; paid analysis)
	@mkdir -p tmp/go-build tmp/go-tmp
	GOCACHE=$(CURDIR)/tmp/go-build GOTMPDIR=$(CURDIR)/tmp/go-tmp go run ./cmd/live-replay run $(LIVE_RUN_FLAGS)

test-live-list: ## List prepared benchmark fixtures
	@mkdir -p tmp/go-build tmp/go-tmp
	@GOCACHE=$(CURDIR)/tmp/go-build GOTMPDIR=$(CURDIR)/tmp/go-tmp go run ./cmd/live-replay list $(ARGS)

live-test-prepare: test-live-prepare ## Alias for test-live-prepare

live-test: test-live ## Alias for test-live

live-test-list: test-live-list ## Alias for test-live-list

test: ## Run the tests
	@mkdir -p tmp/go-build tmp/go-tmp
	@if command -v gotestsum >/dev/null 2>&1; then \
		GOCACHE=$$(pwd)/tmp/go-build GOTMPDIR=$$(pwd)/tmp/go-tmp GINKGO_NO_COLOR=TRUE gotestsum --format pkgname-and-test-fails -- -p 1 $(TEST_DIR) $(GINKGO_FLAGS); \
	else \
		GOCACHE=$$(pwd)/tmp/go-build GOTMPDIR=$$(pwd)/tmp/go-tmp GINKGO_NO_COLOR=TRUE go test $(TEST_DIR) -p 1 -v $(GINKGO_FLAGS); \
	fi

migrate-test-up:
ifndef TEST_DATABASE_URL
	$(error TEST_DATABASE_URL is not set)
endif
	migrate -path=$(MIGRATIONS_DIR) -database "$(TEST_DATABASE_URL)" -verbose up

migrate-test-redo:
ifndef TEST_DATABASE_URL
	$(error TEST_DATABASE_URL is not set)
endif
	migrate -path=$(MIGRATIONS_DIR) -database "$(TEST_DATABASE_URL)" -verbose down 1
	migrate -path=$(MIGRATIONS_DIR) -database "$(TEST_DATABASE_URL)" -verbose up

tf-apply:
	cd .. && cd infra && terraform apply
