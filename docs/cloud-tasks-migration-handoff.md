# Redis Asynq → Cloud Tasks / Cloud Run Jobs 인수인계

2026-12-22 KST · `sunjin/cloud-tasks` · 작성 기준 HEAD `079fe57` + 작업 트리의 Phase 2E·3A

## 다음 스레드에서 먼저 할 일

1. 아래 요청을 새 스레드에 붙여 넣는다. 배포와 유료 리플레이는 사용자가 실행한다.
2. 같은 체크아웃에서 `git status --short --branch`, `git log -5 --oneline`, `git diff --stat`으로 진척을 확인한다. 작성 시점에 2E·3A 변경은 미커밋 상태다. 새 worktree는 HEAD에서 시작하므로 변경을 먼저 커밋하거나 새 worktree로 옮긴다. 특히 미추적 마이그레이션 77·78의 up/down 쌍과 새 워커 파일을 포함한다. 기존 `.worktrees/`는 별도 작업이다.
3. 배포 후 공유받은 세션이 있으면 아래 검증부터 한다. 결과가 충분하면 다음 작업은 **Phase 3B 녹화 조율과 병합 Job 기동 분리**를 권장한다. 3B 이후 번호는 이 문서의 제안이다.

> wod-strategist의 docs/cloud-tasks-migration-handoff.md, AGENTS.md, api/AGENTS.md를 읽고 현재 브랜치와 미커밋 변경부터 확인해 주세요. Phase 2E·3A 배포 결과는 세션 <SESSION_ID>의 report.json, DB, HTTP 워커·워커 풀 로그로 검증하세요. 미검증 사항과 실패 원인을 구분하고 실패가 있으면 우선 수정하세요. 통과했다면 Phase 3B의 첫 단위로 media:coordinate를 중복 실행해도 안전하게 만들고 Job 기동을 상시 워커에서 분리해 주세요. 실제 배포와 유료 make test-live는 제가 합니다.

## 진행 상태와 판단 기준

목표는 긴 작업으로 인해 다른 세션이 대기하는 현상을 줄이고, 가능한 작업을 30분 이내로 분할해 독립적으로 확장하는 것이다. 큰 파일을 로컬에서 한 번에 처리하는 단계는 Cloud Run Job을 쓴다. 상시 워커와 Memorystore가 남아 있는 동안 기본 비용은 계속 발생한다.

| 구간 | 현재 경로와 근거 | 확인할 항목 |
| --- | --- | --- |
| 기존 6종 | `activity:review`, `sensor:telemetry`, `analysis:summary`, `analysis:enrichment`, `hardsub:generate`, `media:prepare_chunk` | 로컬 dev 설정에서 활성. 센서·Activity Review의 실제 경로는 HTTP 로그로 확인 |
| 병합 | `media:merge` → Cloud Run Job, `2b4c367`. 로컬 `merge_job_enabled=true`, `merge_job_image_tag="2b4c367"` | 실행 슬롯 2개. Job 기동·복구는 워커 풀에 의존 |
| Phase 2A~2D | 단계 분리 `81caf09`, `video:pass2_poll` 3분 `14150dd`, `video:finalize` 15분 `8db324c`, 녹화 v1 `video:analysis` 초기 분석·추가 제출 20분 `079fe57` | 로컬 dev 설정에서 활성. 초기 분석, 폴링, 최종화는 각각 실행 백엔드를 확인 |
| Phase 2E | `video:pass2_segment` 개별 구간 10분, 마이그레이션 77, `recording_pass2_cloud_segments.go` | 직전 작업에서 dev DB 77 clean 확인. 코드·큐 배포 및 강제 개별 구간 검증 대기 |
| Phase 3A | 녹화 v1 `chunk:analysis-with-session` 청크당 10분, 마이그레이션 78, `recording_chunk_analysis.go` | 로컬 테스트 DB에 78 적용·down/up 확인. dev DB 적용, 배포 및 실제 청크 확인 대기 |

작성 시점의 `infra/terraform.tfvars`는 9종, 코드와 예시는 11종이다. 실제 dev 리비전과 설정은 배포 시 다시 확인한다. `cloud_tasks_enabled_types`에 추가할 값은 **작업 이름**이다. `media:merge`는 별도 Job 설정을 쓴다.

3A의 핵심 변경은 `api/internal/db/migrations/000078_recording_chunk_ai_cloud.*.sql`, `api/internal/worker/recording_chunk_analysis.go`, `recording_media.go`, `api/internal/controllers/recording_media_handlers.go`, `session_analysis_handlers.go`, `web/src/history/SessionDetailPage.tsx`에 있다. 청크 접수 시 `recording_chunks.ai_use_cloud_tasks`로 소유자를 고정한다. `ai_dispatched`는 발행 예약, `ai_execution_backend`는 실제 선점, `ai_check_at`은 다음 조회 또는 실행 만료 시각이다. `ai_dispatch_version`은 1부터 시작한다. 발행 후 설정을 바꿔도 기존 청크의 소유자는 유지된다.

### 직전 dev 리플레이 기록

근거는 로컬 `api/tmp/live-replay/runs/<SESSION_ID>/report.json`이다. 파일은 다른 체크아웃에서 보이지 않을 수 있다.

| 세션 | 기록 |
| --- | --- |
| `WOD-20261222-01MADAWQQHZQSVEG9C3FFF407S` | passed. 원본 30개 준비 Cloud Tasks, 병합 Job |
| `WOD-20261222-01MADCA5GW9NHRVQMXQF5SPWTR` | passed. 위 조건과 Pass 2 폴링 Cloud Tasks |
| `WOD-20261222-01MADDT2D7GD2K8CWAH8B0KPMP` | failed. 폴링 Cloud Tasks, 최종화 Redis. 백엔드 기대값 불일치 |
| `WOD-20261222-01MADW5FWM19JXV1WR14Z9FBWZ` | 로컬 파일의 최종 저장 상태는 running. 초기 분석·폴링·최종화가 모두 cloud_tasks, 준비 30/30, 병합 Job. 전체 성공 판정은 별도 확인 필요 |

## 2E·3A dev 배포 순서

저장소 루트에서 실행한다. 배포 중에는 새 녹화를 시작하지 않는 편이 좋다. 기존 9종만 활성화한 상태에서 호환되는 이미지를 먼저 배포해야 한다. 구 바이너리는 새 타입이 들어오면 시작 시 설정 검증에서 종료될 수 있다. 이 경우 PORT=8080 오류의 원인은 해당 리비전의 첫 시작 로그에서 확인한다.

### 1. 마이그레이션을 먼저 적용

`api/Makefile`의 `GIT_SHA` 기본값은 HEAD다. 미커밋 변경을 구분할 수 있도록 이번 빌드에 고유 태그를 붙인다. `update-image-migrate`는 이미지를 push하고 `migrate-up-remote`는 현재 Job을 비동기로 실행한다. 아래는 실행 이미지와 완료 여부를 명시하는 방법이다.

```bash
release_tag="dev-phase3a-$(date +%Y%m%d-%H%M%S)"
make -C api GIT_SHA="$release_tag" update-image-migrate
gcloud run jobs update wod-strategist-migrate-dev \
  --image="asia-northeast3-docker.pkg.dev/gen-lang-client-0826771503/wod-strategist-repo-dev/migrate:$release_tag" \
  --region=asia-northeast3 --project=gen-lang-client-0826771503
gcloud run jobs execute wod-strategist-migrate-dev --wait \
  --region=asia-northeast3 --project=gen-lang-client-0826771503
```

dev DB에서 다음 결과가 `78 / false`인지 확인한다. 이후 마이그레이션이 추가된 경우 적용 내역과 아래 컬럼도 확인한다.

```sql
SELECT version, dirty FROM schema_migrations;
SELECT table_name, column_name FROM information_schema.columns
WHERE table_schema = 'public' AND (
  (table_name = 'recording_media_runs' AND column_name = 'pass2_segment_execution_backend')
  OR (table_name = 'recording_chunks' AND column_name IN
      ('ai_use_cloud_tasks','ai_execution_backend','ai_dispatch_version','ai_attempts','ai_check_at'))
) ORDER BY 1, 2;
```

### 2. 이미지와 큐를 먼저 준비

```bash
make -C api GIT_SHA="$release_tag" update-image-worker update-image-api
make -C api deploy-worker-http deploy-worker deploy-api
terraform -chdir=infra validate
terraform -chdir=infra plan
terraform -chdir=infra apply
```

- 위 명령의 첫 `apply`는 기존 9종 설정이다. Terraform의 migrate 이미지 선언은 `:latest`이므로 태그 변경도 plan에 나타날 수 있다. 병합 Job은 별도의 `merge_job_image_tag`로 고정한다.
- 세 deploy 대상은 `:latest`를 사용한다. Artifact Registry의 이번 빌드 digest와 실행 리비전 digest를 대조한다. API와 HTTP는 최신 Ready 리비전에 트래픽 100%, 풀은 최신 리비전에 인스턴스 할당 및 구 리비전 종료를 확인한다. 구 워커는 Cloud 전용 청크를 Redis에 발행할 수 있다.
- 신규 큐 `wod-strategist-pass2-segment-dev`, `wod-strategist-chunk-analysis-dev`, 각 큐의 `cloudtasks.tasks.get`, OIDC 호출 계정의 HTTP 서비스 `roles/run.invoker`를 확인한다. 세 프로세스의 `CLOUD_TASKS_PASS2_SEGMENT_QUEUE_PATH`, `CLOUD_TASKS_CHUNK_ANALYSIS_QUEUE_PATH`와 시작 로그 `Cloud Tasks routing configured`를 확인한다.
- API와 워커 풀에서 `CLOUD_TASKS_TARGET_URL`이 HTTP 서비스의 `/tasks`를 가리켜야 한다. HTTP 워커는 들어온 요청에서 후속 발행 URL을 구성한다.
- 웹의 **청크 분석 재시도** 버튼을 배포할 때는 별도로 `make -C api deploy-web`을 사용한다. 이 명령은 `gs://formbuddy.fit`에 동기화하고 Cloudflare Worker도 배포한다. CLI 리플레이는 API에 직접 연결한다.

### 3. 새 작업을 활성화하고 한 번에 검증

기존 설정이 아래와 동일한 9종이면 로컬 `infra/terraform.tfvars`의 해당 줄에 2종을 추가한다. 다른 스레드가 변경한 설정은 병합한다.

```hcl
cloud_tasks_enabled_types = "activity:review,sensor:telemetry,analysis:summary,analysis:enrichment,hardsub:generate,media:prepare_chunk,video:pass2_poll,video:finalize,video:analysis,video:pass2_segment,chunk:analysis-with-session"
```

**권장 첫 실행**은 dev에서 영상 배치만 잠시 끄고 2E와 3A를 동시에 검증하는 방식이다. 이 설정은 해당 dev 환경의 다른 세션에도 적용된다. 진행 중인 녹화가 없는 시간에 실행하고, 적용 후 세 프로세스의 새 설정을 확인한다. 배치가 모든 구간을 처리하면 2E 작업이 생성되지 않는다. 개별 구간 경로에는 폴링 기대값을 지정하지 않는다.

```bash
terraform -chdir=infra apply -var='gemini_batch_enabled_tasks=activity:review'
```

아래 유료 명령은 사용자가 실행한다. `LIVE_TEST_*_BACKEND`는 실행 경로를 검사하며, 라우팅은 배포한 서버 설정이 결정한다.

```bash
LIVE_TEST_CHUNK_ANALYSIS_BACKEND=cloud_tasks \
LIVE_TEST_PREPARE_CHUNK_BACKEND=cloud_tasks \
LIVE_TEST_MERGE_BACKEND=cloud_run_jobs \
LIVE_TEST_VIDEO_ANALYSIS_BACKEND=cloud_tasks \
LIVE_TEST_PASS2_SEGMENT_BACKEND=cloud_tasks \
LIVE_TEST_FINALIZE_BACKEND=cloud_tasks \
LIVE_TEST_SUMMARY_BACKEND=cloud_tasks \
LIVE_TEST_ENRICHMENT_BACKEND=cloud_tasks \
LIVE_TEST_HARDSUB_BACKEND=cloud_tasks \
make test-live WOD=grace
```

실패한 경우에도 세션 처리가 끝난 뒤 아래 명령으로 원래 배치 설정(`video:segment,activity:review`)을 복원한다. 일반 배치 회귀 검증은 필요할 때만 별도 실행한다. 위 명령의 `LIVE_TEST_PASS2_SEGMENT_BACKEND` 한 줄을 `LIVE_TEST_PASS2_POLL_BACKEND=cloud_tasks`로 교체한다. 배치가 즉시 완료되면 폴링 실행 증거가 없어서 엄격 검증은 실패할 수 있다. 하드섭 옵션은 실제 생성 요청까지 수행한다.

```bash
terraform -chdir=infra apply
```

### 4. 세션 판정과 장애 복구

- 보고서의 `status=passed`, 세션·프로필·API 빌드, `chunk_preparation`을 확인한다. 3A는 `ai_cloud_tasks = 업로드 영수증 수`, `ai_redis = 0`이고 모든 원본의 분석 결과가 완료되어야 한다. `native_ready`는 원본 수, `cloud_tasks_ready = total`은 병합용 변환까지 합한 수다. 예전 Grace 기록의 30은 참고값이다.
- `merge_execution_backend=cloud_run_jobs`, `video_analysis_execution_backend=cloud_tasks`, 개별 실행 시 `pass2_segment_execution_backend=cloud_tasks`, `finalize_execution_backend=cloud_tasks`를 확인한다. 요약과 Agentic 항목, 정리 상태, 하드섭은 각각의 보고서 항목을 확인한다.
- 세션의 시작~종료 시각으로 Cloud Logging을 제한한다. `wod-strategist-worker-http-dev`와 `wod-strategist-worker-dev`에서 `session_id`로 찾은 뒤 `task_type`, `task_id`, 실행 시간으로 연결한다. `Cloud Tasks dispatch completed`의 `status=db_busy`, `retry_count`, 401/403, deadline, 모델 fallback, API·워커의 pool wait를 확인한다. 센서와 Activity Review는 HTTP 로그로 검증한다. HTTP 200에는 중복 무시와 기록된 실패도 포함된다.
- 아래 SQL의 세션 ID와 프로필을 실제 값으로 바꾼다. 토큰 사용은 요청 키, 모델 및 로그와 함께 확인한다. 프레임 그리드, 분할 호출, 코칭 등은 별도 기록될 수 있다.

```sql
SELECT r.id, r.state, r.failed_stage, r.dispatch_version, r.merge_execution_backend,
       r.video_analysis_execution_backend, r.pass2_poll_execution_backend,
       r.pass2_segment_execution_backend, r.finalize_execution_backend
FROM recording_media_runs r WHERE r.profile_id = 10 AND r.session_id = '<SESSION_ID>';

SELECT c.capture_order, c.ai_use_cloud_tasks, c.ai_dispatched, c.ai_execution_backend,
       c.ai_dispatch_version, c.ai_attempts, c.ai_check_at,
       bool_or(a.status = 'COMPLETED') AS completed, bool_or(a.status = 'FAILED') AS failed
FROM recording_chunks c LEFT JOIN chunk_analysis_results a
  ON a.profile_id = c.profile_id AND a.session_id = c.session_id AND a.file_path = c.source_uri
WHERE c.profile_id = 10 AND c.session_id = '<SESSION_ID>'
GROUP BY c.id ORDER BY c.capture_order;

SELECT task_type, model, request_key, count(*) AS records, sum(total_tokens) AS tokens
FROM token_usages WHERE profile_id = 10 AND session_id = '<SESSION_ID>'
GROUP BY 1, 2, 3 ORDER BY 1, 2, 3;
```

| 증상 | 조치 |
| --- | --- |
| DB 연결 획득 2초 초과 또는 획득 중 PostgreSQL 53300 | HTTP 503 + Retry-After 30. 총 6회 전달, backoff 10~120초. 기존 이름으로 재전달하며 유료 실행 선점 전인지 확인 |
| 생성 응답 유실 | 선점 전 2분 뒤 같은 이름으로 GetTask. 존재하거나 조회 오류면 2분 연기. 404 확정 또는 명시적 거절은 실패 기록 |
| 선점 후 응답 유실 / 일시 오류 | 3A는 일시 오류(429/5xx/네트워크·빈 응답·JSON 파싱) 시 `ai_attempts < 3`까지 `ai_dispatch_version + 1`과 15s/30s 지연으로 최대 3회 시도한다. 영구 오류나 만료된 실행(10분 + 1분 뒤 복구)은 성공 결과를 보존하고 미완료면 실패 기록. 같은 버전의 자동 유료 재실행 금지 |
| 일부 청크 실패 | 녹화·병합·입력 준비까지 완료 후 `failed_stage=chunk_analysis`. 웹의 **청크 분석 재시도** → `POST /api/v1/retry-analysis`. 실패한 Cloud 청크만 버전 증가. 기존 성공·병합·분석 입력 재사용 |
| 2E 일부 구간 실패 | 신규 선점 중단, 실행 중인 형제 구간 종료·정리 확인 후 수동 영상 분석 재시도. 완료된 체크포인트 재사용 확인 |
| 긴급 롤백 | 신규 두 타입만 allowlist에서 빼고 `terraform -chdir=infra apply`. 이미 Cloud로 예약된 작업은 해당 리시버와 큐, IAM, 스키마로 소진. 실패 시 Redis 자동 전환 금지 |

## 남은 이관 작업과 순서

우선순위는 정상 녹화의 상시 워커 의존성과 장시간 병목을 먼저 줄이는 순서다. 현재 Asynq 전용 작업은 아래 **8종**이다. 기본 30분은 Asynq v0.25.1의 기본 제한이며 아래 시간은 실측 소요 시간이 아니다.

| 제안 | 중요도 / 난이도 | 작업과 현재 제한 | 먼저 바꿀 부분과 완료 기준 |
| --- | --- | --- | --- |
| 3B | 최상 / 높음 | `media:coordinate` 1분 | **코드 구현 완료 (배포 전)** — `000079_recording_coordinate_cloud`, `recording_coordinate_cloud.go`, `worker_http`의 `MERGE_JOB_*` 기동(`run_sa` 공유 유지). 배포 순서: `000079` 적용 → `media_coordinate` 큐·`task_lookup`·`worker_http` `MERGE_JOB_*` 프로비저닝 → API/`worker`/`worker_http` 배포 → `cloud_tasks_enabled_types`에 `media:coordinate` 추가. 검증: `LIVE_TEST_COORDINATE_BACKEND=cloud_tasks` 및 `recording_media_runs.coordinate_use_cloud_tasks`, `coordinate_execution_backend`, `coordinate_seq`, `coordinate_dirty`, `coordinate_check_at` 확인. |
| 3C | 최상 / 높음 | `media:prepare_analysis` 45분 | 작은 파일은 검증 후 원본 재사용, 대형 FFmpeg 인코딩은 별도 Job. 같은 입력으로 재시도 시 저장한 산출물을 재사용 |
| 3D | 높음 / 중간 | `injury:analysis` 기본 30분 | 부상 정보가 있는 세션에서 최종화 뒤 자동 발생. 실행 식별자와 상태를 영속화하고 완료 영상과 독립적으로 실패·재개 검증 |
| 4A | 중간 / 중간 | `chunk:debug-reanalysis` 30분 | 단건·일괄 요청을 청크 단위로 선점. 동일 요청 중복 과금 방지, 취소·이전 세대 차단, 일괄 일부 실패만 재개 |
| 4B | 높음 / 높음 | `session:debug-reanalysis` 60분 | 기존 `completed_segments`로 구간 그룹별 분할. 구간 독립 실행 후 원래 순서로 한 번만 합산하고 미완료분만 재개 |
| 4C | 높음 / 높음 | `recognition:review` 60분 | 실행 전체의 DB advisory lock을 짧은 배치별 선점으로 교체. 모델 호출 중 커넥션 반납, snapshot 버전·동시 결과 병합 검증 |
| 5A | 중간 / 중간 | `highlight:verify` 기본 30분 | 후보 묶음별 검증 후 합산. 후보 변경·오래된 응답·부분 실패 처리 |
| 5B | 중간 / 높음 | `highlight:generate` 기본 30분 | 영상 다운로드·편집·업로드 시간과 메모리 측정. 30분 내 여유가 작으면 Job으로 분리. 재시도 시 중복 산출물 방지 |

### 3B 시작 지점

1. `api/internal/worker/recording_media.go`의 `DispatchRecordingMedia`, `HandleCoordinateRecordingMediaTask`, `coordinateRecordingPreparation`, `coordinateRecordingAnalysis`, `recoverRecordingMedia`를 함께 본다. 현재 Asynq `Unique(1m)`와 15초 복구 루프에 의존한다. 실행할 조건은 준비 완료, 병합 게시, 입력 준비 완료, 마지막 AI 청크 종료다.
2. 상태가 같은 동안 여러 차례 재평가가 필요하다. 실행 세대와 조율 요청 순번을 구별해 이미 사용한 Cloud Task 이름의 충돌로 후속 평가가 사라지지 않게 한다. 선점 중 들어온 완료 이벤트를 보존하고, 모든 의존성이 준비되기 전에 반환하는 경로에 재개 신호를 둔다. DB에 예약한 뒤 트랜잭션 밖에서 발행한다.
3. `api/cmd/worker/main.go`의 HTTP 모드는 현재 Job 클라이언트를 초기화하기 전에 반환한다. `recording_merge_job.go`, `infra/merge_job.tf`, `infra/tasks_pilot.tf`, config를 함께 검토한다. 기동 주체에만 Job 이름·권한을 부여하고 기존 2슬롯과 5분 시작 기한을 공유한다. 기동 응답이 불확실하면 기존 예약의 선점을 기다린다.
4. 회귀 테스트는 동시 조율, 구 버전 배달, Job 응답 유실, 슬롯 포화, 마지막 청크와 입력 준비의 완료 순서 역전, 아카이브, 구 Redis 작업 소진을 포함한다. 신규 경로에서 실제 조율 백엔드를 확인할 수 있게 만든다. 이 단계에서도 상시 복구 루프는 필요하다.

### 3C 이후 코드 위치와 제약

- **분석 입력** — `recording_media.go`의 `HandlePrepareAnalysisVideoTask`, `saveRecordingAnalysisVideo`. 현재 `1000 << 20` 바이트 초과만 인코딩하며 하드 상한은 `1 << 30`. 병합 세대·preset·산출물 generation/크기 검증 후 READY를 게시한다. 90분 초과 영상은 병합 재생을 유지한다. Job 슬롯과 DB 예산을 먼저 정한다.
- **부상 분석** — `video_analysis.go`의 `finishVideoAnalysis`, `recording_pass2.go`, `injury_analysis.go`. 일반 Grace 실행과 별개로 부상 입력이 있는 테스트가 필요하다.
- **수동 재분석** — `api/internal/controllers/{chunk_reanalysis,session_reanalysis,recognition_review}_handlers.go`와 `api/internal/worker/{chunk_debug_reanalysis,session_debug_reanalysis,recognition_review}.go`. 이전 실행의 결과 덮어쓰기와 병렬 JSON 갱신 유실을 테스트한다. 실제 DB 연결을 오래 잡는 인식 검토는 압박이 확인되면 앞당긴다.
- **하이라이트** — `video_processing_handlers.go`, `generate_highlight.go`, `verify_highlights.go`. Agentic enrichment가 수행하는 하이라이트 관찰과 별도 API다.
- **구형 업로드·재시도** — 8종 외에 `/upload`, `/upload-complete`, 구형 `/retry-analysis`의 `video:analysis` 60분 경로와 기존 Redis 소유 청크도 남는다. `upload_handlers.go`, `video_processing_handlers.go`, `cloud_tasks.go`를 확인한다. 업로드된 단일 영상에 대해 병합 이후의 준비·분석 단계를 재사용하는 진입점을 만든다. 기존 LEGACY 기록과 세션 ID를 보존한다. `media:merge`의 구 Redis 소유분도 소진한다.

## 상시 워커와 Redis를 끄기 위한 별도 작업

1. **복구 실행 주체 분리.** `api/cmd/worker/main.go`의 `runAsynqWorker`에서만 센서 10초, 녹화 15초, enrichment와 하드섭 각 30초 복구가 시작된다. 각 루프를 한 번에 제한된 분량만 처리하는 함수로 분리하고 독립적인 예약 실행 또는 이벤트 기반 조율과 누락 복구로 이전한다. 스케줄 간격 변경에 따른 지연을 측정한다. HTTP 인스턴스 0개에서도 예약 유실·만료 lease·미완료 정리·병합 Job 종료가 복구되어야 한다.
2. **실제 확장 한도 검토.** 현재 HTTP 서비스는 0~1 인스턴스, 인스턴스당 요청 2개, DB 2개, 대부분 큐 동시 1개(`chunk_analysis`는 `max_dispatches_per_second=5`, `max_concurrent_dispatches=2`)다. 구간을 최대 5개 예약해도 해당 큐는 한 번에 하나씩 처리한다. 청크 대기 시간, 처리 시간 p95, backlog, `db_busy`, `wait_count_delta`, `wait_duration_delta_ms`를 기록한다. dev 연결 예산은 API 10 + 풀 4 + HTTP 2 + 병합 Job 2 = 18이다. 기존 풀 축소로 생긴 여유와 DB 등급을 확인한 뒤 동시성을 조정한다. [연결 예산](agent-memory/db-connection-budget.md)
3. **기존 작업 소진.** Redis DB 5의 `default`, `sensor`, `media:chunk`, `media:session`, `video:pass2`, `video:stages` 큐에서 pending/active/scheduled/retry와 복구 대상 archived를 확인한다. DB의 미완료 Redis 소유 행과 함께 검사한다. `merge_chunk_state.go`, `recording_media*.go`, `recording_pass2_segments.go`, `hardsub_recovery.go`의 QueueInspector 의존을 제거한다. 롤백 기간 동안 구형 소비자만 유지하는 단계를 둔다.
4. **클라이언트와 인프라 정리.** API·HTTP에서 `REDIS_URL` 필수 검증, Asynq client/inspector 생성을 분리한다. Redis 없이 시작·녹화·직접 업로드·수동 재개·복구를 검증한 후 워커 풀을 정지하고 관찰한다. 마지막에 `infra/compute.tf`, `tasks_pilot.tf`, `redis.tf`, `apis.tf`의 리소스와 의존성을 정리한다. Cloud SQL도 사용하는 VPC 연결은 유지한다. Asynq Go 타입과 테스트 DB 15 교체는 별도 정리 작업이다.

## 로컬 회귀 검증

2026-12-22에 아래 검사를 통과했다. 추가한 회귀 테스트는 선점 전 DB 압박, 중복 발행·전달, 이전 버전과 GCS 세대 거부, 발행 응답 유실, 조회와 선점의 경합, 만료된 실행의 성공 결과 보존, 혼합 백엔드 집계, 실패분 수동 재개, 아카이브 차단을 검증한다. `terraform validate`는 로컬 샌드박스에서 provider의 Unix 소켓 bind가 거부되어 배포 환경에서 확인해야 한다.

테스트 DB와 Redis DB 15를 사용한다. DB를 공유하는 패키지는 순차 실행한다. `migrate-test-redo`는 최신 마이그레이션 한 건을 내렸다 올리므로 전용 테스트 DB에서 해당 버전일 때만 실행한다.

```bash
make -C api migrate-test-up ENV_FILE=.env.test
make -C api migrate-test-redo ENV_FILE=.env.test
go -C api test -p 1 ./internal/config ./cmd/live-replay ./internal/db ./internal/controllers ./internal/worker -count=1 -ginkgo.no-color -ginkgo.succinct -ginkgo.silence-skips
go -C api vet ./internal/config ./cmd/... ./internal/db ./internal/controllers ./internal/worker
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go -C api build -trimpath ./cmd/server ./cmd/worker
web/node_modules/.bin/tsc -b web --noEmit
terraform -chdir=infra fmt -check compute.tf tasks_pilot.tf iam.tf variables.tf
git diff --check
```

세부 규칙은 [녹화 미디어 처리](agent-memory/recording-media-preparation.md), [영상 분석](agent-memory/video-analysis.md), [라이브 리플레이](agent-memory/live-replay.md)를 참조한다.
